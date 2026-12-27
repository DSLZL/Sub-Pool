package notifications

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

type operationTestSource struct {
	financialFixtureSource
	valid bool
}

func (f *operationTestSource) ValidateOperation(context.Context, pgx.Tx, OperationEvent) (bool, error) {
	return f.valid, nil
}

func TestOperationDelivery(t *testing.T) {
	for _, channel := range []string{"smtp", "resend"} {
		t.Run(channel, func(t *testing.T) {
			ctx := context.Background()
			s, token := setup(t)
			sink := newSink(t)
			src := &operationTestSource{valid: true}
			s.Financial = src
			exec(t, s.pool, `INSERT INTO connection_sources(id,base_url,created_at)VALUES($1,'https://owned.invalid',now())`, id(101))
			c := sinkConfig(t, s, token, sink)
			event := OperationEvent{ID: id(102), Source: id(101), Revision: "1", Kind: "wallet"}
			record := func(e OperationEvent) {
				t.Helper()
				tx, err := s.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				if err = RecordOperations(ctx, tx, []OperationEvent{e, e}); err != nil {
					t.Fatal("enqueue", err)
				}
				if err = tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			want := func(state string) {
				t.Helper()
				if !process(t, s) || process(t, s) {
					t.Fatal("duplicate or missing dispatch", state)
				}
				var got string
				if err := s.pool.QueryRow(ctx, `SELECT state FROM notifications ORDER BY id DESC LIMIT 1`).Scan(&got); err != nil || got != state {
					t.Fatal("receipt", state, got, err)
				}
			}
			record(event)
			if process(t, s) || len(c.Alerts) != 8 || c.AlertsActive {
				t.Fatal("upgrade sent mail", c.Alerts)
			}
			in := input(c)
			if channel == "resend" {
				in.Channel, in.CredentialAction, in.Credential = "resend", "replace", "owned-private-mail-key"
				s.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					if r.URL.String() != "https://api.resend.com/emails" {
						t.Fatal("unexpected transport")
					}
					sink.count.Add(1)
					return &http.Response{StatusCode: []int{200, 400, 500}[sink.mode.Load()], Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"id":"49a3999c-0ce1-4ea6-ab68-afcd6dc2e794"}`))}, nil
				})
			}
			in.Alerts = c.Alerts
			for i, p := range in.Alerts {
				if p.Kind == "wallet" {
					in.Alerts[i].Mail = true
					in.Alerts[i].Recovery = true
				}
			}
			in.ActivateAlerts, in.ActivateNative, in.FinancialEnabled = &event.Source, &event.Source, true
			c = save(t, s, token, in)
			if !c.AlertsActive || !c.NativeFinancialEnabled {
				t.Fatal("inactive")
			}
			record(event)
			want("accepted")
			record(event)
			if process(t, s) {
				t.Fatal("window replay")
			}
			event.Recovered = true
			record(event)
			want("accepted")
			record(event)
			if process(t, s) {
				t.Fatal("duplicate recovery")
			}
			event.ID, event.Recovered = id(103), false
			sink.mode.Store(1)
			record(event)
			want("failed")
			event.ID = id(104)
			sink.mode.Store(2)
			record(event)
			want("unknown")
			exec(t, s.pool, `UPDATE notifications SET created_at=created_at-interval '2 days' WHERE subject_id=$1`, event.ID)
			record(event)
			if process(t, s) {
				t.Fatal("unknown retried")
			}
			event.ID = id(105)
			record(event)
			src.valid = false
			want("skipped")
			src.valid = true
			event.ID = id(106)
			record(event)
			in = input(c)
			in.Recipient = "next@owned.test"
			c = save(t, s, token, in)
			want("skipped")
			event.ID = id(107)
			record(event)
			if err := s.auth.ResetAdministratorPassword(ctx, "administrator", "RecoveredTest123"); err != nil {
				t.Fatal(err)
			}
			want("skipped")
			if sink.count.Load() != 4 {
				t.Fatal("wire count", sink.count.Load())
			}
		})
	}
}
