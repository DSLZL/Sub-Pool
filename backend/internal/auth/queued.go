package auth

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// AuthorizeBackgroundAdmin locks the owner through protected work authorized at a saved revision.
func (s *Service) AuthorizeBackgroundAdmin(ctx context.Context, tx pgx.Tx, actor, revision string) (Identity, error) {
	if !validID(actor) || !validRevision(revision) {
		return Identity{}, ErrUnauthorized
	}
	var out Identity
	var enabled, deleted, mustChange, revisionAllowed bool
	err := tx.QueryRow(ctx, `SELECT id,username,role,revision::text,enabled,deleted_at IS NOT NULL,must_change_password,
		$2::text::bigint BETWEEN background_min_revision AND revision FROM auth_users WHERE id=$1 FOR SHARE`, actor, revision).
		Scan(&out.ID, &out.Username, &out.Role, &out.Revision, &enabled, &deleted, &mustChange, &revisionAllowed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Identity{}, ErrUnauthorized
	}
	if err != nil {
		return Identity{}, err
	}
	if !enabled || deleted || !revisionAllowed {
		return Identity{}, ErrUnauthorized
	}
	if out.Role != "admin" {
		return Identity{}, ErrForbidden
	}
	if mustChange {
		return Identity{}, ErrPasswordChangeRequired
	}
	return out, nil
}

func BackgroundAuthorityLost(err error) bool {
	return errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrPasswordChangeRequired)
}
