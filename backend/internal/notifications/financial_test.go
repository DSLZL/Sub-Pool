package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"sub-pool/backend/internal/auth"
)

func insertArchivedFinancial(ctx context.Context, tx pgx.Tx, c Configuration, e FinancialEvidence, reason string) error {
	evidence, err := json.Marshal(e)
	if err != nil {
		return err
	}
	subjectType := "participant"
	participant := &e.SubjectID
	if e.Kind == "estimate_changed" {
		subjectType, participant = "account", nil
	}
	key := "financial:" + e.Kind + ":" + e.RecordID + ":" + e.PreviousID
	_, err = tx.Exec(ctx, `INSERT INTO notifications(event_key,kind,subject_type,subject_id,participant_id,source_id,
		connection_revision,subject_revision,config_revision,channel,from_address,recipient_address,subject,body,event_reason,
		created_at,state,reason,financial_evidence)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,'Legacy simulated evidence','Retained historical notification',
		$13,clock_timestamp(),'queued','QUEUED',$14::jsonb-'native')`, key, e.Kind, subjectType, e.SubjectID, participant, e.SourceID,
		e.ConnectionRevision, e.SubjectRevision, c.Revision, c.Channel, c.From, c.Recipient, reason, evidence)
	return err
}

func TestFinancialDatabaseRejectsMissingCurrentIdentity(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	exec(t, s.pool, `INSERT INTO connection_sources(id,base_url,created_at) VALUES ($1,'https://owned.invalid',clock_timestamp())`, id(101))
	exec(t, s.pool, `UPDATE notification_config SET financial_enabled=true`)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e := FinancialEvidence{Kind: "balance_low", SubjectID: id(102), SourceID: id(101), ConnectionRevision: "1", SubjectRevision: "1", RecordID: "1", PreviousID: "0", AccountIDs: []string{id(103)}, AsOf: time.Now().UTC().Truncate(time.Microsecond)}
	if err = RecordFinancial(ctx, tx, e, "Conditional simulated evidence."); !errors.Is(err, auth.ErrInput) {
		t.Fatal("new financial event accepted without its native basis", err)
	}
	c := Configuration{Revision: "1", Channel: "smtp", From: "sender@owned.test", Recipient: "admin@owned.test"}
	if err = insertArchivedFinancial(ctx, tx, c, e, "SIMULATED_BALANCE_BELOW_TARGET"); err == nil {
		err = tx.Commit(ctx)
	}
	_ = tx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"connection_revision", "subject_revision", "participant_id", "financial_evidence"} {
		t.Run(column, func(t *testing.T) {
			tx, err := s.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			_, err = tx.Exec(ctx, `UPDATE notifications SET `+column+`=NULL`)
			var check *pgconn.PgError
			if !errors.As(err, &check) || check.Code != "23514" {
				t.Fatal("missing financial identity passed native constraint", column, err)
			}
		})
	}
}

type financialFixtureSource struct {
	checks    int
	invalidAt int
}

func (*financialFixtureSource) FinancialNotificationSupport(context.Context, pgx.Tx) (FinancialSupport, error) {
	return FinancialSupport{NativeSourceID: id(101)}, nil
}
func (f *financialFixtureSource) ValidateFinancialNotification(context.Context, pgx.Tx, FinancialEvidence) (bool, error) {
	f.checks++
	return f.invalidAt == 0 || f.checks < f.invalidAt, nil
}

func TestFinancialActivationDedupeCurrentEvidenceAndScope(t *testing.T) {
	s, token := setup(t)
	ctx := context.Background()
	sink := newSink(t)
	source := &financialFixtureSource{}
	s.Financial = source
	c := sinkConfig(t, s, token, sink)
	if c.FinancialEnabled || !c.Capabilities[0].Available || c.Capabilities[0].Effective {
		t.Fatal("upgrade activated notifications", c)
	}
	exec(t, s.pool, `INSERT INTO connection_sources(id,base_url,created_at) VALUES ($1,'https://owned.invalid',clock_timestamp())`, id(101))
	evidence := FinancialEvidence{Kind: "balance_low", SubjectID: id(102), SourceID: id(101), ConnectionRevision: "2", SubjectRevision: "3", RecordID: "2", PreviousID: "1", AccountIDs: []string{id(103), id(104)}, AsOf: time.Now().UTC().Truncate(time.Microsecond), Native: NativeFinancialEvidence{BindingID: "1", CycleKey: strings.Repeat("a", 64)}}
	record := func(e FinancialEvidence) {
		t.Helper()
		e.Native.PolicyRevision = c.Revision
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if err = RecordFinancial(ctx, tx, e, "Native wallet balance below the confirmed issuance threshold."); err == nil {
			err = tx.Commit(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	record(evidence)
	var count int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM notifications`).Scan(&count); err != nil || count != 0 {
		t.Fatal("default-off produced outbox", count, err)
	}
	in := input(c)
	in.FinancialEnabled = true
	in.Preferences.BalanceLow = true
	in.ActivateNative = &evidence.SourceID
	c = save(t, s, token, in)
	if !c.Capabilities[0].Effective {
		t.Fatal("explicit activation not effective")
	}
	record(evidence)
	record(evidence)
	duplicate := evidence
	duplicate.RecordID = "3"
	duplicate.Native = NativeFinancialEvidence{BindingID: "1", CycleKey: strings.Repeat("b", 64)}
	record(duplicate)
	page, err := s.List(ctx, token, Query{After: "0", Limit: 100})
	if err != nil || len(page.Notifications) != 2 || page.Notifications[0].State != "queued" || page.Notifications[1].Reason != "DUPLICATE_WINDOW" {
		t.Fatal("financial event dedupe", page, err)
	}
	if !process(t, s) || process(t, s) || sink.count.Load() != 1 {
		t.Fatal("financial mail duplicated")
	}
	user, err := s.auth.CreateUser(ctx, token, auth.UserCreate{Username: "financial.reader", Password: "OwnedTestPassword123", Enabled: true, Grants: auth.Grants{Features: []string{"notifications"}, AccountIDs: []string{id(103)}, ParticipantIDs: []string{id(102)}}})
	if err != nil {
		t.Fatal(err)
	}
	_, reader, err := s.auth.Login(ctx, user.Username, "OwnedTestPassword123", netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	page, err = s.List(ctx, reader, Query{After: "0", Limit: 100})
	if err != nil || len(page.Notifications) != 0 {
		t.Fatal("hidden whole-wallet source leaked", page, err)
	}
	exec(t, s.pool, `UPDATE auth_users SET account_ids=$2,revision=revision+1 WHERE id=$1`, user.ID, []string{id(103), id(104)})
	page, err = s.List(ctx, reader, Query{After: "0", Limit: 100})
	if err != nil || len(page.Notifications) != 2 || page.Notifications[0].Details != nil || page.Notifications[0].Reason != "ACCEPTED" {
		t.Fatal("safe financial summary missing", page, err)
	}
	exec(t, s.pool, `UPDATE auth_users SET participant_ids='{}',revision=revision+1 WHERE id=$1`, user.ID)
	page, err = s.List(ctx, reader, Query{After: "0", Limit: 100})
	if err != nil || len(page.Notifications) != 0 {
		t.Fatal("participant scope contraction leaked", page, err)
	}
	// A separate configuration revision creates a fresh event, but current evidence must still survive the final wait.
	c = save(t, s, token, input(c))
	evidence.RecordID = "4"
	evidence.Native.CycleKey = strings.Repeat("c", 64)
	record(evidence)
	source.checks = 0
	source.invalidAt = 2
	process(t, s)
	page, err = s.List(ctx, token, Query{After: "0", Limit: 100})
	if err != nil || page.Notifications[2].Reason != "FINANCIAL_EVENT_UNAVAILABLE" || sink.count.Load() != 1 {
		t.Fatal("stale final evidence sent", page, err)
	}
}

func TestFinancialKindsKeepFactualSMTPUnknownWithoutReplay(t *testing.T) {
	s, token := setup(t)
	ctx := context.Background()
	sink := newSink(t)
	s.Financial = &financialFixtureSource{}
	c := sinkConfig(t, s, token, sink)
	in := input(c)
	in.FinancialEnabled = true
	in.Preferences = Preferences{true, true, true, true}
	sourceID := id(101)
	in.ActivateNative = &sourceID
	exec(t, s.pool, `INSERT INTO connection_sources(id,base_url,created_at) VALUES ($1,'https://owned.invalid',clock_timestamp())`, id(101))
	c = save(t, s, token, in)
	for i, event := range []struct{ kind, legacyReason string }{
		{"balance_low", "SIMULATED_BALANCE_BELOW_TARGET"},
		{"recommendation_changed", "SIMULATED_RECOMMENDATION_CHANGED"},
		{"estimate_changed", "SIMULATED_ESTIMATE_CAPACITY_CHANGED"},
	} {
		kind := event.kind
		sink.mode.Store(int32(i))
		native := NativeFinancialEvidence{PolicyRevision: c.Revision}
		if kind != "estimate_changed" {
			native.BindingID = "1"
		}
		if kind == "balance_low" {
			native.CycleKey = strings.Repeat("a", 64)
		}
		e := FinancialEvidence{Kind: kind, SubjectID: id(103 + i), SourceID: sourceID, ConnectionRevision: "2", SubjectRevision: "1", RecordID: "2", PreviousID: "1", AccountIDs: []string{id(103 + i)}, AsOf: time.Now().UTC().Truncate(time.Microsecond), Native: native}
		archived := e
		archived.SubjectID = id(113 + i)
		archived.AccountIDs = []string{archived.SubjectID}
		archived.Native = NativeFinancialEvidence{}
		if kind == "balance_low" {
			archived.PreviousID = "0"
		}
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = insertArchivedFinancial(ctx, tx, c, archived, event.legacyReason); err == nil {
			err = RecordFinancial(ctx, tx, e, "Native financial evidence.")
		}
		if err == nil {
			err = tx.Commit(ctx)
		}
		_ = tx.Rollback(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !process(t, s) {
			t.Fatal("event not processed")
		}
	}
	exec(t, s.pool, `UPDATE notifications SET state='dispatching',reason='DISPATCHING',started_at=clock_timestamp() WHERE state='queued' AND kind='recommendation_changed'`)
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = recoverDispatches(ctx, conn)
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	page, err := s.List(ctx, token, Query{After: "0", Limit: 100})
	if err != nil || len(page.Notifications) != 6 {
		t.Fatal(page, err)
	}
	for i, state := range []string{"accepted", "failed", "unknown"} {
		if page.Notifications[2*i+1].State != state {
			t.Fatal("fabricated financial delivery outcome", page.Notifications[2*i+1])
		}
	}
	for i, state := range []string{"queued", "dispatching", "queued"} {
		row := page.Notifications[2*i]
		if row.State != state || row.Details == nil || !strings.HasPrefix(row.Details.EventReason, "SIMULATED_") {
			t.Fatal("legacy notification state or evidence changed", row)
		}
	}
	if process(t, s) || sink.count.Load() != 3 {
		t.Fatal("financial transport was replayed")
	}
}
