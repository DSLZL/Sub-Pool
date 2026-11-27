package connection

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sub-pool/backend/internal/fakesub2api"
)

func TestCollectorPoolsRunUsageWhileBothQuotaWorkersWait(t *testing.T) {
	s, pool, token := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
	fixture := fakesub2api.New(fakesub2api.Options{At: day, UsageRows: 3})
	quota, usage := make(chan string, 8), make(chan string, 8)
	releaseQuota, releaseUsage := make(chan struct{}), make(chan struct{})
	armed := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-armed:
			switch {
			case strings.HasPrefix(r.URL.Path, "/api/v1/admin/accounts/"):
				quota <- r.URL.Path
				select {
				case <-releaseQuota:
				case <-r.Context().Done():
					return
				}
			case r.URL.Path == "/api/v1/admin/usage":
				select {
				case <-releaseUsage:
				default:
					usage <- r.URL.Query().Get("start_date")
					select {
					case <-releaseUsage:
					case <-r.Context().Done():
						return
					}
				}
			}
		default:
		}
		switch r.URL.Path {
		case "/api/v1/admin/accounts/2":
			respond(w, fullManagedAccount(2, "collector-pool-2"))
		case "/api/v1/admin/accounts/3":
			respond(w, fullManagedAccount(3, "collector-pool-3"))
		default:
			fixture.ServeHTTP(w, r)
		}
	}))
	defer upstream.Close()
	savePausedMonitoring(t, s, token)
	c := save(t, s, token, upstream.URL)
	first := passiveManaged(t, s, token, c, 1)
	ids := []string{first.ID}
	for _, id := range []int{2, 3} {
		ids = append(ids, passiveManaged(t, s, token, c, id).ID)
	}
	queueAccount(t, s, token, c, ids...)
	if _, err := s.QueueUsageDays(ctx, token, UsageCaptureInput{
		AccountReadInput: readInput(first, c),
		StartAt:          day.Format(time.RFC3339), EndAt: day.AddDate(0, 0, 3).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	close(armed)
	done := make(chan struct{})
	go func() { defer close(done); s.RunCollector(ctx) }()
	defer func() { cancel(); <-done }()

	arrivals := func(kind string, stream <-chan string) {
		t.Helper()
		seen := map[string]bool{}
		for range 2 {
			select {
			case name := <-stream:
				if seen[name] || name == "" {
					t.Fatal("duplicate claim", kind, name)
				}
				seen[name] = true
			case <-ctx.Done():
				t.Fatal("two independent workers did not start", kind)
			}
		}
	}
	arrivals("quota", quota)
	arrivals("usage", usage)
	select {
	case name := <-quota:
		t.Fatal("a third quota job started", name)
	case name := <-usage:
		t.Fatal("a third usage job started", name)
	case <-time.After(150 * time.Millisecond):
	}
	close(releaseUsage)
	for deadline := time.Now().Add(4 * time.Second); ; {
		var published int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM usage_day_jobs WHERE published_capture_id IS NOT NULL`).Scan(&published)
		if err == nil && published >= 2 {
			t.Logf("quota_in_flight=2 usage_published=%d", published)
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatal("usage did not publish while quota was blocked", published, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(releaseQuota)
}

func TestCollectorGenerationFencesClaimsAfterSessionLoss(t *testing.T) {
	s, pool, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	oldLeader, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer oldLeader.Release()
	if _, err = oldLeader.Exec(ctx, `SELECT pg_advisory_lock($1)`, collectorLock); err != nil {
		t.Fatal(err)
	}
	if err = startCollectorGeneration(ctx, oldLeader, "old"); err != nil {
		t.Fatal(err)
	}
	old := context.WithValue(ctx, collectorGenerationKey{}, "old")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(old, tx); err != nil {
		t.Fatal(err)
	}
	claim, err := claimCollectorWork(old, tx, "usage", "source/account/day")
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	var stopped bool
	if err = pool.QueryRow(ctx, `SELECT pg_terminate_backend($1,5000)`, int32(oldLeader.Conn().PgConn().PID())).Scan(&stopped); err != nil || !stopped {
		t.Fatal("could not stop the fixture leader connection", err)
	}
	check, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Rollback(ctx)
	if err = lockCollectorWork(withCollectorClaim(old, claim), check); !errors.Is(err, errCollectorSuperseded) {
		t.Fatal("lost leadership still allowed publication", err)
	}
	if err = check.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	replacement, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Release()
	if _, err = replacement.Exec(ctx, `SELECT pg_advisory_lock($1)`, collectorLock); err != nil {
		t.Fatal(err)
	}
	defer replacement.Exec(ctx, `SELECT pg_advisory_unlock($1)`, collectorLock)
	if err = startCollectorGeneration(ctx, replacement, "new"); err != nil {
		t.Fatal(err)
	}
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	next := context.WithValue(ctx, collectorGenerationKey{}, "new")
	if err = lockCollectorWork(next, tx); err != nil {
		t.Fatal(err)
	}
	current, err := claimCollectorWork(next, tx, claim.kind, claim.key)
	if err != nil || current.token == claim.token {
		t.Fatal("replacement could not claim interrupted work", err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	s.releaseCollectorClaim(old, claim)
	var stoppedToken string
	if err = pool.QueryRow(ctx, `SELECT token FROM background_work_claims WHERE kind=$1 AND work_key=$2`,
		current.kind, current.key).Scan(&stoppedToken); err != nil || stoppedToken != current.token {
		t.Fatal("old cleanup interfered with the new owner", err)
	}
}
