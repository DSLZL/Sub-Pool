package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
)

func walletTestCycle(pool, account string, at time.Time, gross string) weeklyWalletContribution {
	return weeklyWalletContribution{
		weeklyWalletCycle: weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{pool, account}, Start: at, End: at.Add(nativeWeek)},
		Gross:             gross, Spent: "0", OpeningDebt: "0", Covered: "0", UsedToCover: "0",
	}
}

func TestWeeklyWalletGroupNativeSettlement(t *testing.T) {
	t.Run("manual", func(t *testing.T) { testWeeklyWalletGroupNativeSettlement(t, false, false) })
	t.Run("automatic", func(t *testing.T) { testWeeklyWalletGroupNativeSettlement(t, true, false) })
	t.Run("only contributions with usage evidence", func(t *testing.T) { testWeeklyWalletGroupNativeSettlement(t, true, true) })
}

func testWeeklyWalletGroupNativeSettlement(t *testing.T, automatic, partial bool) {
	s, db, token := setup(t)
	ctx := context.Background()
	startA := time.Now().UTC().Truncate(time.Minute).Add(-48 * time.Hour)
	expectedCredit := 68.33
	if partial {
		expectedCredit = 60.83
	}
	starts := map[int]time.Time{8: startA, 9: startA.Add(-24 * time.Hour), 10: startA.Add(-12 * time.Hour)}
	points := map[int]time.Time{8: starts[8].Add(time.Hour), 9: starts[9].Add(time.Hour), 10: starts[10].Add(time.Hour)}
	percent := map[int]int{8: 10, 9: 8, 10: 8}
	type use struct {
		id, account, user, billing int
		cost                       json.Number
		at                         time.Time
	}
	uses := []use{
		{1, 8, 22, 0, "12", startA.Add(30 * time.Minute)},
		{2, 8, 23, 0, "12", startA.Add(90 * time.Minute)},
		{3, 8, 0, 0, "12.0000000001", startA.Add(150 * time.Minute)},
		{4, 8, 21, 1, "1", startA.Add(160 * time.Minute)},
		{5, 10, 21, 0, "2", startA.Add(160 * time.Minute)},
	}
	for _, id := range []int{9, 10} {
		for sample := range 3 {
			uses = append(uses, use{10*id + sample, id, 21, 0, "2.4", starts[id].Add(time.Duration(30+60*sample) * time.Minute)})
		}
	}
	var mu sync.Mutex
	balance, writes := 45.0, 0
	hideProof, blockB := false, false
	usageReads, settingsReads := 0, 0
	ledger := []map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path, q := r.URL.Path, r.URL.Query()
		switch {
		case path == "/api/v1/admin/system/version":
			respond(w, map[string]string{"version": "0.2.23"})
		case path == "/api/v1/admin/groups/0/model-allowlist-candidates":
			respond(w, map[string][]string{"models": {"gpt-5"}})
		case path == "/api/v1/admin/settings":
			settingsReads++
			respond(w, map[string]bool{"affiliate_admin_recharge_enabled": false})
		case strings.HasPrefix(path, "/api/v1/admin/accounts/"):
			id, _ := strconv.Atoi(strings.TrimPrefix(path, "/api/v1/admin/accounts/"))
			a := fullManagedAccount(id, "weekly-group-"+strconv.Itoa(id))
			a["extra"] = map[string]any{"codex_usage_updated_at": points[id], "codex_5h_window_minutes": 0,
				"codex_7d_window_minutes": 10080, "codex_7d_used_percent": percent[id], "codex_7d_reset_at": starts[id].Add(nativeWeek)}
			respond(w, a)
		case path == "/api/v1/admin/usage":
			usageReads++
			id, _ := strconv.Atoi(q.Get("account_id"))
			if q.Has("user_id") || q.Has("billing_type") {
				t.Error("the wallet issued a native usage query")
			}
			if id == 9 && blockB {
				http.Error(w, "read unavailable", http.StatusForbidden)
				return
			}
			size, _ := strconv.Atoi(q.Get("page_size"))
			page, _ := strconv.Atoi(q.Get("page"))
			items := []map[string]any{}
			for _, item := range uses {
				if item.account != id || item.at.Format(weeklyDate) != q.Get("start_date") {
					continue
				}
				items = append(items, map[string]any{"id": item.id, "account_id": id, "user_id": item.user, "model": "gpt-5",
					"created_at": item.at, "billing_type": item.billing, "total_cost": item.cost, "actual_cost": item.cost})
			}
			total := len(items)
			if q.Get("sort_order") == "desc" {
				sort.Slice(items, func(i, j int) bool { return items[i]["id"].(int) > items[j]["id"].(int) })
			}
			from := min(total, (page-1)*size)
			respond(w, map[string]any{"items": items[from:min(total, from+size)], "total": total, "page": page, "page_size": size})
		case path == "/api/v1/admin/users/21/balance":
			var in struct {
				Balance   float64 `json:"balance"`
				Operation string  `json:"operation"`
				Notes     string  `json:"notes"`
			}
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&in) != nil || in.Balance != expectedCredit || in.Operation != "add" || in.Notes == "" {
				t.Errorf("wanted one credit of %v, got %+v", expectedCredit, in)
				http.Error(w, "bad adjustment", http.StatusBadRequest)
				return
			}
			balance += in.Balance
			writes++
			ledger = append(ledger, map[string]any{"id": writes, "notes": in.Notes, "type": "admin_balance", "status": "used", "used_by": 21, "value": in.Balance})
			if hideProof {
				http.Error(w, "acknowledgement lost", http.StatusBadGateway)
				return
			}
			respond(w, map[string]int{"id": 21})
		case strings.HasSuffix(path, "/balance-history") && q.Get("page_size") == "1":
			respond(w, map[string]any{"items": []any{}, "total": 0, "page": 1, "page_size": 1, "pages": 1, "total_recharged": 0})
		case path == "/api/v1/admin/users/21/balance-history":
			items := ledger
			if hideProof {
				items = []map[string]any{}
			}
			respond(w, map[string]any{"items": items, "total": len(items), "page": 1, "page_size": 100})
		case strings.HasPrefix(path, "/api/v1/admin/users/"):
			id, _ := strconv.Atoi(strings.TrimPrefix(path, "/api/v1/admin/users/"))
			row := nativeUserRow(id)
			row["balance"], row["frozen_balance"] = 0, 0
			if id == 21 {
				row["balance"] = balance
			}
			respond(w, row)
		default:
			t.Errorf("unexpected upstream request: %s", path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := save(t, s, token, server.URL)
	a := passiveManaged(t, s, token, c, 8)
	b := passiveManaged(t, s, token, c, 9)
	accountC := passiveManaged(t, s, token, c, 10)
	member := createParticipant(t, s, token, c, 21, "Across two pools")
	other := createParticipant(t, s, token, c, 22, "Second member")
	third := createParticipant(t, s, token, c, 23, "Third member")
	exec(t, db, `UPDATE participant_bindings SET started_at=$2 WHERE id=$1`, member.Binding.ID, starts[9])

	pool := savePool(t, s, token, PoolUpdate{PoolInput: poolInput(c, []ManagedAccount{a, b}, []Participant{member, other, third}, []string{"25", "0.001", "40"})})
	second := savePool(t, s, token, PoolUpdate{PoolInput: poolInput(c, []ManagedAccount{accountC}, []Participant{member}, []string{"100"})})
	exec(t, db, `UPDATE pools SET weekly_wallet=weekly_wallet-'calibrate_balance' WHERE id IN ($1,$2)`, pool.PoolID, second.PoolID)
	aCycle := walletTestCycle(pool.PoolID, a.ID, starts[8], "50")
	bCycle := walletTestCycle(pool.PoolID, b.ID, starts[9], "30")
	cCycle := walletTestCycle(second.PoolID, accountC.ID, starts[10], "2")
	aCycle.Phase, aCycle.ContractID, aCycle.LastFormalGross = "advance", pool.ID, "100"
	bCycle.Phase, bCycle.ContractID, bCycle.Gross = "unfunded", pool.ID, "0"
	cCycle.Phase, cCycle.ContractID, cCycle.Gross = "unfunded", second.ID, "0"
	cut := startA.Add(135 * time.Minute)
	exec(t, db, `INSERT INTO weekly_wallet_groups(participant_id,binding_id,pool_ids,phase,period_end,recorded_at,basis,snapshot)
	 VALUES($1,$2,$3,'advance',$4,$5,$6,$7)`, member.ID, member.Binding.ID, []string{pool.PoolID, second.PoolID}, bCycle.End,
		cut, strings.Repeat("0", 64), weeklyWalletGroupPlan{
			Cutoff: cut, Target: "82", Contributions: []weeklyWalletContribution{aCycle, bCycle, cCycle},
		})
	policy, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	policy.Enabled, policy.StaleAfterSeconds = true, 3*24*60*60
	if _, err = s.UpdateMonitoringConfig(ctx, token, policy); err != nil {
		t.Fatal(err)
	}
	collectObservation(t, s, db, token, c, a)
	collectObservation(t, s, db, token, c, b)
	collectObservation(t, s, db, token, c, accountC)
	for _, point := range []struct{ hours, used int }{{2, 20}, {3, 30}} {
		mu.Lock()
		points[8], percent[8] = startA.Add(time.Duration(point.hours)*time.Hour), point.used
		points[9], percent[9] = starts[9].Add(time.Duration(point.hours)*time.Hour), point.hours*8
		points[10], percent[10] = starts[10].Add(time.Duration(point.hours)*time.Hour), point.hours*8
		mu.Unlock()
		collectObservation(t, s, db, token, c, a)
		collectObservation(t, s, db, token, c, b)
		collectObservation(t, s, db, token, c, accountC)
	}
	var estimateCursor, memberCursor string
	fillUsage := func() {
		t.Helper()
		for range 32 {
			memberCursor = queueWalletUsageTestRound(t, s, ctx, memberCursor)
			estimateCursor = collectWeeklyTestRound(t, s, ctx, estimateCursor)
		}
	}
	mu.Lock()
	blockB = true
	mu.Unlock()
	fillUsage()
	collectSettlementForTest(t, s, ctx, token, member.ID)
	mu.Lock()
	beforeBlockedReads := usageReads
	mu.Unlock()
	blocked, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
	if err != nil || blocked.State != "ready" || len(blocked.Issues) != 1 || blocked.Issues[0].AccountID != b.ID ||
		blocked.Proposal == nil || blocked.Proposal.Issuance == nil || blocked.Proposal.Delta != "60.83" {
		details, _ := json.Marshal(blocked)
		t.Fatalf("missing-usage state for %s: %s %v", b.ID, details, err)
	}
	mu.Lock()
	if usageReads != beforeBlockedReads {
		t.Error("waiting recommendation queried native usage")
	}
	blockB = false
	mu.Unlock()
	exec(t, db, `UPDATE usage_day_jobs SET retry_at=now() WHERE state='waiting'`)
	fillUsage()
	collectSettlementForTest(t, s, ctx, token, member.ID)
	var qualifiedID string
	if err = db.QueryRow(ctx, `SELECT id::text FROM native_weekly_estimates WHERE account_id=$1 AND work->>'wallet_capacity' IS NOT NULL
	 ORDER BY id DESC LIMIT 1`, a.ID).Scan(&qualifiedID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	points[8] = points[8].Add(time.Minute)
	if !partial {
		percent[8] = 51
	}
	mu.Unlock()
	collectObservation(t, s, db, token, c, a)
	exec(t, db, `UPDATE monitoring_config SET stale_after_seconds=interval_seconds WHERE singleton`)
	for range 3 {
		memberCursor = queueWalletUsageTestRound(t, s, ctx, memberCursor)
	}
	var scopedDemand bool
	if err = db.QueryRow(ctx, `SELECT EXISTS(
	 SELECT 1 FROM usage_day_jobs WHERE account_id=$1 AND checkpoint #>> '{weekly,wallet_settlement}'='true'
	  AND (checkpoint #>> '{weekly,expires_at}')::timestamptz=$2)`, a.ID, aCycle.End).Scan(&scopedDemand); err != nil || !scopedDemand {
		t.Fatal("idle actual capacity did not request scoped coverage through the active cycle", err)
	}
	mu.Lock()
	readsBeforeProposal := usageReads
	mu.Unlock()
	preview, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
	if err != nil || preview.State != "ready" || preview.Proposal == nil || preview.Proposal.Basis != nil ||
		preview.Proposal.Issuance == nil || preview.Proposal.Delta != "68.33" {
		t.Fatalf("ungranted cross-pool preview: %+v %v", preview, err)
	}
	history, err := s.GetWeeklyWallet(ctx, token, pool.PoolID)
	if err != nil || len(history.Groups) != 1 || history.Enabled || history.AutoAllocate {
		t.Fatalf("preview changed the existing disabled control or history: %+v %v", history, err)
	}
	var requests int
	if err = db.QueryRow(ctx, `SELECT count(*) FROM wallet_application_requests`).Scan(&requests); err != nil || requests != 0 {
		t.Fatal("preview created an application request", requests, err)
	}
	mu.Lock()
	before, sent := balance, writes
	mu.Unlock()
	if before != 45 || sent != 0 {
		t.Fatal("preview dispatched a native adjustment", before, sent)
	}
	setTestWriteGrant(t, s, token, writeWallet, true)
	sampleWallets := func() {
		t.Helper()
		mu.Lock()
		before := settingsReads
		mu.Unlock()
		for range 3 {
			if ran, err := s.processScheduledWallet(ctx); err != nil || !ran {
				t.Fatal("scheduled wallet sample did not run", ran, err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if settingsReads != before+1 {
			t.Fatalf("scheduled reads repeated the connection preflight: %d completed", settingsReads-before)
		}
	}
	sampleWallets()
	exec(t, db, `UPDATE weekly_wallet_recommendations SET snapshot=snapshot-'money_scale' WHERE binding_id=$1`, member.Binding.ID)
	oldQuote, err := s.GetWeeklyWalletRecommendation(ctx, token, member.ID)
	if err != nil || oldQuote.State != "stale" || oldQuote.Proposal != nil {
		t.Fatalf("saved recommendation from before the cent policy can still be confirmed: %+v %v", oldQuote, err)
	}
	quote, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
	if err != nil || quote.Proposal == nil || quote.Proposal.Basis == nil || quote.Proposal.Issuance == nil {
		t.Fatalf("weekly recommendation: %+v %v", quote, err)
	}
	plan := quote.Proposal.Issuance
	if plan.Amount != "68.33" || len(plan.Contributions) != 3 {
		t.Fatalf("cross-pool recommendation: %+v", plan)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	onlyA := &weeklyWalletManual{token: token, selected: map[weeklyWalletAccountKey]bool{{pool.PoolID, a.ID}: true}}
	env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, member.ID, onlyA)
	if err != nil || !active {
		t.Fatal("selected member unavailable", err)
	}
	for _, part := range plan.Contributions {
		if part.AccountID == a.ID {
			env.settlementCutoffs = map[weeklyWalletAccountKey]time.Time{part.weeklyWalletAccountKey: part.Settlement.Cutoff}
		}
	}
	selected, err := s.weeklyIssuanceCandidate(ctx, tx, env, pool.PoolID, onlyA)
	tx.Rollback(ctx)
	if err != nil || selected.entry.Issuance == nil || len(selected.entry.Issuance.Contributions) != 1 ||
		selected.entry.Issuance.Contributions[0].AccountID != a.ID || selected.entry.Issuance.Contributions[0].Share != "25" {
		t.Fatalf("selection escaped the original pool or account: %+v %v", selected.entry.Issuance, err)
	}
	for _, contribution := range plan.Contributions {
		if contribution.AccountID == a.ID && !equalStringPtr(contribution.EstimateID, &qualifiedID) {
			t.Fatalf("group settlement lost the same-cycle actual estimate: %+v", contribution)
		}
	}
	if plan.Contributions[0].Amount != "7.5" || plan.Contributions[1].Amount != "30" || plan.Contributions[2].Amount != "30.83" ||
		plan.Contributions[2].Tail == "0" || plan.Contributions[2].Usage == nil || plan.Contributions[2].Usage.Unattributed != 1 {
		t.Fatalf("credit was assigned to the wrong contribution: %+v", plan.Contributions)
	}
	in := WeeklyWalletApplyInput{PoolID: quote.Pool.ID, ParticipantID: member.ID, Basis: *quote.Proposal.Basis}
	empty := auth.Grants{Features: []string{}, AccountIDs: []string{}, ParticipantIDs: []string{}}
	admin, err := s.auth.CreateUser(ctx, token, auth.UserCreate{Username: "second-admin", Password: "SecondPassword123",
		Enabled: true, Role: "admin", CurrentPassword: "TestPassword123", Grants: empty})
	if err != nil {
		t.Fatal(err)
	}
	_, secondToken, err := s.auth.Login(ctx, admin.Username, "SecondPassword123", netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	if !automatic {
		secondView, err := s.GetWeeklyWalletRecommendation(ctx, secondToken, member.ID)
		if err != nil || secondView.Proposal == nil || secondView.Proposal.Basis == nil ||
			*secondView.Proposal.Basis == in.Basis || secondView.Proposal.Delta != quote.Proposal.Delta ||
			secondView.GeneratedAt == nil || quote.GeneratedAt == nil || !secondView.GeneratedAt.Equal(*quote.GeneratedAt) {
			t.Fatalf("the saved recommendation was not bound to its reader: %+v %v", secondView, err)
		}
		_, err = s.ApplyWeeklyWallet(ctx, secondToken, in)
		requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
		if _, err = s.QueueWeeklyWalletRecommendation(ctx, secondToken, member.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = s.auth.UpdateUser(ctx, token, auth.UserUpdate{ID: admin.ID, Revision: admin.Revision, Username: admin.Username, Role: "admin",
			CurrentPassword: "TestPassword123", Grants: empty}); err != nil {
			t.Fatal(err)
		}
		var queued bool
		err = db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM weekly_wallet_recommendation_queue WHERE binding_id=$1)`, member.Binding.ID).Scan(&queued)
		if err != nil || queued {
			t.Fatal("disabled administrator still owns queued work", queued, err)
		}
	}
	setTestWriteGrant(t, s, token, writeWallet, false)
	_, err = s.ApplyWeeklyWallet(ctx, token, in)
	requireWeeklyIssuanceBlock(t, err, writeGrantNeeded)
	setTestWriteGrant(t, s, token, writeWallet, true)
	_, err = s.ApplyWeeklyWallet(ctx, token, in)
	requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
	fresh, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
	if err != nil || fresh.Proposal == nil || fresh.Proposal.Basis == nil || fresh.Proposal.Issuance == nil {
		t.Fatalf("fresh proposal for the current grant: %+v %v", fresh, err)
	}
	in.Basis = *fresh.Proposal.Basis
	s.UpstreamWritesDisabled = true
	_, err = s.ApplyWeeklyWallet(ctx, token, in)
	requireWeeklyIssuanceBlock(t, err, writesDisabled)
	s.UpstreamWritesDisabled = false
	c = save(t, s, token, server.URL)
	for _, account := range []ManagedAccount{a, b, accountC} {
		collectObservation(t, s, db, token, c, account)
	}
	_, err = s.ApplyWeeklyWallet(ctx, token, in)
	requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
	sampleWallets()
	mu.Lock()
	if usageReads != readsBeforeProposal {
		t.Error("proposal or stale confirmation queried native usage")
	}
	mu.Unlock()
	collectSettlementForTest(t, s, ctx, token, member.ID)
	mu.Lock()
	readsBeforeProposal = usageReads
	mu.Unlock()
	refreshed, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
	if err != nil || refreshed.Proposal == nil || refreshed.Proposal.Basis == nil || refreshed.Proposal.Issuance == nil ||
		refreshed.Proposal.Delta != quote.Proposal.Delta ||
		!equalStringPtr(refreshed.Proposal.Issuance.Contributions[0].EstimateID, plan.Contributions[0].EstimateID) {
		t.Fatalf("same-source save lost the existing group settlement evidence: %+v %v", refreshed, err)
	}
	in.Basis = *refreshed.Proposal.Basis
	var replacementEstimateID string
	if !automatic {
		if err = db.QueryRow(ctx, `INSERT INTO native_weekly_estimates(account_id,basis_key,retry_at,work,result)
		 SELECT account_id,repeat('e',64),retry_at,
		 jsonb_set(work,'{wallet_capacity}','{"numerator":"999","denominator":"1"}'),result
		 FROM native_weekly_estimates WHERE id=$1 RETURNING id::text`, qualifiedID).Scan(&replacementEstimateID); err != nil {
			t.Fatal(err)
		}
		exec(t, db, `UPDATE native_weekly_estimates SET result=jsonb_set(result,'{id}',to_jsonb(id::text)) WHERE id=$1`, replacementEstimateID)
		_, err = s.ApplyWeeklyWallet(ctx, token, in)
		requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
		var requests int
		if err = db.QueryRow(ctx, `SELECT count(*) FROM wallet_application_requests`).Scan(&requests); err != nil || requests != 0 {
			t.Fatal("a changed amount created a wallet adjustment", requests, err)
		}
		exec(t, db, `UPDATE native_weekly_estimates replacement SET work=original.work
		 FROM native_weekly_estimates original WHERE replacement.id=$1 AND original.id=$2`, replacementEstimateID, qualifiedID)
	}
	mu.Lock()
	balance++
	settingsBeforeDispatch := settingsReads
	hideProof = true
	mu.Unlock()
	var receipt weeklyWalletEntry
	if automatic {
		for _, poolID := range []string{pool.PoolID, second.PoolID} {
			status, err := s.GetWeeklyWallet(ctx, token, poolID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{ID: poolID, PoolRevision: status.PoolRevision, Revision: status.Revision, AutoAllocate: true}); err != nil {
				t.Fatal(err)
			}
		}
		if partial {
			// Require a later cutoff than the one just collected for the preview.
			exec(t, db, `UPDATE usage_day_jobs SET checkpoint=checkpoint-'settlement_cutoff'`)
			waiting, err := s.applyWeeklyIssuance(ctx, pool.PoolID, member.ID, nil)
			if err != nil || waiting.State != "waiting_evidence" || len(waiting.settlementDemands) != 3 {
				t.Fatalf("expected initially incomplete settlement coverage: %+v %v", waiting, err)
			}
			mu.Lock()
			blockB, hideProof = true, false
			mu.Unlock()
			exec(t, db, "UPDATE usage_day_jobs SET retry_at=now()+interval '1 hour',reason='QUEUED' WHERE account_id=$1", b.ID)
			for range 12 {
				collectUsageTestRound(t, s, ctx)
			}
			// Publish the same facts under a new capture so the saved estimate has to be recomputed.
			exec(t, db, `WITH previous AS (
			 SELECT u.* FROM usage_day_jobs j JOIN usage_captures u ON u.id=COALESCE(j.work_capture_id,j.published_capture_id)
			 WHERE j.account_id=$1 AND j.day=$2::text::date
			), replacement AS (
			 INSERT INTO usage_captures(account_id,actor_id,captured_at,snapshot,collection_day,staging)
			 SELECT account_id,actor_id,captured_at,snapshot,collection_day,staging FROM previous RETURNING id
			), facts AS (
			 INSERT INTO usage_capture_facts(capture_id,upstream_id,fact)
			 SELECT replacement.id,f.upstream_id,f.fact FROM previous
			 JOIN usage_capture_facts f ON f.capture_id=previous.id CROSS JOIN replacement
			)
			UPDATE usage_day_jobs j SET work_capture_id=CASE WHEN j.work_capture_id=previous.id THEN replacement.id ELSE j.work_capture_id END,
			 published_capture_id=CASE WHEN j.published_capture_id=previous.id THEN replacement.id ELSE j.published_capture_id END
			FROM previous,replacement WHERE j.account_id=$1 AND j.day=$2::text::date`, a.ID, starts[8].Format(weeklyDate))
			for range 12 {
				estimateCursor = collectWeeklyTestRound(t, s, ctx, estimateCursor)
			}
			got, err := s.applyWeeklyIssuance(ctx, pool.PoolID, member.ID, nil)
			if err != nil || got.State != "applied" || got.Issuance == nil || got.Issuance.Amount != "60.83" || len(got.Issuance.Contributions) != 2 ||
				len(got.settlementDemands) != 1 || got.settlementDemands[0].Account.ID != b.ID {
				t.Fatalf("incomplete usage blocked ready contributions or was overpaid: %+v %v", got, err)
			}
			for _, item := range got.Issuance.Contributions {
				if item.AccountID == a.ID && equalStringPtr(item.EstimateID, &qualifiedID) {
					t.Fatal("settlement reused the estimate from before its usage capture was refreshed")
				}
			}
			var evidence []weeklySettlementUsage
			if err := db.QueryRow(ctx, "SELECT snapshot->'settlement_usage' FROM weekly_wallet_issuances WHERE id=$1", got.ID).Scan(&evidence); err != nil ||
				len(evidence) != 2 || evidence[0].AccountID == b.ID || evidence[1].AccountID == b.ID {
				t.Fatalf("wrong persisted usage evidence: %+v %v", evidence, err)
			}
			return
		}
		concurrent, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || concurrent.Proposal == nil || concurrent.Proposal.Basis == nil {
			t.Fatal("both entry points need the same current entitlement", concurrent, err)
		}
		in.Basis = *concurrent.Proposal.Basis
		otherView, err := s.GetWeeklyWalletRecommendation(ctx, secondToken, member.ID)
		if err != nil || otherView.Proposal == nil || otherView.Proposal.Basis == nil {
			t.Fatal("missing second administrator's preview", otherView, err)
		}
		otherInput := in
		otherInput.Basis = *otherView.Proposal.Basis
		type outcome struct {
			entry weeklyWalletEntry
			err   error
		}
		results := make(chan outcome, 3)
		go func() {
			entry, err := s.ApplyWeeklyWallet(ctx, secondToken, otherInput)
			results <- outcome{entry, err}
		}()
		go func() {
			entry, err := s.applyWeeklyIssuance(ctx, pool.PoolID, member.ID, nil)
			results <- outcome{entry, err}
		}()
		go func() {
			entry, err := s.ApplyWeeklyWallet(ctx, token, in)
			results <- outcome{entry, err}
		}()
		for range 3 {
			result := <-results
			if result.err != nil {
				var failure *auth.Failure
				if !errors.As(result.err, &failure) || failure.Status != http.StatusConflict || failure.Code != "WEEKLY_ISSUANCE_BLOCKED" {
					t.Fatal(result.err)
				}
			}
			if result.entry.ApplicationID != nil {
				if receipt.ApplicationID != nil {
					t.Fatal("manual and automatic calls created separate dispatches")
				}
				receipt = result.entry
			}
		}
	} else {
		response := weeklyWalletPost(t, s, token, "apply", in)
		if err = json.Unmarshal(response.Body.Bytes(), &receipt); response.Code != http.StatusOK || err != nil {
			t.Fatalf("dispatch did not return its receipt: status=%d body=%s err=%v", response.Code, response.Body, err)
		}
	}
	if receipt.State != "unknown" || receipt.ApplicationID == nil || receipt.Issuance == nil || receipt.Issuance.Amount != "68.33" {
		t.Fatalf("missing original intent: %+v", receipt)
	}
	mu.Lock()
	settingsAfterDispatch := settingsReads
	mu.Unlock()
	// Both administrators and the worker may preflight before any wins the wallet lock.
	contenders := 1
	if automatic {
		contenders = 3
	}
	if n := settingsAfterDispatch - settingsBeforeDispatch; n < 1 || n > contenders {
		t.Fatalf("%d settings checks for %d concurrent submissions", n, contenders)
	}
	if !automatic {
		var appliedEstimate *string
		for _, contribution := range receipt.Issuance.Contributions {
			if contribution.AccountID == a.ID {
				appliedEstimate = contribution.EstimateID
				break
			}
		}
		if !equalStringPtr(appliedEstimate, &replacementEstimateID) {
			t.Fatalf("manual receipt did not retain the applied estimate %s", replacementEstimateID)
		}
	}
	s, err = New(db, s.auth, bytes.Repeat([]byte{7}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	across := in
	across.PoolID = second.PoolID
	if across.PoolID == in.PoolID {
		across.PoolID = pool.PoolID
	}
	_, err = s.ApplyWeeklyWallet(ctx, token, across)
	requireWeeklyIssuanceBlock(t, err, "PENDING_ADJUSTMENT")
	_, err = s.ApplyWeeklyWallet(ctx, token, in)
	requireWeeklyIssuanceBlock(t, err, "PENDING_ADJUSTMENT")
	mu.Lock()
	hideProof = false
	mu.Unlock()
	closed, err := s.ReconcileWalletApplication(ctx, token, *receipt.ApplicationID)
	if err != nil || closed.State != "applied" {
		t.Fatalf("original request could not be reconciled: %+v %v", closed, err)
	}
	for _, poolID := range []string{pool.PoolID, second.PoolID} {
		history, err := s.GetWeeklyWallet(ctx, token, poolID)
		if err != nil || len(history.Groups) != 1 || len(history.Issuances) != 1 || history.Issuances[0].State != "applied" || history.Issuances[0].Issuance.Amount != "68.33" {
			t.Fatalf("wrong pool history: %+v %v", history, err)
		}
		status, err := s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{ID: poolID, PoolRevision: history.PoolRevision, Revision: history.Revision, AutoAllocate: true})
		if err != nil || status.State != "enabled" {
			t.Fatalf("automatic control: %+v %v", status, err)
		}
	}
	mu.Lock()
	if usageReads != readsBeforeProposal {
		t.Error("wallet proposal, dispatch or reconciliation queried native usage")
	}
	mu.Unlock()
	zeroA, zeroB := aCycle, bCycle
	exec(t, db, `UPDATE monitoring_config SET stale_after_seconds=$1 WHERE singleton`, policy.StaleAfterSeconds)
	exec(t, db, `UPDATE monitoring_worker SET background_results=background_results-'weekly_wallet_preflight'`)
	zeroA.Gross, zeroB.Gross = "0", "0"
	zeroCutoff := time.Now().UTC().Truncate(time.Microsecond)
	exec(t, db, `INSERT INTO weekly_wallet_groups(participant_id,binding_id,pool_ids,phase,period_end,recorded_at,basis,snapshot)
	 VALUES($1,$2,$3,'advance',$4,$5,$6,$7)`, other.ID, other.Binding.ID, []string{pool.PoolID}, bCycle.End,
		zeroCutoff, strings.Repeat("0", 64), weeklyWalletGroupPlan{
			Cutoff: zeroCutoff, Target: "0", Contributions: []weeklyWalletContribution{zeroA, zeroB},
		})
	exec(t, db, `UPDATE usage_day_jobs SET retry_at=now() WHERE reason='DAY_OPEN'`)
	fillUsage()
	zero, err := recomputeWeeklyWalletForTest(t, s, ctx, token, other.ID)
	if err != nil || zero.Proposal == nil || zero.Proposal.Basis == nil || zero.Proposal.Issuance == nil || zero.Proposal.Delta != "0" {
		t.Fatalf("sub-cent proposal: %+v %v", zero, err)
	}
	zeroInput := WeeklyWalletApplyInput{PoolID: zero.Pool.ID, ParticipantID: other.ID, Basis: *zero.Proposal.Basis}
	noWrite, err := s.ApplyWeeklyWallet(ctx, token, zeroInput)
	if err != nil || noWrite.State != "applied" || noWrite.ApplicationID != nil || noWrite.Issuance == nil || noWrite.Issuance.Amount != "0" {
		t.Fatalf("zero-delta confirmation: %+v %v", noWrite, err)
	}
	if len(noWrite.Issuance.Contributions) == 0 || noWrite.Issuance.Contributions[0].Tail == "0" {
		t.Fatalf("sub-cent entitlement lost its rounding tail: %+v", noWrite.Issuance)
	}
	_, err = s.ApplyWeeklyWallet(ctx, token, zeroInput)
	requireWeeklyIssuanceBlock(t, err, "ISSUANCE_PLAN_UNAVAILABLE")
	// Both pools are covered by the same wallet pass, even when already settled.
	mu.Lock()
	if settingsReads > settingsAfterDispatch+1 {
		mu.Unlock()
		t.Fatal("the second member's preview repeated the settings check")
	}
	mu.Unlock()
	visits := 0
	for cursor := ""; ; {
		mu.Lock()
		before := settingsReads
		mu.Unlock()
		next, err := s.processWeeklyWallet(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		if next == "" {
			break
		}
		if next == member.ID {
			visits++
			mu.Lock()
			extra := settingsReads - before
			mu.Unlock()
			if extra != 0 {
				t.Fatal("settled member repeated a preflight")
			}
		}
		if next == cursor || visits > 1 {
			t.Fatalf("duplicate wallet candidate %q", next)
		}
		cursor = next
	}
	if visits != 1 {
		t.Fatal("worker skipped the shared wallet")
	}
	mu.Lock()
	defer mu.Unlock()
	if writes != 1 || math.Abs(balance-114.33) > 1e-10 {
		t.Fatalf("native adjustments=%d balance=%v dispatch settings checks=%d", writes, balance, settingsReads-settingsBeforeDispatch)
	}
}

func queueWalletUsageTestRound(t *testing.T, s *Service, ctx context.Context, after string) string {
	t.Helper()
	cursor, err := s.processWeeklyWalletUsage(ctx, after)
	if err != nil {
		t.Fatal(err)
	}
	return cursor
}
