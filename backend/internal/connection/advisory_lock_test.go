package connection

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/testdb"
)

func TestAdvisoryLockKeepsLegacyKeyAndDiscardsConnectionOnFailedUnlock(t *testing.T) {
	pool := testdb.Open(t)
	ctx := t.Context()
	id := testdb.FixtureID(9021)
	key := "dispatch:" + id
	physical := func() *pgx.Conn {
		conn, unlock, err := tryAdvisoryLock(ctx, pool, key)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		var locked bool
		err = pool.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('dispatch:' || $1,0))`, id).Scan(&locked)
		if err != nil || locked {
			t.Fatalf("legacy key did not contend: locked=%t, err=%v", locked, err)
		}
		_, otherUnlock, err := tryAdvisoryLock(ctx, pool, key)
		if otherUnlock != nil {
			defer otherUnlock()
		}
		if !errors.Is(err, auth.ErrConflict) {
			t.Fatalf("expected advisory lock conflict, got %v", err)
		}
		if _, err = conn.Exec(ctx, `SELECT pg_advisory_unlock_all()`); err != nil {
			t.Fatal(err)
		}
		return conn.Conn()
	}()
	if !physical.IsClosed() {
		t.Fatal("pooled connection was reused after an unexpected unlock result")
	}
	_, unlock, err := tryAdvisoryLock(ctx, pool, key)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
}
