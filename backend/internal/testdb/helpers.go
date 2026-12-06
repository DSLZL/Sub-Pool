package testdb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"runtime/pprof"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type sqlExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func Exec(t *testing.T, db sqlExecutor, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func FixtureID(n int) string {
	var id [16]byte
	id[14], id[15] = byte(n>>8), byte(n)
	return base64.RawURLEncoding.EncodeToString(id[:])
}

func Eventually(t *testing.T, timeout time.Duration, condition func(context.Context) (bool, error), message string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := condition(ctx)
		if err != nil {
			t.Fatalf("%s: %v", message, err)
		}
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(message)
		case <-ticker.C:
		}
	}
}

func AwaitLockWait(t *testing.T, pool *pgxpool.Pool, pattern string) {
	t.Helper()
	Eventually(t, 5*time.Second, func(ctx context.Context) (bool, error) {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE datname=current_database()
				AND application_name=current_setting('application_name')
				AND wait_event_type='Lock' AND query LIKE $1
		)`, pattern).Scan(&waiting)
		return waiting, err
	}, "actual PostgreSQL lock wait was not observed for "+pattern)
}

// SessionExpiresIn gives transactions already holding a session row lock a real deadline.
func SessionExpiresIn(t *testing.T, pool *pgxpool.Pool, token string, delay time.Duration) time.Time {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	digest := sha256.Sum256([]byte(token))
	var deadline time.Time
	err := pool.QueryRow(ctx, `UPDATE auth_sessions
		SET idle_expires_at=clock_timestamp()+$2::bigint * interval '1 microsecond'
		WHERE digest=$1 RETURNING idle_expires_at`, digest[:], delay.Microseconds()).Scan(&deadline)
	if err != nil {
		t.Fatal("could not expire fixture session", err)
	}
	return deadline
}

func ExpireSession(t *testing.T, pool *pgxpool.Pool, token string) {
	t.Helper()
	SessionExpiresIn(t, pool, token, 0)
}

func AwaitRuntimeReadLock(t *testing.T) {
	t.Helper()
	Eventually(t, 3*time.Second, func(context.Context) (bool, error) {
		var stacks bytes.Buffer
		if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
			return false, err
		}
		for stack := range bytes.SplitSeq(stacks.Bytes(), []byte("\n\n")) {
			if bytes.Contains(stack, []byte("sync.(*RWMutex).RLock(")) &&
				bytes.Contains(stack, []byte("database.(*Runtime).Enter(")) {
				return true, nil
			}
		}
		return false, nil
	}, "request never waited for the runtime read lock")
}
