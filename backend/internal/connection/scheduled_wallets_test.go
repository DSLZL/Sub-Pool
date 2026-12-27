package connection

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sub-pool/backend/internal/fakesub2api"
)

func TestScheduledWalletReleasesDatabaseAndDiscardsOldConnection(t *testing.T) {
	s, db, token := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	fixture, _ := fakesub2api.NewBrowserSmoke(time.Now(), "")
	var block atomic.Bool
	entered, proceed := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(proceed) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/users/21" && block.Swap(false) {
			close(entered)
			select {
			case <-proceed:
			case <-r.Context().Done():
				return
			}
		}
		fixture.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	defer unblock()
	c := save(t, s, token, upstream.URL)
	member := createParticipant(t, s, token, c, 21, "Scheduled member")
	cfg, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Enabled, cfg.IntervalSeconds, cfg.NearResetIntervalSeconds = true, 60, 60
	if _, err = s.UpdateMonitoringConfig(ctx, token, cfg); err != nil {
		t.Fatal(err)
	}

	block.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := s.processScheduledWallet(ctx)
		done <- err
	}()
	select {
	case <-entered:
		if acquired := db.Stat().AcquiredConns(); acquired != 0 {
			t.Fatal("wallet sample held a database connection during the upstream read", acquired)
		}
	case err := <-done:
		t.Fatal("sample did not reach the upstream", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	c = save(t, s, token, upstream.URL)
	unblock()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	var count int
	if err = db.QueryRow(ctx, `SELECT count(*) FROM wallet_reads WHERE binding_id=$1`, member.Binding.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("late sample was saved: %d %v", count, err)
	}
	if worked, err := s.processScheduledWallet(ctx); err != nil || !worked {
		t.Fatal("current connection was not sampled", worked, err)
	}
	first, err := s.GetMonitoringBackground(ctx, token)
	task := first.Tasks[backgroundWallet]
	if err != nil || task.State != "scheduled" || task.LastRunAt == nil || task.NextRunAt == nil ||
		!task.NextRunAt.Equal(task.LastRunAt.Add(50*time.Second)) || task.LastError != nil {
		t.Fatal("wallet status did not reflect the saved sample", task, err)
	}
	restarted, err := New(db, s.auth, bytes.Repeat([]byte{7}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	if worked, err := restarted.processScheduledWallet(ctx); err != nil || worked {
		t.Fatal("restarted worker sampled the same interval twice", worked, err)
	}
	idle, err := restarted.GetMonitoringBackground(ctx, token)
	if last := idle.Tasks[backgroundWallet].LastRunAt; err != nil || last == nil || !last.Equal(*task.LastRunAt) {
		t.Fatal("idle wallet scan advanced the recorded run", idle.Tasks[backgroundWallet], err)
	}
	var revision, state, balance, frozen string
	err = db.QueryRow(ctx, `SELECT connection_revision::text,snapshot->'balance'->>'state',
		snapshot->'balance'->>'value',snapshot->'frozen_balance'->>'value'
		FROM wallet_reads WHERE binding_id=$1 AND "trigger"='scheduled'`, member.Binding.ID).
		Scan(&revision, &state, &balance, &frozen)
	if err != nil || revision != c.Revision || state != "reported" || balance != "100" || frozen != "0" {
		t.Fatalf("unexpected scheduled sample: revision=%s state=%s balance=%s frozen=%s %v", revision, state, balance, frozen, err)
	}
	exec(t, db, `UPDATE wallet_reads SET snapshot=jsonb_set(snapshot,'{balance,state}','"unknown"') WHERE binding_id=$1`, member.Binding.ID)
	failed, err := s.GetMonitoringBackground(ctx, token)
	if next := failed.Tasks[backgroundWallet].NextRunAt; err != nil || next == nil || !next.Equal(task.LastRunAt.Add(time.Minute)) {
		t.Fatal("incomplete wallet sample should wait a full minute", next, err)
	}
}
