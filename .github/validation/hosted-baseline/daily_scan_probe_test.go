package connection

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"sub-pool/backend/internal/fakesub2api"
)

type p125Counter struct {
	http.ResponseWriter
	bytes *atomic.Int64
}

func (w p125Counter) Write(body []byte) (int, error) {
	n, err := w.ResponseWriter.Write(body)
	w.bytes.Add(int64(n))
	return n, err
}

func TestP125FiveHundredProbe(t *testing.T) {
	s, db, token := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	day := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	source := fakesub2api.New(fakesub2api.Options{
		Version: "0.2.23", At: day.Add(time.Hour), UsageRows: 50_000, UsageSpacing: time.Millisecond,
	})
	var active atomic.Bool
	var daily, wallet, edges, largest, first, received atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/usage" && active.Load() {
			q := r.URL.Query()
			if q.Get("account_id") == "1" {
				daily.Add(1)
				first.CompareAndSwap(0, time.Now().UnixNano())
				size, _ := strconv.ParseInt(q.Get("page_size"), 10, 64)
				for previous := largest.Load(); size > previous && !largest.CompareAndSwap(previous, size); previous = largest.Load() {
				}
				if size == 1 || q.Get("sort_order") == "desc" {
					edges.Add(1)
				}
				w = p125Counter{w, &received}
			}
			if q.Get("user_id") == "21" {
				wallet.Add(1)
			}
			timer := time.NewTimer(50 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
				return
			}
		}

		if !active.Load() && r.URL.Path == "/api/v1/admin/usage" && r.URL.Query().Get("page_size") == "1000" {
			r = r.Clone(r.Context())
			q := r.URL.Query()
			q.Set("page_size", "500")
			r.URL.RawQuery = q.Encode()
		}
		source.ServeHTTP(w, r)
	}))
	defer upstream.Close()

	pause := func() {
		policy, err := s.GetMonitoringConfig(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		policy.Enabled, policy.UsageEnabled = false, false
		if _, err = s.UpdateMonitoringConfig(ctx, token, policy); err != nil {
			t.Fatal(err)
		}
	}
	pause()
	cfg := save(t, s, token, upstream.URL)
	stopBudget, err := s.EnableUpstreamLimits(ctx, db, "p125-fixture", 4, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer stopBudget()
	if _, err = s.Test(ctx, token, TestInput{Revision: cfg.Revision, BaseURL: cfg.BaseURL}); err != nil {
		t.Fatal(err)
	}
	account := passiveManaged(t, s, token, cfg, 1)
	participant := createParticipant(t, s, token, cfg, 21, "P125 receipt fixture")
	exec(t, db, `UPDATE participant_bindings SET started_at=$2 WHERE id=$1`, participant.Binding.ID, day.Add(-time.Hour))
	pause()

	input := UsageCaptureInput{AccountReadInput: readInput(account, cfg),
		StartAt: day.Format(time.RFC3339), EndAt: day.AddDate(0, 0, 1).Format(time.RFC3339)}
	if _, err = s.QueueUsageDays(ctx, token, input); err != nil {
		t.Fatal(err)
	}
	worker, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	active.Store(true)
	enqueued := time.Now()
	go func() { defer close(done); s.RunCollector(worker) }()
	defer func() { stop(); <-done }()
	var capture string
	for {
		var state string
		err = db.QueryRow(ctx, `SELECT state,COALESCE(published_capture_id::text,'') FROM usage_day_jobs WHERE account_id=$1 AND day=$2`, account.ID, day).Scan(&state, &capture)
		if err != nil {
			t.Fatal(err)
		}
		if state == "complete" && capture != "" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("daily capture still %s with %d upstream requests", state, daily.Load())
		case <-time.After(250 * time.Millisecond):
		}
	}
	published := time.Now()
	if elapsed := published.Sub(enqueued); elapsed > 2*time.Minute {
		t.Fatalf("first 50000-fact day exceeded 120 seconds: %s", elapsed)
	}
	stop()
	<-done
	var total, attributed int
	var firstID, lastID, digest string
	if err = db.QueryRow(ctx, `SELECT count(*),min(f.upstream_id)::text,max(f.upstream_id)::text,
		md5(string_agg(f.fact::text,'' ORDER BY f.upstream_id)),count(a.participant_id)
		FROM usage_capture_facts f
		LEFT JOIN usage_attributions a ON a.capture_id=f.capture_id AND a.upstream_id=f.upstream_id
		  AND a.participant_id=$2 AND a.binding_id=$3
		WHERE f.capture_id=$1`, capture, participant.ID, participant.Binding.ID).Scan(&total, &firstID, &lastID, &digest, &attributed); err != nil {
		t.Fatal(err)
	}
	if total != 50_000 || attributed != total || first.Load() == 0 || largest.Load() != 500 {
		t.Fatal(total, attributed, first.Load())
	}
	t.Logf("daily wire_requests=%d account_count_requests=%d size_one_or_desc=%d max_page=%d response_bytes=%d queue_to_publish_ms=%d first_wire_to_publish_ms=%d",
		daily.Load(), daily.Load(), edges.Load(), largest.Load(), received.Load(), published.Sub(enqueued).Milliseconds(), published.Sub(time.Unix(0, first.Load())).Milliseconds())
	t.Logf("facts=%d attributed=%d first_id=%s last_id=%s digest=%s", total, attributed, firstID, lastID, digest)

	walletStart := time.Now()
	refreshed, err := s.RefreshWallet(ctx, token, walletExpected(participant, cfg, "0"))
	if err != nil || refreshed.ID == "" {
		t.Fatal("wallet refresh", err)
	}
	t.Logf("wallet upstream_usage_requests=%d elapsed_ms=%d", wallet.Load(), time.Since(walletStart).Milliseconds())
}
