package auth

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/identifier"
)

const legacyPasswordCheckAction = "user.check_legacy_initial_password"
const legacyPasswordCheckTask = "local:legacy-initial-password-check"

// Bind the audit marker to the stored credential so a restored older hash needs its own check.
const legacyPasswordCheckOperationSQL = `'legacy-initial-password-check:v1:' || encode(sha256(convert_to(u.id || ':' || u.password_hash, 'UTF8')), 'hex')`

type InitialAdminSetup struct {
	GeneratedPassword string
	LegacyRevoked     int
}

func administratorExists(ctx context.Context, tx pgx.Tx) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM auth_users WHERE role='admin')`).Scan(&exists)
	return exists, err
}

func insertFirstAdministrator(ctx context.Context, tx pgx.Tx, name, password string, mustChange bool) (Identity, error) {
	hash, err := hashPassword(password)
	if err != nil {
		return Identity{}, err
	}
	id, err := identifier.New()
	if err != nil {
		return Identity{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO auth_users(id,username,role,password_hash,created_at,must_change_password)
		VALUES ($1,$2,'admin',$3,$4,$5)`, id, name, hash, time.Now().UTC(), mustChange); err != nil {
		return Identity{}, err
	}
	if err = event(ctx, tx, "bootstrap", "success", "local", &id); err != nil {
		return Identity{}, err
	}
	return Identity{ID: id, Username: name, Role: "admin", Revision: "1"}, nil
}

func generateInitialPassword() (string, error) {
	for {
		value, err := randomValue(15)
		if err != nil {
			return "", err
		}
		if ValidPassword(value) {
			return value, nil
		}
	}
}

// EnsureInitialAdmin returns a generated credential only to the process that committed its creation.
func (s *Service) EnsureInitialAdmin(ctx context.Context, configured *string) (InitialAdminSetup, error) {
	if err := s.acquireKDF(ctx); err != nil {
		return InitialAdminSetup{}, err
	}
	defer func() { <-s.kdf }()
	tx, err := s.beginUserMutation(ctx)
	if err != nil {
		return InitialAdminSetup{}, err
	}
	defer tx.Rollback(ctx)
	exists, err := administratorExists(ctx, tx)
	if err != nil {
		return InitialAdminSetup{}, err
	}
	var result InitialAdminSetup
	if exists {
		result.LegacyRevoked, err = CheckLegacyInitialPasswords(ctx, tx)
	} else {
		var password string
		if configured == nil {
			password, err = generateInitialPassword()
			result.GeneratedPassword = password
		} else if ValidPassword(*configured) {
			password = *configured
		} else {
			return InitialAdminSetup{}, ErrInput
		}
		if err != nil {
			return InitialAdminSetup{}, err
		}
		admin, createErr := insertFirstAdministrator(ctx, tx, "admin", password, true)
		if createErr != nil {
			return InitialAdminSetup{}, createErr
		}
		var operation string
		if err = tx.QueryRow(ctx, `SELECT `+legacyPasswordCheckOperationSQL+` FROM auth_users u WHERE u.id=$1`, admin.ID).Scan(&operation); err != nil {
			return InitialAdminSetup{}, err
		}
		err = recordLegacyPasswordCheck(ctx, tx, admin.ID, admin.Revision, operation)
	}
	if err != nil {
		return InitialAdminSetup{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return InitialAdminSetup{}, err
	}
	return result, nil
}

func recordLegacyPasswordCheck(ctx context.Context, tx pgx.Tx, id, revision, operation string) error {
	task := legacyPasswordCheckTask
	_, err := audit.Record(ctx, tx, audit.Entry{OperationID: operation, TaskID: &task, Action: legacyPasswordCheckAction,
		Outcome: "succeeded", TargetType: "user", TargetID: id, Revision: &revision})
	return err
}

// CheckLegacyInitialPasswords runs under the user lifecycle lock or in the transaction replacing the credentials.
func CheckLegacyInitialPasswords(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `SELECT u.id,u.password_hash,u.revision::text,proof.operation
		FROM auth_users u
		CROSS JOIN LATERAL (SELECT `+legacyPasswordCheckOperationSQL+` AS operation) proof
		WHERE u.deleted_at IS NULL AND u.password_hash<>''
		AND (u.role='admin' OR EXISTS (SELECT 1 FROM auth_events e
			WHERE e.user_id=u.id AND e.action='bootstrap' AND e.outcome='success'))
		AND NOT EXISTS (SELECT 1 FROM management_events e
			WHERE e.operation_id=proof.operation AND e.action=$1 AND e.task_id=$2
			AND e.outcome='succeeded' AND e.target_type='user' AND e.target_id=u.id)
		ORDER BY u.id FOR UPDATE OF u`, legacyPasswordCheckAction, legacyPasswordCheckTask)
	if err != nil {
		return 0, err
	}
	type candidate struct {
		ID, Hash, Revision, Operation string
	}
	credentials, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
	if err != nil {
		return 0, err
	}
	var revoked int
	for _, credential := range credentials {
		id := credential.ID
		if !verifyPassword("admin", credential.Hash) {
			if err = recordLegacyPasswordCheck(ctx, tx, id, credential.Revision, credential.Operation); err != nil {
				return 0, err
			}
			continue
		}
		now := time.Now().UTC()
		var revision string
		if err = tx.QueryRow(ctx, `UPDATE auth_users SET password_hash='',must_change_password=true,revision=revision+1
			WHERE id=$1 RETURNING revision::text`, id).Scan(&revision); err != nil {
			return 0, err
		}
		if err = revokeUserCredentials(ctx, tx, id, now); err != nil {
			return 0, err
		}
		if err = revokeBackgroundAuthority(ctx, tx, id, now); err != nil {
			return 0, err
		}
		if err = recordLocalCredentialEvent(ctx, tx, now, id, revision, "user.revoke_legacy_initial_password", "local:legacy-initial-password"); err != nil {
			return 0, err
		}
		revoked++
	}
	return revoked, nil
}
