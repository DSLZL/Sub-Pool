package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/fakesub2api"
)

func TestWalletLocalUsageUsesPublishedCurrentBinding(t *testing.T) {
	f := newWalletFixture(t, true)
	ctx := context.Background()
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	started := day.Add(-time.Hour)
	exec(t, f.db, `UPDATE participant_bindings SET started_at=$2::timestamptz-interval '2 days',ended_at=$2 WHERE id=$1`, f.p.Binding.ID, started)
	if err := f.db.QueryRow(ctx, `INSERT INTO participant_bindings(participant_id,source_id,upstream_user_id,snapshot,started_at)
		SELECT participant_id,source_id,upstream_user_id,snapshot,$2 FROM participant_bindings WHERE id=$1 RETURNING id::text`, f.p.Binding.ID, started).Scan(&f.p.Binding.ID); err != nil {
		t.Fatal(err)
	}

	first, err := f.s.RefreshWallet(ctx, f.token, walletExpected(f.p, f.c, "0"))
	if err != nil || first.LocalUsageSources == nil || first.LocalUsageSources.State != "insufficient" ||
		first.LocalUsageSources.FirstDay != nil || first.Balance.Value == nil || first.FrozenBalance.Value == nil {
		t.Fatal("missing local coverage erased native money or implied no usage", first, err)
	}

	a := adoptManaged(t, f.s, f.token, f.c, 1, "Published")
	b := adoptManaged(t, f.s, f.token, f.c, 2, "Staging")
	c := adoptManaged(t, f.s, f.token, f.c, 3, "Historical attribution")
	d := adoptManaged(t, f.s, f.token, f.c, 4, "Prior connection")

	capture := func(a ManagedAccount, on, at time.Time, rev string, staging bool) string {
		t.Helper()
		tx, err := f.db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		var id string
		snapshot := UsageCapture{AccountID: a.ID, SourceID: a.SourceID, ConnectionRevision: rev, UpstreamAccountID: a.UpstreamID, State: "exhausted"}
		if err = tx.QueryRow(ctx, `INSERT INTO usage_captures(account_id,captured_at,snapshot,collection_day,staging)
			VALUES($1,now(),$2,$3,$4) RETURNING id::text`, a.ID, snapshot, on.Format(weeklyDate), staging).Scan(&id); err != nil {
			t.Fatal(err)
		}
		user := f.p.Binding.UpstreamUserID
		fact := UsageFact{ID: "1", UserID: &user, CreatedAt: at}
		if _, err = tx.Exec(ctx, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact) VALUES($1,1,$2)`, id, fact); err != nil {
			t.Fatal(err)
		}
		if err = attributeUsage(ctx, tx, id, a.SourceID, []UsageFact{fact}); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return id
	}
	job := func(a ManagedAccount, on time.Time, published, work *string) {
		t.Helper()
		exec(t, f.db, `INSERT INTO usage_day_jobs(source_id,account_id,connection_revision,fingerprint,day,
			scheduled,state,published_capture_id,work_capture_id)
			SELECT source_id,id,$2,resource_fingerprint,$3,true,'collecting',$4,$5 FROM managed_accounts WHERE id=$1`,
			a.ID, f.c.Revision, on.Format(weeklyDate), published, work)
	}
	known := capture(a, day, day, f.c.Revision, false)
	work := capture(a, day, day.Add(time.Second), f.c.Revision, true)
	job(a, day, &known, &work)
	pending := capture(b, day, day, f.c.Revision, true)
	job(b, day, nil, &pending)
	before := day.AddDate(0, 0, -1)
	historical := capture(c, before, started.Add(-time.Second), f.c.Revision, false)
	job(c, before, &historical, nil)
	oldRev := capture(d, day, day, "1", false)
	job(d, day, &oldRev, nil)
	var oldBinding bool
	if err = f.db.QueryRow(ctx, `SELECT binding_id::text<>$2 FROM usage_attributions WHERE capture_id=$1`, historical, f.p.Binding.ID).Scan(&oldBinding); err != nil || !oldBinding {
		t.Fatal("historical fixture did not retain its old binding", err)
	}
	r, err := f.s.RefreshWallet(ctx, f.token, walletExpected(f.p, f.c, first.ID))
	if err != nil || r.UsageSources != nil || r.LocalUsageSources == nil || f.usageRequests.Load() != 0 {
		t.Fatal("wallet did not use independent local evidence", r, err)
	}
	local := r.LocalUsageSources
	if local.State != "recorded" || len(local.Accounts) != 1 || local.Accounts[0].ManagedAccountID == nil ||
		*local.Accounts[0].ManagedAccountID != a.ID || local.PublishedAccountDays != "2" || local.PendingAccountDays != "2" ||
		local.FirstDay == nil || *local.FirstDay != before.Format(weeklyDate) || local.LastDay == nil || *local.LastDay != day.Format(weeklyDate) {
		t.Fatal("invalid source identity, published capture, current binding or coverage", local)
	}
	member, err := f.s.auth.CreateUser(ctx, f.token, auth.UserCreate{Username: "source-reader", Password: "ReaderPassword123", Enabled: true, Grants: auth.Grants{Features: []string{"balances"}, AccountIDs: []string{a.ID}, ParticipantIDs: []string{f.p.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	_, reader, err := f.s.auth.Login(ctx, member.Username, "ReaderPassword123", netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	view, err := f.s.GetWallet(ctx, reader, f.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(view)
	if bytes.Contains(body, []byte("usage_sources")) || bytes.Contains(body, []byte("upstream_account_id")) || view.LatestRead == nil {
		t.Fatal("restricted wallet view leaked source metadata or dropped balance", view)
	}
	if _, err = f.s.listWalletHistory(ctx, reader, f.p.ID, "wallet", "0", 100, "", ""); !errors.Is(err, auth.ErrForbidden) {
		t.Fatal("administrator evidence reached a scoped balances reader", err)
	}

	legacy := WalletUsageSources{
		StartedAt: time.Now().UTC(), CapturedAt: time.Now().UTC(), State: "exhausted", PagesRead: 1,
		Read:          Check{ID: "usage.read", State: "available", Reason: "VERIFIED_READ"},
		UpstreamTotal: &local.PublishedAccountDays, ScannedCount: "2",
		Accounts:    []WalletUsageSource{{UpstreamAccountID: "1", ManagedAccountID: &a.ID}, {UpstreamAccountID: "5"}},
		Limitations: []string{"RETENTION_UNVERIFIED", "OFFSET_SNAPSHOT_UNVERIFIED", "WALLET_DEDUCTION_UNVERIFIED", "FULL_WALLET_OWNERSHIP_UNVERIFIED"},
	}
	exec(t, f.db, `UPDATE wallet_reads SET snapshot=(snapshot-'local_usage_sources') || jsonb_build_object('usage_sources',$2::jsonb) WHERE id=$1`, first.ID, legacy)
	restarted, err := New(f.db, auth.New(f.db), bytes.Repeat([]byte{7}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	history, err := restarted.listWalletHistory(ctx, f.token, f.p.ID, "wallet", "0", 100, "", "")
	if err != nil || len(history.WalletReads) != 2 || history.WalletReads[0].UsageSources == nil ||
		history.WalletReads[0].LocalUsageSources != nil || history.WalletReads[0].UsageSources.Accounts[1].ManagedAccountID != nil ||
		history.WalletReads[1].LocalUsageSources == nil || history.WalletReads[1].LocalUsageSources.State != "recorded" {
		t.Fatal("legacy or local receipt lost on read after restart", history, err)
	}

	other := httptest.NewServer(fakesub2api.New(fakesub2api.Options{}))
	defer other.Close()
	otherConfig := save(t, f.s, f.token, other.URL)
	otherMember := createParticipant(t, f.s, f.token, otherConfig, 21, "Same native ID on other source")
	otherRead, err := f.s.RefreshWallet(ctx, f.token, walletExpected(otherMember, otherConfig, "0"))
	if err != nil || otherRead.LocalUsageSources == nil || otherRead.LocalUsageSources.State != "insufficient" ||
		otherRead.LocalUsageSources.PublishedAccountDays != "0" || otherRead.LocalUsageSources.PendingAccountDays != "0" {
		t.Fatal("a separate source inherited local usage", otherRead, err)
	}
}

func TestWalletLocalUsageTimeoutPreservesBalance(t *testing.T) {
	f := newWalletFixture(t, true)
	ctx := context.Background()
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `LOCK TABLE usage_day_jobs IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	r, err := f.s.RefreshWallet(ctx, f.token, walletExpected(f.p, f.c, "0"))
	if err != nil || r.Balance.Value == nil || r.FrozenBalance.Value == nil || r.ID == "" ||
		r.LocalUsageSources == nil || r.LocalUsageSources.State != "unavailable" || f.usageRequests.Load() != 0 {
		t.Fatal("isolated local timeout erased native wallet read", r, err)
	}
	view, err := f.s.GetWallet(ctx, f.token, f.p.ID)
	if err != nil || view.LastConfirmedRead == nil || view.LastConfirmedRead.ID != r.ID || view.LastConfirmedRead.LocalUsageSources.State != "unavailable" {
		t.Fatal("confirmed balance and unavailable source evidence did not persist independently", view, err)
	}
}
