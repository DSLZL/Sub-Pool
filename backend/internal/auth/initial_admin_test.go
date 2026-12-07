package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestInitialAdminConcurrentCreationAndOverride(t *testing.T) {
	t.Run("concurrent", func(t *testing.T) {
		_, pool := setup(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		type outcome struct {
			setup InitialAdminSetup
			err   error
		}
		start, results := make(chan struct{}), make(chan outcome, 2)
		for range 2 {
			go func() {
				<-start
				result, err := New(pool).EnsureInitialAdmin(ctx, nil)
				results <- outcome{result, err}
			}()
		}
		close(start)
		deliveries := 0
		for range 2 {
			result := <-results
			if result.err != nil || result.setup.LegacyRevoked != 0 {
				t.Fatal("concurrent initialization failed", result.err)
			}
			if result.setup.GeneratedPassword != "" {
				deliveries++
				if !ValidPassword(result.setup.GeneratedPassword) || len(result.setup.GeneratedPassword) != 20 {
					t.Fatal("unexpected credential policy")
				}
			}
		}
		if deliveries != 1 {
			t.Fatal("expected a single committed initial credential", deliveries)
		}
	})
	t.Run("override", func(t *testing.T) {
		s, _ := setup(t)
		ctx := context.Background()
		for _, weak := range []string{"", "weak"} {
			if result, err := s.EnsureInitialAdmin(ctx, &weak); !errors.Is(err, ErrInput) || result != (InitialAdminSetup{}) {
				t.Fatal("invalid explicit input was accepted", err)
			}
		}
		configured := "ConfiguredInitialPassword269"
		if result, err := s.EnsureInitialAdmin(ctx, &configured); err != nil || result != (InitialAdminSetup{}) {
			t.Fatal("explicit password was returned or not accepted", err)
		}
		session, _, err := s.Login(ctx, "admin", configured, testIP)
		if err != nil || !session.MustChangePassword {
			t.Fatal("configured initial password did not require self-change", err)
		}
	})
}

func TestPendingPasswordGatesBrowserKeysAndAutomation(t *testing.T) {
	s, pool := setup(t)
	admin := bootstrap(t, s)
	session, token := login(t, s)
	if session.MustChangePassword {
		t.Fatal("manual bootstrap changed its existing contract")
	}
	ctx := context.Background()
	readKey := issueTestKey(t, s, token, "read")
	managementKey := issueTestKey(t, s, token, "management")
	exec(t, pool, `UPDATE auth_users SET must_change_password=true WHERE id=$1`, admin.ID)
	view, err := s.Current(ctx, token, false)
	if err != nil || !view.MustChangePassword || !view.IdleExpiresAt.Equal(session.IdleExpiresAt) {
		t.Fatal("current session should show the restriction without renewing", err)
	}
	if _, err := s.Current(ctx, token, true); !errors.Is(err, ErrPasswordChangeRequired) {
		t.Fatal("restricted session renewed", err)
	}
	if _, err := s.CurrentAccess(ctx, token); !errors.Is(err, ErrPasswordChangeRequired) {
		t.Fatal("restricted session received access", err)
	}
	if _, err := s.CreateUser(ctx, token, createInput("pending.member")); !errors.Is(err, ErrPasswordChangeRequired) {
		t.Fatal("restricted session mutated users", err)
	}
	if _, err := s.IssueAPIKey(ctx, token, "pending", "read"); !errors.Is(err, ErrPasswordChangeRequired) {
		t.Fatal("restricted session could issue credentials", err)
	}
	requireKeyState(t, s, readKey, ErrPasswordChangeRequired)
	requireKeyState(t, s, managementKey, ErrPasswordChangeRequired)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, background := s.AuthorizeBackgroundAdmin(ctx, tx, admin.ID, admin.Revision)
	_ = tx.Rollback(ctx)
	if !errors.Is(background, ErrPasswordChangeRequired) {
		t.Fatal("background authority did not enforce the restriction", background)
	}
	if err := s.Logout(ctx, token); err != nil {
		t.Fatal("restricted session could not log out", err)
	}
	if _, err := s.Current(ctx, token, false); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("revoked session did not retain its normal error", err)
	}
}

func TestLegacyInitialPasswordRevocationAndRecovery(t *testing.T) {
	s, pool := setup(t)
	admin := bootstrap(t, s)
	_, oldToken := login(t, s)
	oldKey := issueTestKey(t, s, oldToken, "management")
	ctx := context.Background()
	peer := createInput("retained.admin")
	peer.Role, peer.CurrentPassword = "admin", testPassword
	if _, err := s.CreateUser(ctx, oldToken, peer); err != nil {
		t.Fatal(err)
	}
	legacy, err := derivePasswordHash("admin")
	if err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `UPDATE auth_users SET username='renamed.legacy',password_hash=$2 WHERE id=$1`, admin.ID, legacy)
	exec(t, pool, `CREATE FUNCTION reject_initial_password_audit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'test audit failure'; END $$;
		CREATE TRIGGER reject_initial_password_audit BEFORE INSERT ON management_events FOR EACH ROW
		WHEN (NEW.action = 'user.revoke_legacy_initial_password') EXECUTE FUNCTION reject_initial_password_audit()`)
	if result, err := s.EnsureInitialAdmin(ctx, nil); err == nil || result != (InitialAdminSetup{}) {
		t.Fatal("failed legacy audit exposed a partial result", err)
	}
	exec(t, pool, "DROP TRIGGER reject_initial_password_audit ON management_events")
	if _, err := s.Current(ctx, oldToken, false); err != nil {
		t.Fatal("failed upgrade revoked a session", err)
	}
	requireKeyState(t, s, oldKey, nil)
	if _, _, err := s.Login(ctx, "renamed.legacy", "admin", testIP); err != nil {
		t.Fatal("failed upgrade changed the old fixture credential", err)
	}
	if result, err := s.EnsureInitialAdmin(ctx, nil); err != nil || result.LegacyRevoked != 1 || result.GeneratedPassword != "" {
		t.Fatal("upgrade did not revoke the legacy credential once", err)
	}
	if _, err := s.Current(ctx, oldToken, false); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("legacy session survived upgrade", err)
	}
	requireKeyState(t, s, oldKey, ErrUnauthorized)
	if _, _, err := s.Login(ctx, "renamed.legacy", "admin", testIP); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("old password survived upgrade", err)
	}
	retained, _, err := s.Login(ctx, peer.Username, testPassword, testIP)
	if err != nil || retained.MustChangePassword {
		t.Fatal("upgrade affected the existing secure administrator", err)
	}
	recovery := "LocalRecoveryPassword350"
	if err := s.ResetAdministratorPassword(ctx, "renamed.legacy", recovery); err != nil {
		t.Fatal(err)
	}
	session, token, err := s.Login(ctx, "renamed.legacy", recovery, testIP)
	if err != nil || !session.MustChangePassword {
		t.Fatal("local recovery did not preserve the required password change", err)
	}
	if err := s.ChangePassword(ctx, token, recovery, testPassword); err != nil {
		t.Fatal(err)
	}
	if result, err := s.EnsureInitialAdmin(ctx, nil); err != nil || result != (InitialAdminSetup{}) {
		t.Fatal("repeat startup replayed credential actions", err)
	}
	var auditCount int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM management_events WHERE task_id='local:legacy-initial-password' AND target_id=$1`, admin.ID).Scan(&auditCount)
	if err != nil || auditCount != 1 {
		t.Fatal("expected one durable revocation audit", auditCount, err)
	}
}

func TestConcurrentStartupChecksLegacyCredentialsOnce(t *testing.T) {
	s, pool := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	first := bootstrap(t, s)
	_, token := login(t, s)
	admin := func(name string) string {
		t.Helper()
		in := createInput(name)
		in.Role, in.CurrentPassword = "admin", testPassword
		out, err := s.CreateUser(ctx, token, in)
		if err != nil {
			t.Fatal(err)
		}
		return out.ID
	}
	retained, old := admin("retained.admin"), admin("old.admin")
	legacy, err := derivePasswordHash("admin")
	if err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `UPDATE auth_users SET role='user',password_hash=$2 WHERE id=$1`, first.ID, legacy)
	exec(t, pool, `UPDATE auth_users SET password_hash=$2 WHERE id=$1`, old, legacy)

	type outcome struct {
		result InitialAdminSetup
		err    error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			result, err := New(pool).EnsureInitialAdmin(ctx, nil)
			results <- outcome{result, err}
		}()
	}
	close(start)
	batches := 0
	for range 2 {
		got := <-results
		if got.err != nil || got.result.GeneratedPassword != "" {
			t.Fatal("upgrade startup failed", got.err)
		}
		if got.result.LegacyRevoked == 2 {
			batches++
		} else if got.result.LegacyRevoked != 0 {
			t.Fatal("upgrade only revoked part of the legacy batch", got.result.LegacyRevoked)
		}
	}
	if batches != 1 {
		t.Fatal("concurrent startup should commit one revocation batch", batches)
	}
	var checks, revoked int
	if err = pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE action=$1 AND target_id=$2),
		count(*) FILTER (WHERE action='user.revoke_legacy_initial_password' AND target_id=ANY($3))
		FROM management_events`, legacyPasswordCheckAction, retained, []string{first.ID, old}).Scan(&checks, &revoked); err != nil ||
		checks != 1 || revoked != 2 {
		t.Fatal("upgrade should check the secure administrator and revoke both legacy credentials once", checks, revoked, err)
	}
	for _, name := range []string{first.Username, "old.admin"} {
		if _, _, err = s.Login(ctx, name, "admin", testIP); !errors.Is(err, ErrUnauthorized) {
			t.Fatal("default credential survived upgrade", name, err)
		}
	}
	if _, _, err = s.Login(ctx, "retained.admin", createInput("retained.admin").Password, testIP); err != nil {
		t.Fatal("secure administrator lost access", err)
	}

	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(context.Background())
	if _, err = lock.Exec(ctx, `SELECT id FROM auth_users WHERE id=$1 FOR UPDATE`, retained); err != nil {
		t.Fatal(err)
	}
	restart, stopRestart := context.WithTimeout(ctx, 3*time.Second)
	defer stopRestart()
	if got, err := New(pool).EnsureInitialAdmin(restart, nil); err != nil || got != (InitialAdminSetup{}) {
		t.Fatal("repeat startup waited for the already checked credential", err)
	}
}
