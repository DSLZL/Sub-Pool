package connection

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestOperationsOverview(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	c := save(t, s, token, "https://example.invalid")
	v, err := s.GetOverview(ctx, token, "")
	if err != nil || v.WalletReview == nil || *v.WalletReview != 0 || v.PricingReview == nil || *v.PricingReview != 0 || v.Dispatch == nil || v.Dispatch.Review != 0 {
		t.Fatal("zero", err, v)
	}
	seedConnectionImpact(t, db, *c.SourceID, "A")
	exec(t, db, `INSERT INTO dispatch_events(pause_id,account_id,actor,action,occurred_at,snapshot)
 SELECT id,account_id,'worker','interrupted',now(),jsonb_build_object('id',id::text,'state',state) FROM dispatch_pauses`)
	exec(t, db, `INSERT INTO weekly_wallet_issuances(binding_id,recorded_at,basis,application_id,snapshot)
 SELECT binding_id,attempted_at,repeat('a',64),id,'{"amount":"1"}' FROM wallet_application_requests ORDER BY id DESC LIMIT 1`)
	v, err = s.GetOverview(ctx, token, "")
	if err != nil || v.WalletReview == nil || *v.WalletReview != 3 || v.PricingReview == nil || *v.PricingReview != 1 || v.Dispatch == nil || v.Dispatch.Review != 1 {
		t.Fatal("review", err, v)
	}
	q := operationsQuery{State: "open", Limit: 2}
	page, err := s.Operations(ctx, token, q)
	if err != nil || page.Total == nil || *page.Total != 3 || len(page.Entries) != 2 || page.Next == nil {
		t.Fatal("page", err, page)
	}
	q.After = *page.Next
	next, err := s.Operations(ctx, token, q)
	if err != nil || len(next.Entries) != 1 || next.Next != nil || next.Entries[0].Application == page.Entries[0].Application || next.Entries[0].Application == page.Entries[1].Application {
		t.Fatal("cursor", next, err)
	}
	exec(t, db, `ALTER TABLE wallet_application_results RENAME TO offline_results`)
	v, err = s.GetOverview(ctx, token, "")
	if err != nil || v.WalletReview != nil || v.Dispatch == nil || v.Dispatch.Review != 1 || v.PricingReview == nil {
		t.Fatal("partial overview", v, err)
	}
	page, err = s.Operations(ctx, token, operationsQuery{State: "open", Limit: 10})
	if err != nil || page.Total != nil || !slices.Contains(page.Unavailable, "wallet") {
		t.Fatal("partial operations", page, err)
	}
}

func requireOperation(t *testing.T, s *Service, token, state, reason string) operationIssue {
	t.Helper()
	page, err := s.Operations(context.Background(), token, operationsQuery{State: state, Limit: 100})
	if err != nil || page.Total == nil {
		t.Fatal("incomplete", page.Unavailable, err)
	}
	for _, v := range page.Entries {
		if v.Reason == reason {
			return v
		}
	}
	t.Fatal("missing operation", state, reason, page.Entries)
	return operationIssue{}
}
func TestOperationsWeekly(t *testing.T) { testAllowanceFlow(t, "operations") }

func TestOperationsReadFailure(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	up, f := monitoringServer(t)
	c := save(t, s, token, up.URL)
	a := passiveManaged(t, s, token, c, 1)
	policy, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	policy.Enabled = true
	if _, err = s.UpdateMonitoringConfig(ctx, token, policy); err != nil {
		t.Fatal(err)
	}
	collect := func(mode int32) {
		f.mode.Store(mode)
		queueAccount(t, s, token, c, a.ID)
		processQueued(t, s)
		if _, err = s.processOperations(ctx); err != nil {
			t.Fatal(err)
		}
	}
	collect(3)
	original := requireOperation(t, s, token, "open", "stale")
	day := time.Now().UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	if _, err = s.QueueUsageDays(ctx, token, UsageCaptureInput{AccountReadInput: readInput(a, c), StartAt: day.Format(time.RFC3339), EndAt: day.Add(24 * time.Hour).Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `UPDATE usage_day_jobs SET retry_at=now()-interval '1 day'`)
	exec(t, db, `UPDATE monitoring_worker SET heartbeat_at=now()-interval '1 minute'`)
	overview, err := s.getOverview(ctx, token, "", true)
	if err != nil || overview.Operations == nil || overview.Operations.Total == nil || !slices.ContainsFunc(overview.Operations.Entries, func(r operationIssue) bool {
		return r.Kind == "usage" && r.Account == a.ID && r.Start.Equal(day) && r.End.Equal(day.Add(24*time.Hour)) && r.Action == "usage"
	}) {
		t.Fatal("usage day", overview.Operations, err)
	}
	if r := requireOperation(t, s, token, "open", "heartbeat_late"); r.Kind != "background" || r.Action != "jobs" {
		t.Fatal(r)
	}
	advanceCollectionFixture(t, db)
	collect(7)
	failed := requireOperation(t, s, token, "open", "stale")
	if failed.ID != original.ID || failed.Attempt == nil || failed.Next == nil || len(failed.Steps) <= len(original.Steps) {
		t.Fatal(failed)
	}
	before := f.calls.Load()
	if _, err = s.processOperations(ctx); err != nil || f.calls.Load() != before {
		t.Fatal("bypassed backoff", err)
	}
	advanceCollectionFixture(t, db)
	collect(0)
	if restored := requireOperation(t, s, token, "resolved", "stale"); restored.ID != original.ID || restored.Result != "recovered" {
		t.Fatal(restored)
	}
	advanceCollectionFixture(t, db)
	collect(3)
	repeated := requireOperation(t, s, token, "open", "stale")
	if repeated.ID == original.ID {
		t.Fatal("recurrence has no independent trace")
	}
	exec(t, db, `UPDATE managed_accounts SET monitoring=false WHERE id=$1`, a.ID)
	if _, err = s.processOperations(ctx); err != nil {
		t.Fatal(err)
	}
	if stopped := requireOperation(t, s, token, "resolved", "stale"); stopped.ID != repeated.ID || stopped.Result != "paused" || stopped.Notice {
		t.Fatal("paused monitor announced recovery", stopped)
	}
}
func checkWeeklyOperations(t *testing.T, s *Service, token string, m Participant, pool string, interval int) {
	ctx := context.Background()
	exec(t, s.pool, `UPDATE pools SET weekly_wallet=jsonb_set(weekly_wallet,'{auto_allocate}','false') WHERE id=$1`, pool)
	requireOperation(t, s, token, "waiting", "automatic_disabled")
	exec(t, s.pool, `UPDATE pools SET weekly_wallet=jsonb_set(weekly_wallet,'{auto_allocate}','true') WHERE id=$1`, pool)
	setTestWriteGrant(t, s, token, writeWallet, false)
	if blocked := requireOperation(t, s, token, "waiting", "settlement"); blocked.Result != writeGrantNeeded {
		t.Fatal("revoked wallet grant", blocked)
	}
	if _, err := s.processWeeklyWallet(ctx, ""); err != nil {
		t.Fatal(err)
	}
	setTestWriteGrant(t, s, token, writeWallet, true)
	scan := func() {
		t.Helper()
		if _, err := s.processOperations(ctx); err != nil {
			t.Fatal(err)
		}
	}
	scan()
	first := requireOperation(t, s, token, "waiting", "settlement")
	if first.Member != m.ID || first.Pool != pool || first.Next == nil {
		t.Fatal(first)
	}
	s.clock = func() time.Time { return first.First.Add(time.Duration(interval+1) * time.Second) }
	scan()
	late := requireOperation(t, s, token, "open", "settlement")
	if late.ID != first.ID || late.Result != "overdue" {
		t.Fatal(late)
	}
	// A concurrent read can take the next slot after preflight, before the single POST.
	release, err := s.EnableUpstreamLimits(ctx, s.pool, s.pool.Config().ConnConfig.RuntimeParams["application_name"], 4, 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	exec(t, s.pool, `CREATE FUNCTION occupy_write_slot() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
	  UPDATE upstream_request_budgets SET next_at=clock_timestamp()+interval '100 milliseconds';
	  RETURN NEW;
	END $$;
	CREATE TRIGGER occupy_write_slot AFTER INSERT ON wallet_application_requests FOR EACH ROW EXECUTE FUNCTION occupy_write_slot()`)
	if _, err := s.processWeeklyWallet(ctx, ""); err != nil {
		t.Fatal(err)
	}
	scan()
	done := requireOperation(t, s, token, "resolved", "settlement")
	if done.ID != late.ID || done.Result != "applied" || done.Steps[len(done.Steps)-1].Reference == "" {
		t.Fatal("recovery", done)
	}
	view, err := s.WalletBreakdown(ctx, token, breakdownQuery{ParticipantID: m.ID, Limit: 1})
	if err != nil || len(view.Sources) != 1 || view.Total != 1 || view.Changes[0].Kind != "settlement" {
		t.Fatal("member settlement", view, err)
	}
	if r := view.Sources[0]; r.Reason != "settled" || r.Issued != view.Changes[0].Amount || r.Expected == "" || r.Reset == nil || r.Used == "" || r.Remaining == "" || r.Covered == nil {
		t.Fatal("member weekly summary", r)
	}
	if _, err := s.processWeeklyWallet(ctx, ""); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM weekly_wallet_issuances`).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	exec(t, s.pool, `UPDATE weekly_wallet_issuances SET snapshot=jsonb_set(snapshot,'{contributions,0,gross}','"130"')`)
	s.clock = func() time.Time { return first.End.Add(time.Minute) }
	scan()
	historical := requireOperation(t, s, token, "open", "short")
	if historical.Action != "history" || historical.Result != "manual_review" {
		t.Fatal(historical)
	}
	if _, err := s.processWeeklyWallet(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM wallet_application_requests`).Scan(&count); err != nil || count != 1 {
		t.Fatal("automatic historical write", count, err)
	}
	page, err := s.Reconciliation(ctx, token, reconciliationQuery{Record: historical.Record, PoolID: pool, WalletApplicationQuery: WalletApplicationQuery{Limit: 1, ParticipantID: m.ID}})
	if err != nil || len(page.Entries) != 1 || page.Entries[0].ID != historical.Record {
		t.Fatal("historic target", page, err)
	}
	exec(t, s.pool, `UPDATE pools SET weekly_wallet=jsonb_set(weekly_wallet,'{calibrate_balance}','true') WHERE id=$1`, pool)
	if r := requireOperation(t, s, token, "open", "expired_credit"); r.Action != "calibrate" || r.Pool != pool || r.Member != m.ID || !r.End.Equal(*first.End) {
		t.Fatal(r)
	}
}
