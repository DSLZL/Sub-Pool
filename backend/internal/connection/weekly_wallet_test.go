package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
)

func recomputeWeeklyWalletForTest(t *testing.T, s *Service, ctx context.Context, token, participant string) (WeeklyWalletRecommendation, error) {
	t.Helper()
	if _, err := s.QueueWeeklyWalletRecommendation(ctx, token, participant); err != nil {
		t.Fatal(err)
	}
	if worked, err := s.processWeeklyWalletRecommendation(ctx); err != nil || !worked {
		t.Fatalf("queued recommendation did not run: %t %v", worked, err)
	}
	return s.GetWeeklyWalletRecommendation(ctx, token, participant)
}

func equalStringPtr(left, right *string) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

func TestWeeklyWalletWorkerNativeAdvanceSettlementAndNoReplay(t *testing.T) {
	t.Run("automatic without prepay enabled", func(t *testing.T) { testWeeklyWalletSettlement(t, false, "", "") })
	t.Run("manual recommendation without automation", func(t *testing.T) { testWeeklyWalletSettlement(t, true, "", "") })
}

func TestWeeklyWalletAutoSettlementRechecksUsageAndRecordsZeroOnce(t *testing.T) {
	testWeeklyWalletSettlement(t, false, "0.2.24", "usage-changed")
}

func requireWeeklyIssuanceBlock(t *testing.T, err error, reason string) {
	t.Helper()
	var failure *auth.Failure
	if !errors.As(err, &failure) || failure.Code != "WEEKLY_ISSUANCE_BLOCKED" || failure.Status != http.StatusConflict || failure.Reason != reason {
		t.Fatalf("expected conflict for %s, got %#v", reason, err)
	}
}

func weeklyWalletPost(t *testing.T, s *Service, token, action string, input any) *httptest.ResponseRecorder {
	t.Helper()
	const origin = "http://127.0.0.1:3000"
	boundary, err := auth.NewHandler(s.auth, origin, true)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, origin+"/api/v1/pools/weekly-wallet/"+action, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", origin)
	request.AddCookie(&http.Cookie{Name: "sub_pool_dev_session", Value: token})
	response := httptest.NewRecorder()
	(&PoolsHandler{Service: s, Boundary: boundary}).ServeHTTP(response, request)
	return response
}

func TestWeeklyWalletRecommendationConnectionRevision(t *testing.T) {
	testWeeklyWalletSettlement(t, true, "0.2.24", "connection")
}

func TestWeeklyWalletCalibrationPreservesBalanceWithoutIssuance(t *testing.T) {
	testWeeklyWalletSettlement(t, true, "0.2.23", "external")
}

func TestWeeklyWalletCalibrationPreviewPage(t *testing.T) {
	f := newWalletFixture(t, false)
	ctx := context.Background()
	policy, err := f.s.GetMonitoringConfig(ctx, f.token)
	if err != nil {
		t.Fatal(err)
	}
	policy.Enabled = true
	if _, err := f.s.UpdateMonitoringConfig(ctx, f.token, policy); err != nil {
		t.Fatal(err)
	}
	a, b := passiveManaged(t, f.s, f.token, f.c, 8), passiveManaged(t, f.s, f.token, f.c, 9)
	other := createParticipant(t, f.s, f.token, f.c, 22, "Other member")
	old := createParticipant(t, f.s, f.token, f.c, 23, "Old binding")
	pool := savePool(t, f.s, f.token, PoolUpdate{PoolInput: poolInput(f.c, []ManagedAccount{a}, []Participant{f.p, other, old}, []string{"40", "20", "30"})})
	second := savePool(t, f.s, f.token, PoolUpdate{PoolInput: poolInput(f.c, []ManagedAccount{b}, []Participant{f.p}, []string{"50"})})
	if _, err := f.db.Exec(ctx, `WITH ended AS (
	 UPDATE participant_bindings SET ended_at=clock_timestamp() WHERE id=$1 RETURNING *
	) INSERT INTO participant_bindings(participant_id,source_id,upstream_user_id,snapshot,started_at)
	 SELECT participant_id,source_id,upstream_user_id,snapshot,ended_at FROM ended`, old.Binding.ID); err != nil {
		t.Fatal(err)
	}

	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	shares, err := readWeeklyWalletPreviewShares(ctx, tx, []string{f.p.ID, old.ID})
	want := map[weeklyWalletShareKey]weeklyWalletShare{
		{pool.ID, f.p.ID, f.p.Binding.ID}:   {40000000, 90000000},
		{second.ID, f.p.ID, f.p.Binding.ID}: {50000000, 50000000},
	}
	if err != nil || !reflect.DeepEqual(shares, want) {
		t.Fatalf("wrong shares for page members: %v, %v", shares, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	calls := f.calls.Load()
	page, err := f.s.PreviewWeeklyWalletCalibration(ctx, f.token, pool.PoolID, "", 2)
	if err != nil || len(page.Rows) != 2 || page.PoolRevision != pool.Revision ||
		page.NextAfter == nil || *page.NextAfter != page.Rows[1].ParticipantID {
		t.Fatalf("wrong preview page: %+v, %v", page, err)
	}
	tail, err := f.s.PreviewWeeklyWalletCalibration(ctx, f.token, pool.PoolID, *page.NextAfter, 2)
	if err != nil || len(tail.Rows) != 1 || tail.NextAfter != nil {
		t.Fatalf("wrong preview tail: %+v, %v", tail, err)
	}
	after := ""
	for _, row := range append(page.Rows, tail.Rows...) {
		single, err := f.s.PreviewWeeklyWalletCalibration(ctx, f.token, pool.PoolID, after, 1)
		if err != nil || len(single.Rows) != 1 || !reflect.DeepEqual(single.Rows[0], row) {
			t.Fatalf("page changed the preview row: %+v, %+v, %v", row, single, err)
		}
		after = row.ParticipantID
	}
	if f.calls.Load() != calls {
		t.Fatal("preview made an upstream request")
	}
}

func TestWeeklyWalletReviewedReset(t *testing.T) {
	testWeeklyWalletSettlement(t, true, "0.2.23", "review")
}

func TestWeeklyWalletCalibrationVerifiableExpiry(t *testing.T) {
	testWeeklyWalletSettlement(t, true, "0.2.23", "expiry")
}

func TestWeeklyWalletFormalSurplusRecoveryReconcilesWithoutReplay(t *testing.T) {
	t.Run("with calibration", func(t *testing.T) { testWeeklyWalletSettlement(t, true, "0.2.23", "surplus") })
	t.Run("without calibration", func(t *testing.T) { testWeeklyWalletSettlement(t, true, "0.2.23", "surplus-off") })
}

func TestWeeklyWalletLeavesFrozenSurplusForExpiry(t *testing.T) {
	testWeeklyWalletSettlement(t, true, "0.2.23", "surplus-frozen")
}

func testWeeklyWalletSettlement(t *testing.T, manual bool, version, scenario string) {
	s, db, token := setup(t)
	ctx := context.Background()
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(-12 * time.Hour)
	if scenario == "review" {
		start = start.Truncate(24 * time.Hour).Add(-48*time.Hour + 10*time.Hour + 18*time.Minute)
	}
	if scenario == "expiry" {
		start = time.Now().UTC().Truncate(time.Second).Add(-nativeWeek + 15*time.Minute)
	}
	reset := start.Add(nativeWeek)
	var mu sync.Mutex
	point, percent := start.Add(time.Hour), 8
	balance, writes := 0, 0
	hideProof, blockAccount, hideBalance := false, false, false
	hideAfterWrite := false
	var preflightBlocker string
	frozen, concurrentDebit := 0, 0
	var ledger []map[string]any
	var walletReads, versionReads, upstreamCalls int
	var walletReadStarted, allowWalletRead chan struct{}
	var writeStarted, allowWrite, ledgerStarted, allowLedger chan struct{}
	var interruptDispatch context.CancelFunc
	var lateWalletUse time.Time
	waitRead := func(r *http.Request, started *chan struct{}, release chan struct{}) bool {
		if *started == nil {
			return true
		}
		close(*started)
		*started = nil
		select {
		case <-release:
			return true
		case <-r.Context().Done():
			return false
		}
	}
	var firstWriteOwnerRevision string
	share, cost := "100", json.Number("2.4")
	if manual {
		share, cost = "40", json.Number("6")
	}
	walletScale := 1
	if scenario == "review" || scenario == "expiry" {
		walletScale = 100
	}
	if scenario == "review" {
		share, cost = "50", json.Number("109.0192")
	}
	surplus := strings.HasPrefix(scenario, "surplus")
	if surplus {
		share, cost = "100", json.Number("8")
	}
	nativeAmount := func(value int) json.Number {
		return json.Number(usageDecimal(big.NewRat(int64(value), int64(walletScale))))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		upstreamCalls++
		if r.Header.Get("x-api-key") == "fixture-rejected" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("x-api-key") != "adm_sc_test_only_secret" {
			t.Error("unexpected source authentication")
		}
		switch r.URL.Path {
		case "/api/v1/admin/system/version":
			versionReads++
			if version == "" {
				http.NotFound(w, r)
				return
			}
			respond(w, map[string]string{"version": version})
		case "/api/v1/admin/groups/0/model-allowlist-candidates":
			switch preflightBlocker {
			case "WRITE_MODE_UNVERIFIED":
				http.NotFound(w, r)
				return
			case "WRITE_MODE_SIMPLE":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 403, "reason": "SIMPLE_MODE_OPERATION_UNSUPPORTED"})
				return
			case "MODE_PROBE_EMPTY":
				respond(w, map[string][]string{"models": {}})
				return
			case "mode forbidden":
				w.WriteHeader(http.StatusForbidden)
				return
			case "mode upstream failure":
				w.WriteHeader(http.StatusBadGateway)
				return
			case "mode compliance required":
				w.WriteHeader(http.StatusLocked)
				return
			case "mode malformed":
				respond(w, map[string]bool{"models": true})
				return
			}
			respond(w, map[string][]string{"models": {"gpt-5"}})
		case "/api/v1/admin/settings":
			switch preflightBlocker {
			case "SETTINGS_UNREADABLE":
				http.Error(w, "private upstream settings failure", http.StatusForbidden)
				return
			case "AFFILIATE_SETTINGS_UNVERIFIED":
				respond(w, map[string]bool{})
				return
			case "UPSTREAM_BUSY":
				if _, err := db.Exec(r.Context(), "UPDATE upstream_request_budgets SET retry_at=clock_timestamp()+interval '1 minute' WHERE origin=$1", "http://"+r.Host); err != nil {
					t.Error("set the fixture retry window", err)
					http.Error(w, "fixture admission", http.StatusInternalServerError)
					return
				}
			}
			respond(w, map[string]bool{"affiliate_enabled": true, "affiliate_admin_recharge_enabled": preflightBlocker == "AFFILIATE_REBATE_ACTIVE"})
		case "/api/v1/admin/accounts/8", "/api/v1/admin/accounts/9":
			if blockAccount {
				http.Error(w, "account read failed", http.StatusForbidden)
				return
			}
			accountID := 8
			if r.URL.Path == "/api/v1/admin/accounts/9" {
				accountID = 9
			}
			a := fullManagedAccount(accountID, "weekly-allocation-test-"+strconv.Itoa(accountID))
			a["extra"] = map[string]any{"codex_usage_updated_at": point, "codex_5h_window_minutes": 0,
				"codex_7d_window_minutes": 10080, "codex_7d_used_percent": percent, "codex_7d_reset_at": reset}
			respond(w, a)
		case "/api/v1/admin/usage":
			items := []map[string]any{
				{"id": 1, "account_id": 8, "user_id": 21, "model": "gpt-5", "created_at": start, "total_cost": 4, "actual_cost": cost, "billing_type": 0},
				{"id": 2, "account_id": 8, "user_id": 21, "model": "gpt-5", "created_at": start.Add(time.Hour), "total_cost": 4, "actual_cost": cost, "billing_type": 1},
				{"id": 3, "account_id": 8, "user_id": 21, "model": "gpt-5", "created_at": start.Add(2 * time.Hour), "total_cost": 4, "actual_cost": cost, "billing_type": 0},
			}
			date := r.URL.Query().Get("start_date")
			if date != start.Format(weeklyDate) {
				items = items[:0]
			}
			if !lateWalletUse.IsZero() && date == lateWalletUse.Format(weeklyDate) {
				lateCost := 13
				if surplus {
					lateCost = 80
				}
				items = append(items, map[string]any{"id": 4, "account_id": 8, "user_id": 21, "model": "gpt-5",
					"created_at": lateWalletUse, "total_cost": lateCost, "actual_cost": lateCost, "billing_type": 0})
			}
			size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
			total := len(items)
			if total != 0 && r.URL.Query().Get("sort_order") == "desc" {
				items = items[total-1:]
			}
			respond(w, map[string]any{"items": items, "total": total, "page": 1, "page_size": size})
		case "/api/v1/admin/users/21":
			walletReads++
			if preflightBlocker == "WALLET_FIELDS_UNVERIFIED" {
				http.NotFound(w, r)
				return
			}
			if !waitRead(r, &walletReadStarted, allowWalletRead) {
				return
			}
			row := nativeUserRow(21)
			row["frozen_balance"] = nativeAmount(frozen)
			if hideBalance {
				delete(row, "balance")
			} else {
				row["balance"] = nativeAmount(balance)
			}
			respond(w, row)
		case "/api/v1/admin/users/21/balance":
			var in struct {
				Balance   json.Number `json:"balance"`
				Operation string      `json:"operation"`
				Notes     string      `json:"notes"`
			}
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&in) != nil || in.Notes == "" ||
				in.Notes != r.Header.Get("Idempotency-Key") {
				t.Error("missing atomic adjustment identity")
				http.Error(w, "bad", 400)
				return
			}
			amount := weeklyWalletAmount(string(in.Balance))
			if amount == nil || amount.Sign() <= 0 || !amount.Mul(amount, big.NewRat(int64(walletScale), 1)).IsInt() {
				t.Error("wallet sent an invalid fixture amount", in.Balance)
				http.Error(w, "bad amount", 400)
				return
			}
			delta := int(amount.Num().Int64())
			if in.Operation == "subtract" {
				delta = -delta
			} else if in.Operation != "add" {
				t.Error("absolute balance replacement attempted")
			}
			if !manual && writes == 0 {
				if err := db.QueryRow(r.Context(), `SELECT revision::text FROM auth_users WHERE username='weekly-owner'`).Scan(&firstWriteOwnerRevision); err != nil {
					t.Error("cannot identify the owner at dispatch", err)
				}
			}
			if !waitRead(r, &writeStarted, allowWrite) {
				return
			}
			balance += delta - concurrentDebit
			concurrentDebit = 0
			writes++
			ledger = append([]map[string]any{{"id": writes, "notes": in.Notes, "type": "admin_balance", "status": "used", "used_by": 21, "value": nativeAmount(delta)}}, ledger...)
			if hideAfterWrite {
				hideProof, hideAfterWrite = true, false
			}
			if interruptDispatch != nil {
				interruptDispatch()
				interruptDispatch = nil
				<-r.Context().Done()
				return
			}
			// The operation succeeds even though its transport acknowledgement is lost.
			if hideProof {
				http.Error(w, "ack lost", http.StatusBadGateway)
				return
			}
			respond(w, map[string]int{"id": 21})
		case "/api/v1/admin/users/21/balance-history":
			if r.URL.Query().Get("page_size") == "1" {
				respond(w, map[string]any{"items": []any{}, "total": 0, "page": 1, "page_size": 1, "pages": 1, "total_recharged": 0})
				return
			}
			if !waitRead(r, &ledgerStarted, allowLedger) {
				return
			}
			items := ledger
			if items == nil || hideProof {
				items = []map[string]any{}
			}
			respond(w, map[string]any{"items": items, "total": len(items), "page": 1, "page_size": 100})
		default:
			t.Errorf("unexpected native call: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := save(t, s, token, server.URL)
	a := passiveManaged(t, s, token, c, 8)
	member := createParticipant(t, s, token, c, 21, "Owned weekly member")
	pool := savePool(t, s, token, PoolUpdate{PoolInput: poolInput(c, []ManagedAccount{a}, []Participant{member}, []string{share})})
	historical, advanceAmount, settlementAmount := 1, "10", "20"
	var firstCapacity *map[string]string
	if manual {
		historical, advanceAmount, settlementAmount = 0, "20", "10"
	}
	policy, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	policy.Enabled, policy.StaleAfterSeconds = true, 3*24*60*60
	if scenario == "review" {
		policy.StaleAfterSeconds = 4 * 24 * 60 * 60
	}
	if _, err = s.UpdateMonitoringConfig(ctx, token, policy); err != nil {
		t.Fatal(err)
	}
	status := func() WeeklyWalletStatus {
		t.Helper()
		got, err := s.GetWeeklyWallet(ctx, token, pool.PoolID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	configure := func(enabled, settle bool) WeeklyWalletStatus {
		t.Helper()
		current := status()
		got, err := s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{ID: pool.PoolID, Revision: current.Revision,
			PoolRevision: pool.Revision, Enabled: enabled, AutoAllocate: settle, FirstWeekCapacity: firstCapacity})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if out := status(); !out.CalibrateBalance || out.Enabled || out.AutoAllocate {
		t.Fatal("unexpected initial control", out)
	}
	if surplus {
		point, percent = start.Add(time.Minute), 0
		collectObservation(t, s, db, token, c, a)
		setTestWriteGrant(t, s, token, writeWallet, true)
		firstCapacity = &map[string]string{a.ID: "240"}
		setCalibration := func(enabled, calibrate bool) {
			t.Helper()
			control := status()
			_, err := s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{ID: pool.PoolID, PoolRevision: control.PoolRevision,
				Revision: control.Revision, Enabled: enabled, FirstWeekCapacity: firstCapacity, CalibrateBalance: &calibrate})
			if err != nil {
				t.Fatal(err)
			}
		}
		setCalibration(true, false)
		if _, err := s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		before := status().Issuances
		if len(before) != 1 || before[0].Issuance.Amount != "120" || before[0].State != "applied" {
			t.Fatalf("prepaid credit not confirmed: %+v", before)
		}
		var confirmed time.Time
		if err := db.QueryRow(ctx, "SELECT recorded_at FROM wallet_application_results WHERE application_id=$1 ORDER BY id DESC LIMIT 1", before[0].ApplicationID).Scan(&confirmed); err != nil {
			t.Fatal(err)
		}
		for i, used := range []int{8, 16, 24} {
			point, percent = start.Add(time.Duration(i+1)*time.Hour), used
			collectObservation(t, s, db, token, c, a)
			for range 4 {
				collectWeeklyTestRound(t, s, ctx, "")
			}
		}
		lateWalletUse, balance = confirmed.Add(time.Microsecond), 40
		now := s.monitoringNow().Truncate(time.Microsecond).Add(time.Minute)
		s.clock = func() time.Time { return now }
		settlementDay := now.UTC().Truncate(24 * time.Hour)
		var capture string
		snapshot := UsageCapture{AccountID: a.ID, SourceID: a.SourceID, ConnectionRevision: c.Revision, UpstreamAccountID: a.UpstreamID, State: "exhausted"}
		if err := db.QueryRow(ctx, `INSERT INTO usage_captures(account_id,captured_at,snapshot,collection_day)
			VALUES($1,$2,$3,$4) RETURNING id::text`, a.ID, now, snapshot, settlementDay).Scan(&capture); err != nil {
			t.Fatal(err)
		}
		exec(t, db, `INSERT INTO usage_day_jobs(source_id,account_id,connection_revision,fingerprint,day,scheduled,state,published_capture_id)
			SELECT source_id,id,$2,resource_fingerprint,$3,true,'complete',$4 FROM managed_accounts WHERE id=$1
			ON CONFLICT(source_id,account_id,day) DO UPDATE SET state='complete',published_capture_id=excluded.published_capture_id,checkpoint='{}'`,
			a.ID, c.Revision, settlementDay, capture)
		cost, billing := "80", int8(0)
		fact := UsageFact{ID: "4", UserID: &member.Binding.UpstreamUserID, BillingType: &billing, BillingCandidate: "wallet",
			CreatedAt: lateWalletUse, Metrics: map[string]*string{"actual_cost": &cost}}
		exec(t, db, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact) VALUES($1,4,$2)`, capture, fact)
		if ok, err := s.processScheduledWallet(ctx); err != nil || !ok {
			t.Fatal("the wallet balance was not sampled", err)
		}
		collectSettlementForTest(t, s, ctx, token, member.ID)
		now = now.Add(time.Millisecond)
		quote, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || quote.Proposal == nil || quote.Proposal.Basis == nil || quote.Proposal.Delta != "0" ||
			quote.Proposal.Issuance.Amount != "0" || quote.Proposal.Issuance.Contributions[0].AdvanceSurplus != "20" || quote.Proposal.Issuance.Reclaim != nil {
			t.Fatalf("calibration off changed the formal surplus: %+v, %v", quote, err)
		}
		input := WeeklyWalletApplyInput{PoolID: pool.PoolID, ParticipantID: member.ID, Basis: *quote.Proposal.Basis}
		if scenario == "surplus-off" {
			settled, err := s.ApplyWeeklyWallet(ctx, token, input)
			if err != nil || settled.ID == "" || settled.State != "applied" || settled.ApplicationID != nil ||
				settled.Issuance.nativeDelta() != "0" || writes != 1 || balance != 40 || len(status().Issuances) != 2 {
				t.Fatalf("zero settlement did not keep its receipt: %+v, writes=%d balance=%d, %v", settled, writes, balance, err)
			}
			return
		}
		setCalibration(false, true)
		_, err = s.ApplyWeeklyWallet(ctx, token, input)
		requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
		quote, err = recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || quote.Proposal == nil || quote.Proposal.Basis == nil || quote.Proposal.Delta != "-20" || quote.Proposal.ReclaimConfirmation == "" {
			got, _ := json.Marshal(quote)
			t.Fatalf("formal preview omitted the current reclaim: %s, %v", got, err)
		}
		input.Basis, input.ReclaimConfirmation = *quote.Proposal.Basis, quote.Proposal.ReclaimConfirmation
		releaseBudget, err := s.EnableUpstreamLimits(ctx, db, "weekly-surplus-reclaim", 4, 15)
		if err != nil {
			t.Fatal(err)
		}
		defer releaseBudget()
		wantRecovery := 20
		if scenario == "surplus-frozen" {
			frozen, wantRecovery = 15, 5
			_, err = s.ApplyWeeklyWallet(ctx, token, input)
			requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
			if writes != 1 {
				t.Fatal("a stale debit confirmation changed the wallet")
			}
			now = now.Add(time.Duration(policy.IntervalSeconds+1) * time.Second)
			if ran, err := s.processScheduledWallet(ctx); err != nil || !ran {
				t.Fatal("failed to refresh frozen balance", err)
			}
			quote, err = recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
			if err != nil || quote.Proposal == nil || quote.Proposal.Basis == nil || quote.Proposal.Delta != "-5" {
				t.Fatalf("updated freeze did not cap recovery: %+v %v", quote.Proposal, err)
			}
			input.Basis, input.ReclaimConfirmation = *quote.Proposal.Basis, quote.Proposal.ReclaimConfirmation
		}
		hideAfterWrite = true
		settled, err := s.ApplyWeeklyWallet(ctx, token, input)
		if err != nil || settled.State != "unknown" || settled.ApplicationID == nil || settled.Issuance.Reclaim == nil ||
			settled.Issuance.Reclaim.Amount != strconv.Itoa(wantRecovery) ||
			len(settled.Issuance.Reclaim.Recoveries) != 1 || settled.Issuance.Reclaim.Recoveries[0].Origin != "issuance:"+before[0].ID+":0" {
			t.Fatalf("formal debit lost the pending receipt or its prepayment: %+v, %v", settled, err)
		}
		_, err = s.ApplyWeeklyWallet(ctx, token, input)
		requireWeeklyIssuanceBlock(t, err, "PENDING_ADJUSTMENT")
		if scenario == "surplus-frozen" {
			// A second check records another unknown while the first is still looking for proof.
			earlier, err := s.GetWalletApplication(ctx, token, *settled.ApplicationID)
			if err != nil || earlier.State != "unknown" {
				t.Fatal("missing unresolved recovery", err)
			}
			tx, err := db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := s.config(ctx, tx, false)
			_ = tx.Rollback(ctx)
			if err != nil {
				t.Fatal(err)
			}
			later, err := s.ReconcileWalletApplication(ctx, token, earlier.ID)
			if err != nil || later.State != "unknown" || later.UpdatedAt == nil || earlier.UpdatedAt == nil || !later.UpdatedAt.After(*earlier.UpdatedAt) {
				t.Fatal("second lookup did not record missing proof", err)
			}
			hideProof = false
			verified, err := s.observeWeeklyIssuance(ctx, cfg, earlier, "", "weekly_wallet", "")
			if err != nil || verified.State != "applied" || verified.Details.NativeAdjustment.LedgerID != "2" {
				t.Fatalf("lost verified recovery after another unknown: %s %v", verified.State, err)
			}
			hideProof = true
			retained, err := s.observeWeeklyIssuance(ctx, cfg, later, "", "weekly_wallet", "")
			if err != nil || retained.State != "applied" || !retained.UpdatedAt.Equal(*verified.UpdatedAt) {
				t.Fatal("a stale lookup changed a confirmed receipt", err)
			}
		}
		hideProof = false
		resolved, err := s.ReconcileWalletApplication(ctx, token, *settled.ApplicationID)
		if err != nil || resolved.State != "applied" || resolved.ID != *settled.ApplicationID || writes != 2 || balance != 40-wantRecovery {
			t.Fatalf("recovery was not reconciled once: %+v writes=%d balance=%d, %v", resolved, writes, balance, err)
		}
		if scenario == "surplus-frozen" {
			frozen = 0
			if _, err := s.processWeeklyWallet(ctx, ""); err != nil || writes != 2 || len(status().Issuances) != 2 {
				t.Fatalf("unfreezing within the cycle caused another adjustment: writes=%d %v", writes, err)
			}
			extraUsageAt := now.Add(time.Minute)
			for day := settlementDay; day.Before(reset); day = day.AddDate(0, 0, 1) {
				dayCapture := capture
				if !day.Equal(settlementDay) {
					if err := db.QueryRow(ctx, `INSERT INTO usage_captures(account_id,captured_at,snapshot,collection_day)
						VALUES($1,$2,$3,$4) RETURNING id::text`, a.ID, reset, snapshot, day).Scan(&dayCapture); err != nil {
						t.Fatal(err)
					}
					exec(t, db, `INSERT INTO usage_day_jobs(source_id,account_id,connection_revision,fingerprint,day,scheduled,state,published_capture_id)
						SELECT source_id,id,$2,resource_fingerprint,$3,true,'complete',$4 FROM managed_accounts WHERE id=$1`,
						a.ID, c.Revision, day, dayCapture)
				}
				if usageCalendarDay(day).contains(extraUsageAt) {
					extra := "20"
					fact.ID, fact.CreatedAt, fact.Metrics = "5", extraUsageAt, map[string]*string{"actual_cost": &extra}
					exec(t, db, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact) VALUES($1,5,$2)`, dayCapture, fact)
				}
			}
			tx, err := db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			config, err := s.config(ctx, tx, false)
			if err != nil {
				t.Fatal(err)
			}
			account, err := readManaged(ctx, tx, a.ID, config, false)
			if err != nil {
				t.Fatal(err)
			}
			book, err := readWeeklyIssuanceBook(ctx, tx, member)
			if err != nil {
				t.Fatal(err)
			}
			cycle := before[0].Issuance.Contributions[0].weeklyWalletCycle
			cal := weeklyCalibration{book: book, pools: []string{pool.PoolID}, scope: weeklyCalibrationScope{Expired: []weeklyWalletCycle{cycle}},
				accounts: map[weeklyWalletAccountKey]storedAccount{cycle.weeklyWalletAccountKey: account}}
			proof, err := cal.readProtection(ctx, tx, weeklyWalletGroupEnvironment{config: config, member: member}, reset)
			if err != nil || len(proof.Credits) != 1 || proof.Credits[0].Origin != settled.Issuance.Reclaim.Recoveries[0].Origin ||
				proof.Credits[0].Spent != "100" || proof.Credits[0].Recovered != "5" || proof.Credits[0].Limit != "15" {
				t.Fatalf("expiry lost the balance or original receipt: %+v, %v", proof, err)
			}
		}
		return
	}
	if scenario == "external" {
		balance, point, percent = 50, start.Add(time.Minute), 0
		collectObservation(t, s, db, token, c, a)
		setTestWriteGrant(t, s, token, writeWallet, true)
		if ok, err := s.processScheduledWallet(ctx); err != nil || !ok {
			t.Fatal("failed to sample the wallet", err)
		}
		other := passiveManaged(t, s, token, c, 9)
		off := savePool(t, s, token, PoolUpdate{PoolInput: poolInput(c, []ManagedAccount{other}, []Participant{member}, []string{"100"})})
		no := false
		if _, err := s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{ID: off.PoolID,
			PoolRevision: off.Revision, Revision: "1", CalibrateBalance: &no}); err != nil {
			t.Fatal(err)
		}
		preview, err := s.PreviewWeeklyWalletCalibration(ctx, token, pool.PoolID, "", 25)
		if err != nil || len(preview.Rows) != 1 || preview.Rows[0].Reclaim == nil || *preview.Rows[0].Reclaim != "0" {
			t.Fatalf("unattributed balance should have no reclaim: %+v %v", preview, err)
		}
		quote, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || quote.Proposal != nil {
			t.Fatalf("unattributed balance became actionable: %+v %v", quote, err)
		}
		firstCapacity = &map[string]string{a.ID: "100"}
		configure(true, false)
		if _, err = s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := status(); len(got.Issuances) != 1 || got.Issuances[0].Phase != "advance" ||
			got.Issuances[0].State != "applied" || got.Issuances[0].Issuance.Delta != "20" {
			t.Fatalf("prepayment should preserve the external balance: %+v", got.Issuances)
		}
		s.clock = func() time.Time { return reset.Add(time.Minute) }
		if _, err = s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := status(); len(got.Issuances) != 1 || writes != 1 || balance != 70 {
			t.Fatalf("missing coverage authorized a recovery: %+v, balance=%d writes=%d", got.Issuances, balance, writes)
		}
		return
	}
	if scenario == "review" {
		oldReset := reset
		point, percent = start.Add(time.Minute), 0
		collectObservation(t, s, db, token, c, a)
		setTestWriteGrant(t, s, token, writeWallet, true)
		firstCapacity = &map[string]string{a.ID: "1262.68"}
		configure(true, false)
		if _, err := s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		before := status()
		if len(before.Issuances) != 1 || before.Issuances[0].State != "applied" || before.Issuances[0].Issuance.Amount != "315.67" {
			t.Fatalf("prepayment was not confirmed: %+v", before.Issuances)
		}
		start = start.Add(21*time.Hour + 9*time.Minute + 31*time.Second)
		reset = start.Add(nativeWeek)
		point = start.Add(time.Minute)
		collectObservation(t, s, db, token, c, a)
		firstConflict := status().CycleConflicts
		if len(firstConflict) != 1 {
			t.Fatalf("missing original conflict: %+v", firstConflict)
		}
		for i, used := range []int{8, 16, 24} {
			point, percent = start.Add(time.Duration(i+1)*time.Hour), used
			collectObservation(t, s, db, token, c, a)
			for range 4 {
				collectWeeklyTestRound(t, s, ctx, "")
			}
		}
		blocked, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || blocked.State != "cycle_conflict" || blocked.Proposal != nil || blocked.Reference == nil ||
			blocked.Reference.Amount == nil || *blocked.Reference.Amount != "681.37" || blocked.Reference.Accounts[0].Reason != "ready" ||
			len(blocked.Issues) != 1 || blocked.Issues[0].CycleConflict == nil {
			t.Fatalf("qualified estimate did not retain its read-only reference: %+v %v", blocked, err)
		}
		conflict := blocked.Issues[0].CycleConflict
		if conflict.PreviousObservation == nil || !conflict.Previous.End.Equal(oldReset) || !conflict.Current.End.Equal(reset) {
			t.Fatalf("wrong evidence for the two periods: %+v", conflict)
		}
		input := WeeklyWalletCycleInput{PoolID: pool.PoolID, AccountID: a.ID, ParticipantID: member.ID, Decision: "same_cycle", Basis: firstConflict[0].Basis}
		calls := upstreamCalls
		if response := weeklyWalletPost(t, s, token, "resolve-cycle", input); response.Code != http.StatusConflict {
			t.Fatalf("stale evidence was accepted: %d %s", response.Code, response.Body)
		}
		input.Basis = conflict.Basis
		if response := weeklyWalletPost(t, s, "", "resolve-cycle", input); response.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated review returned %d %s", response.Code, response.Body)
		}
		reader, err := s.auth.CreateUser(ctx, token, auth.UserCreate{
			Username: "cycle-reader", Password: "ReaderPassword123", Enabled: true,
			Grants: auth.Grants{Features: []string{"balances"}, AccountIDs: []string{a.ID}, ParticipantIDs: []string{member.ID}},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, readerToken, err := s.auth.Login(ctx, reader.Username, "ReaderPassword123", netip.MustParseAddr("127.0.0.1"))
		if err != nil {
			t.Fatal(err)
		}
		if response := weeklyWalletPost(t, s, readerToken, "resolve-cycle", input); response.Code != http.StatusForbidden {
			t.Fatalf("restricted user resolved a cycle: %d %s", response.Code, response.Body)
		}
		input.Decision = "new_cycle"
		if response := weeklyWalletPost(t, s, token, "resolve-cycle", input); response.Code != http.StatusConflict {
			t.Fatalf("independent reset without evidence was accepted: %d %s", response.Code, response.Body)
		}
		input.Decision = "same_cycle"
		for range 2 {
			if response := weeklyWalletPost(t, s, token, "resolve-cycle", input); response.Code != http.StatusOK {
				t.Fatalf("cycle review returned %d %s", response.Code, response.Body)
			}
		}
		if counts := status(); upstreamCalls != calls || len(counts.CycleConflicts) != 0 || len(counts.Issuances) != 1 {
			t.Fatalf("review contacted upstream or changed issuance history: %+v", counts)
		}
		var reviews int
		if err = db.QueryRow(ctx, `SELECT count(*) FROM weekly_wallet_cycle_resolutions WHERE basis=$1`, input.Basis).Scan(&reviews); err != nil || reviews != 1 {
			t.Fatal("review was not stored once", reviews, err)
		}
		if ran, err := s.processScheduledWallet(ctx); err != nil || !ran {
			t.Fatal("wallet sample failed", ran, err)
		}
		configure(true, true)
		collectSettlementForTest(t, s, ctx, token, member.ID)
		quote, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || quote.Proposal == nil || quote.Proposal.Basis == nil || quote.Proposal.Delta != "365.7" ||
			quote.Proposal.Issuance.Contributions[0].Prior != "315.67" || quote.Proposal.Issuance.Contributions[0].Resolution != input.Basis {
			t.Fatalf("wrong formal difference or cycle evidence: %+v %v", quote, err)
		}
		request := WeeklyWalletApplyInput{PoolID: pool.PoolID, ParticipantID: member.ID, Basis: strings.Repeat("0", 64)}
		_, err = s.ApplyWeeklyWallet(ctx, token, request)
		requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
		request.Basis = *quote.Proposal.Basis
		hideProof = true
		auto := make(chan error, 1)
		go func() {
			_, err := s.applyWeeklyIssuance(ctx, pool.PoolID, member.ID, nil)
			auto <- err
		}()
		_, manualErr := s.ApplyWeeklyWallet(ctx, token, request)
		if err = <-auto; err != nil {
			t.Fatal(err)
		}
		if manualErr != nil {
			var failure *auth.Failure
			if !errors.As(manualErr, &failure) || failure.Status != http.StatusConflict {
				t.Fatal(manualErr)
			}
		}
		if got := status().Issuances; len(got) != 2 || got[0].State != "unknown" || got[0].ApplicationID == nil ||
			!got[0].Issuance.Contributions[0].phaseEnd().Equal(oldReset) || got[0].Issuance.Amount != "365.7" {
			t.Fatalf("racing settlement did not keep the original phase: %+v", got)
		}
		s, err = New(db, s.auth, bytes.Repeat([]byte{7}, 32), true)
		if err != nil {
			t.Fatal(err)
		}
		hideProof = false
		if _, err = s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := status().Issuances; len(got) != 2 || got[0].State != "applied" ||
			!equalStringPtr(got[1].ApplicationID, before.Issuances[0].ApplicationID) || balance != 68137 || writes != 2 {
			t.Fatalf("restart did not confirm the original settlement: %+v balance=%d writes=%d", got, balance, writes)
		}
		s.clock = func() time.Time { return oldReset.Add(time.Minute) }
		if _, err = s.processWeeklyWallet(ctx, ""); err != nil || writes != 2 || balance != 68137 {
			t.Fatal("old reset caused a second wallet adjustment", err, writes, balance)
		}
		if ok, err := s.processScheduledWallet(ctx); err != nil || !ok {
			t.Fatal("wallet read after the old reset failed", err)
		}
		preview, err := s.PreviewWeeklyWalletCalibration(ctx, token, pool.PoolID, "", 25)
		if err != nil || len(preview.Rows) != 1 || preview.Rows[0].Protected == nil || *preview.Rows[0].Protected != "681.37" ||
			preview.Rows[0].Reclaim == nil || *preview.Rows[0].Reclaim != "0" {
			t.Fatalf("old reset expired a reviewed cycle: %+v %v", preview, err)
		}
		return
	}
	if scenario == "expiry" {
		point, percent = time.Now().UTC().Add(-time.Minute), 0
		collectObservation(t, s, db, token, c, a)
		setTestWriteGrant(t, s, token, writeWallet, true)
		firstCapacity = &map[string]string{a.ID: "250"}
		configure(true, false)
		if _, err := s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		advance := status().Issuances
		if len(advance) != 1 || advance[0].State != "applied" || balance != 5000 || writes != 1 {
			t.Fatalf("fixture credit was not issued: %+v", advance)
		}
		var confirmed time.Time
		if err := db.QueryRow(ctx, `SELECT recorded_at FROM wallet_application_results WHERE application_id=$1 ORDER BY id DESC LIMIT 1`, advance[0].ApplicationID).Scan(&confirmed); err != nil {
			t.Fatal(err)
		}
		s.clock = func() time.Time { return reset.Add(time.Minute) }
		balance = 43561
		if _, err := s.processWeeklyWallet(ctx, ""); err != nil || writes != 1 {
			t.Fatal("incomplete proof authorized expiry recovery", writes, err)
		}
		for day := advance[0].RecordedAt.UTC().Truncate(24 * time.Hour); day.Before(reset); day = day.AddDate(0, 0, 1) {
			var capture string
			snapshot := UsageCapture{AccountID: a.ID, SourceID: a.SourceID, ConnectionRevision: c.Revision, UpstreamAccountID: a.UpstreamID, State: "exhausted"}
			if err := db.QueryRow(ctx, `INSERT INTO usage_captures(account_id,captured_at,snapshot,collection_day)
				VALUES($1,$2,$3,$4) RETURNING id::text`, a.ID, s.monitoringNow(), snapshot, day.Format(weeklyDate)).Scan(&capture); err != nil {
				t.Fatal(err)
			}
			exec(t, db, `INSERT INTO usage_day_jobs(source_id,account_id,connection_revision,fingerprint,day,scheduled,state,published_capture_id)
				SELECT source_id,id,$2,resource_fingerprint,$3,true,'complete',$4 FROM managed_accounts WHERE id=$1`,
				a.ID, c.Revision, day.Format(weeklyDate), capture)
			if used := confirmed.Add(time.Second); usageCalendarDay(day).contains(used) {
				cost, billingType := "14.39", int8(0)
				fact := UsageFact{ID: "21", UserID: &member.Binding.UpstreamUserID, BillingType: &billingType,
					BillingCandidate: "wallet", CreatedAt: used, Metrics: map[string]*string{"actual_cost": &cost}}
				exec(t, db, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact) VALUES($1,21,$2)`, capture, fact)
			}
		}
		if ok, err := s.processScheduledWallet(ctx); err != nil || !ok {
			t.Fatal("failed to sample the wallet", err)
		}
		preview, err := s.PreviewWeeklyWalletCalibration(ctx, token, pool.PoolID, "", 25)
		if err != nil || len(preview.Rows) != 1 || preview.Rows[0].Reclaim == nil || *preview.Rows[0].Reclaim != "35.61" {
			t.Fatalf("wrong expiry cap: %+v %v", preview, err)
		}
		quote, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || quote.State != "reclaim_ready" || quote.Proposal.Basis == nil || quote.Proposal.Delta != "-35.61" {
			t.Fatalf("reclaim suggestion did not match the preview: %+v %v", quote, err)
		}
		if pools := quote.Proposal.Issuance.Reclaim.Pools; len(pools) != 1 || pools[0] != pool.PoolID {
			t.Fatalf("unexpected recovery sources: %v", pools)
		}
		input := WeeklyWalletApplyInput{PoolID: quote.Pool.ID, ParticipantID: member.ID, Basis: *quote.Proposal.Basis, ReclaimConfirmation: "incorrect"}
		_, err = s.ApplyWeeklyWallet(ctx, token, input)
		requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
		input.ReclaimConfirmation = quote.Proposal.ReclaimConfirmation
		ledger = append([]map[string]any{{"id": 1000, "notes": "external debit", "type": "admin_balance", "status": "used", "used_by": 21, "value": -1}}, ledger...)
		if _, err := s.processWeeklyWallet(ctx, ""); err != nil || writes != 1 {
			t.Fatal("external debit left the expired balance attribution uncertain", writes, err)
		}
		ledger = ledger[1:]
		balance++
		_, err = s.ApplyWeeklyWallet(ctx, token, input)
		requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
		balance--
		frozen = 41561
		_, err = s.ApplyWeeklyWallet(ctx, token, input)
		requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
		s.clock = func() time.Time { return reset.Add(time.Hour) }
		if ok, err := s.processScheduledWallet(ctx); err != nil || !ok {
			t.Fatal("failed to refresh restricted wallet", err)
		}
		quote, err = recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || quote.Proposal == nil || quote.Proposal.Basis == nil || quote.Proposal.Delta != "-20" {
			t.Fatalf("wrong revised recovery ceiling: %+v %v", quote.Proposal, err)
		}
		input.Basis, input.ReclaimConfirmation = *quote.Proposal.Basis, quote.Proposal.ReclaimConfirmation
		applied, err := s.ApplyWeeklyWallet(ctx, token, input)
		if err != nil || applied.State != "applied" || applied.Issuance.Delta != "-20" ||
			len(applied.Issuance.Reclaim.Recoveries) != 1 || applied.Issuance.Reclaim.Credits[0].Spent != "14.39" {
			t.Fatalf("manual recovery ignored live available balance or lost its source: %+v %v", applied, err)
		}
		_, err = s.ApplyWeeklyWallet(ctx, token, input)
		requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
		frozen, hideAfterWrite = 0, true
		if _, err = s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := status().Issuances; len(got) != 3 || got[0].State != "unknown" || got[0].Issuance.Delta != "-15.61" ||
			got[0].Issuance.Reclaim.Credits[0].Recovered != "20" || got[0].Issuance.Reclaim.Recoveries[0].Origin != applied.Issuance.Reclaim.Recoveries[0].Origin {
			t.Fatalf("automatic recovery did not subtract the confirmed amount: %+v", got)
		}
		s, err = New(db, s.auth, bytes.Repeat([]byte{7}, 32), true)
		if err != nil {
			t.Fatal(err)
		}
		s.clock = func() time.Time { return reset.Add(time.Minute) }
		hideProof = false
		for range 2 {
			if _, err = s.processWeeklyWallet(ctx, ""); err != nil {
				t.Fatal(err)
			}
		}
		if got := status().Issuances; len(got) != 3 || got[0].State != "applied" || balance != 40000 || writes != 3 {
			t.Fatalf("recovery did not preserve external funds or replayed the request: %+v balance=%d writes=%d", got, balance, writes)
		}
		return
	}
	exec(t, db, `UPDATE pools SET weekly_wallet=weekly_wallet-'calibrate_balance' WHERE id=$1`, pool.PoolID)
	if manual {
		point, percent = start.Add(time.Minute), 0
	} else {
		exec(t, db, `INSERT INTO weekly_wallet_allocations(pool_id,account_id,participant_id,binding_id,period_end,phase,recorded_at,snapshot)
		 VALUES($1,$2,$3,$4,$5,'settlement',$6,$7)`, pool.PoolID, a.ID, member.ID, member.Binding.ID, start, start.Add(-time.Hour),
			weeklyWalletPlan{Gross: "20", Spent: "0", OpeningDebt: "0", Debt: "0", BalanceBefore: "20", Target: "20", ContractID: pool.ID, EstimateID: &pool.ID})
	}
	collectObservation(t, s, db, token, c, a)
	processEstimate := func() {
		t.Helper()
		for range 4 {
			collectWeeklyTestRound(t, s, ctx, "")
		}
	}
	assertReference := func(samples int, used, reason string, at time.Time) {
		t.Helper()
		quote, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || quote.State != "waiting_estimate" || quote.Proposal != nil || quote.Reference == nil ||
			quote.Reference.Amount == nil || *quote.Reference.Amount != "30" || len(quote.Reference.Accounts) != 1 {
			t.Fatalf("expected a read-only reference before formal qualification: %+v %v", quote, err)
		}
		row := quote.Reference.Accounts[0]
		if row.AccountID != a.ID || row.Amount == nil || *row.Amount != "30" || row.SharePercent == nil || *row.SharePercent != "40" ||
			row.Samples != samples || row.BasisAt == nil || !row.BasisAt.Equal(at) || row.UsedPercent == nil || *row.UsedPercent != used || row.Reason != reason {
			t.Fatalf("incorrect reference evidence: %+v", row)
		}
	}
	step := func() {
		t.Helper()
		if _, err := s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	step()
	if len(status().Issuances) != 0 {
		t.Fatal("disabled control attempted an advance")
	}
	if out := configure(true, false); out.State != "enabled" || out.AutoAllocate {
		t.Fatal("advance-only state not activated", out)
	}
	step()
	if len(status().Issuances) != 0 {
		t.Fatal("ungranted worker created an advance")
	}
	setTestWriteGrant(t, s, token, writeWallet, true)
	if manual {
		step()
		if len(status().Issuances) != 0 {
			t.Fatal("empty first-week capacity issued a credit")
		}
		firstCapacity = &map[string]string{a.ID: "100"}
		if got := configure(true, false); got.FirstWeekCapacity[a.ID] != "100" {
			t.Fatal("first-week capacity was not stored", got)
		}
	}
	s.UpstreamWritesDisabled = true
	step()
	if len(status().Issuances) != 0 {
		t.Fatal("worker created an advance during the emergency stop")
	}
	s.UpstreamWritesDisabled = false
	if !manual {
		migration, err := os.ReadFile("../database/migrations/051_migrate_weekly_wallet_source_continuity.sql")
		if err != nil {
			t.Fatal(err)
		}
		legacy := `UPDATE pools SET weekly_wallet=weekly_wallet-'source_continuity' WHERE id=$1`
		exec(t, db, legacy, pool.PoolID)
		exec(t, db, string(migration))
		before := status()
		if before.State != "enabled" {
			t.Fatal("eligible old weekly settings did not migrate", before)
		}
		saved, err := s.Save(ctx, token, SaveInput{Revision: c.Revision, BaseURL: server.URL + "/", CredentialAction: "keep"})
		if err != nil || saved.SourceChanged || !equalStringPtr(c.SourceID, saved.Configuration.SourceID) || saved.Configuration.Revision == c.Revision {
			t.Fatal("same-source save did not advance the configuration", saved, err)
		}
		c = saved.Configuration
		if got := status(); got.State != "enabled" || got.Revision != before.Revision || !got.Enabled || got.AutoAllocate {
			t.Fatal("current legacy settings did not continue on save", got)
		}

		// Reproduce settings already paused by a revision change before the upgrade.
		exec(t, db, legacy, pool.PoolID)
		exec(t, db, string(migration))
		c = save(t, s, token, server.URL)
		collectObservation(t, s, db, token, c, a)
		step()
		if got := status(); got.State != "paused" || !got.Enabled || got.AutoAllocate || len(got.Entries) != 1 {
			t.Fatal("previously paused settings resumed without confirmation", got)
		}
		if got := configure(true, false); got.State != "enabled" {
			t.Fatal("saving the existing switches did not resume the control", got)
		}
		rejected, err := s.Save(ctx, token, SaveInput{Revision: c.Revision, BaseURL: server.URL, CredentialAction: "replace", Credential: "fixture-rejected"})
		if err != nil || rejected.SourceChanged {
			t.Fatal("fixture credential rotation failed", rejected, err)
		}
		advanceCollectionFixture(t, db)
		queueAccount(t, s, token, rejected.Configuration, a.ID)
		processQueued(t, s)
		step()
		view, err := s.GetEstimateCurrent(ctx, token, a.ID)
		if err != nil || view.NativeWeekly == nil || view.NativeWeekly.State != "quota_unavailable" || len(status().Entries) != 1 {
			t.Fatalf("a rejected credential reused old proof to qualify new work: %+v %v", view.NativeWeekly, err)
		}
		c = save(t, s, token, server.URL)
		collectObservation(t, s, db, token, c, a)
	}
	preflightBlockers := []struct{ fault, reason string }{
		{"AFFILIATE_REBATE_ACTIVE", "AFFILIATE_REBATE_ACTIVE"},
		{"AFFILIATE_SETTINGS_UNVERIFIED", "AFFILIATE_SETTINGS_UNVERIFIED"},
		{"SETTINGS_UNREADABLE", "SETTINGS_UNREADABLE"},
		{"WRITE_MODE_UNVERIFIED", "WRITE_MODE_UNVERIFIED"},
		{"WRITE_MODE_SIMPLE", "WRITE_MODE_SIMPLE"},
		{"MODE_PROBE_EMPTY", "MODE_PROBE_EMPTY"},
		{"mode forbidden", "WRITE_MODE_UNVERIFIED"},
		{"mode upstream failure", "WRITE_MODE_UNVERIFIED"},
		{"mode compliance required", "WRITE_MODE_UNVERIFIED"},
		{"mode malformed", "WRITE_MODE_UNVERIFIED"},
		{"WALLET_FIELDS_UNVERIFIED", "WALLET_FIELDS_UNVERIFIED"},
		{"UPSTREAM_BUSY", "UPSTREAM_BUSY"},
	}
	withPreflightBlocker := func(reason string, attempt func()) {
		t.Helper()
		if reason == "UPSTREAM_BUSY" {
			release, err := s.EnableUpstreamLimits(ctx, db, "weekly-wallet-preflight", 16, 1000)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				release()
				s.upstream.budget = nil
				exec(t, db, "UPDATE upstream_request_budgets SET retry_at=NULL")
			}()
		}
		mu.Lock()
		preflightBlocker = reason
		mu.Unlock()
		defer func() {
			mu.Lock()
			preflightBlocker = ""
			mu.Unlock()
		}()
		attempt()
	}
	assertBackgroundBlock := func(reason string) {
		t.Helper()
		step()
		background, err := s.GetMonitoringBackground(ctx, token)
		blocked := background.Tasks[backgroundIssuance]
		if err != nil || blocked.LastRunAt == nil || blocked.LastError == nil || blocked.LastError.Code != reason {
			t.Fatal("background issuance did not report", reason, blocked, err)
		}
	}
	for _, blocker := range preflightBlockers {
		withPreflightBlocker(blocker.fault, func() { assertBackgroundBlock(blocker.reason) })
	}
	const pendingRequest = "AAAAAAAAAAAAAAAAAAAAAA"
	exec(t, db, `INSERT INTO wallet_application_requests(actor_id,request_id,request_digest,participant_id,binding_id,attempted_at,snapshot)
	 SELECT id,$1,repeat('a',64),$2,$3,clock_timestamp(),'{"unit":"native_wallet","state":"unknown","dispatch_state":"unknown"}'
	 FROM auth_users WHERE username='admin'`, pendingRequest, member.ID, member.Binding.ID)
	assertBackgroundBlock("PENDING_ADJUSTMENT")
	exec(t, db, "DELETE FROM wallet_application_requests WHERE request_id=$1", pendingRequest)
	var blockedRequests int
	if err = db.QueryRow(ctx, "SELECT count(*) FROM wallet_application_requests").Scan(&blockedRequests); err != nil || blockedRequests != 0 || len(status().Issuances) != 0 {
		t.Fatal("an unavailable credit created repeat attempts", blockedRequests, err)
	}
	mu.Lock()
	blockedWrites := writes
	mu.Unlock()
	if blockedWrites != 0 {
		t.Fatal("blocked worker posted a balance change", blockedWrites)
	}
	if manual {
		step()
	} else {
		assertPaused := func() {
			t.Helper()
			step()
			mu.Lock()
			actualWrites := writes
			mu.Unlock()
			if got := status(); got.State != "paused" || len(got.Issuances) != 0 || actualWrites != 0 {
				t.Fatal("paused control was authorized to issue", got.State, actualWrites)
			}
		}
		// Seed the authority boundary produced by migration 040.
		exec(t, db, `UPDATE auth_users SET revision=revision+1,background_min_revision=revision+1 WHERE username='admin'`)
		assertPaused()
		configure(true, false)
		exec(t, db, `UPDATE auth_users SET background_min_revision=revision WHERE username='admin'`)
		if got := status(); got.State != "enabled" {
			t.Fatal("upgrade paused a previously valid control", got.State)
		}

		const recoveredPassword = "RecoveredWeekly123"
		const changedPassword = "TestPassword123"
		if err = s.auth.ResetAdministratorPassword(ctx, "admin", recoveredPassword); err != nil {
			t.Fatal(err)
		}
		_, token, err = s.auth.Login(ctx, "admin", recoveredPassword, netip.MustParseAddr("127.0.0.1"))
		if err != nil {
			t.Fatal(err)
		}
		assertPaused()
		configure(true, false)

		exec(t, db, `UPDATE auth_users SET must_change_password=true WHERE username='admin'`)
		step()
		mu.Lock()
		actualWrites := writes
		mu.Unlock()
		if actualWrites != 0 {
			t.Fatal("forced password change did not block issuance", actualWrites)
		}
		exec(t, db, `UPDATE auth_users SET must_change_password=false WHERE username='admin'`)
		owner, err := s.auth.Current(ctx, token, false)
		if err != nil {
			t.Fatal(err)
		}
		grants := auth.Grants{Features: []string{}, AccountIDs: []string{}, ParticipantIDs: []string{}}
		if _, err = s.auth.UpdateUser(ctx, token, auth.UserUpdate{ID: owner.User.ID, Revision: owner.User.Revision, Username: "weekly-owner", Role: "admin", Enabled: true, Grants: grants}); err != nil {
			t.Fatal(err)
		}
		if got := status(); got.State != "enabled" {
			t.Fatal("profile update paused issuance", got.State)
		}

		await := func(started <-chan struct{}, request string) {
			t.Helper()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("issuance did not reach", request)
			}
		}
		started, release := make(chan struct{}), make(chan struct{})
		mu.Lock()
		walletReadStarted, allowWalletRead = started, release
		mu.Unlock()
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		done := make(chan error, 1)
		go func() {
			_, err := s.applyWeeklyIssuance(ctx, pool.PoolID, member.ID, nil)
			done <- err
		}()
		await(started, "preflight GET before revocation")
		if active := db.Stat().AcquiredConns(); active != 0 {
			t.Fatal("preflight held database connections", active)
		}
		exec(t, db, `UPDATE auth_users SET must_change_password=true WHERE id=$1`, owner.User.ID)
		unblock()
		if err = <-done; err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		actualWrites = writes
		mu.Unlock()
		if actualWrites != 0 {
			t.Fatal("preflight dispatched after revocation", actualWrites)
		}
		exec(t, db, `UPDATE auth_users SET must_change_password=false WHERE id=$1`, owner.User.ID)

		readStart, readRelease := make(chan struct{}), make(chan struct{})
		postStart, postRelease := make(chan struct{}), make(chan struct{})
		historyStart, historyRelease := make(chan struct{}), make(chan struct{})
		releaseRead := sync.OnceFunc(func() { close(readRelease) })
		releasePost := sync.OnceFunc(func() { close(postRelease) })
		releaseHistory := sync.OnceFunc(func() { close(historyRelease) })
		defer releaseRead()
		defer releasePost()
		defer releaseHistory()
		mu.Lock()
		walletReadStarted, allowWalletRead = readStart, readRelease
		writeStarted, allowWrite = postStart, postRelease
		ledgerStarted, allowLedger = historyStart, historyRelease
		mu.Unlock()
		go func() {
			_, err := s.applyWeeklyIssuance(ctx, pool.PoolID, member.ID, nil)
			done <- err
		}()
		await(readStart, "preflight GET before password change")
		changed := make(chan error, 1)
		go func() { changed <- s.auth.ChangePassword(ctx, token, recoveredPassword, changedPassword) }()
		select {
		case err = <-changed:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("password change waited for the wallet preflight GET")
		}
		releaseRead()
		await(postStart, "actual balance POST")
		revoked := make(chan error, 1)
		go func() {
			_, err := db.Exec(ctx, `UPDATE auth_users SET must_change_password=true WHERE id=$1`, owner.User.ID)
			revoked <- err
		}()
		awaitLockWait(t, db, "%UPDATE auth_users SET must_change_password=true%")
		releasePost()
		await(historyStart, "ledger receipt GET")
		select {
		case err = <-revoked:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("revocation still waited for the ledger GET")
		}
		if active := db.Stat().AcquiredConns(); active != 0 {
			t.Fatal("ledger receipt held database connections", active)
		}
		exec(t, db, `UPDATE auth_users SET must_change_password=false WHERE id=$1`, owner.User.ID)
		releaseHistory()
		if err = <-done; err != nil {
			t.Fatal(err)
		}
		var changedSession auth.Session
		changedSession, token, err = s.auth.Login(ctx, "weekly-owner", changedPassword, netip.MustParseAddr("127.0.0.1"))
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		actualWrites = writes
		writeRevision := firstWriteOwnerRevision
		mu.Unlock()
		if actualWrites != 1 || writeRevision != changedSession.User.Revision {
			t.Fatal("issuance did not dispatch once after the password change", actualWrites, writeRevision, changedSession.User.Revision)
		}
		background, err := s.GetMonitoringBackground(ctx, token)
		issuance := background.Tasks[backgroundIssuance]
		if err != nil || issuance.LastRunAt == nil || issuance.LastError == nil || !issuance.LastRunAt.After(issuance.LastError.At) ||
			issuance.NextRunAt != nil || issuance.State != "unknown" {
			t.Fatal("issuing recorded a false plan or omitted the actual attempt", issuance, err)
		}
	}
	step()
	now := status()
	if len(now.Entries) != historical || len(now.Issuances) != 1 || now.Issuances[0].State != "applied" || now.Issuances[0].Issuance.Amount != advanceAmount {
		t.Fatal("the previous final amount was not advanced exactly once", now)
	}
	if manual {
		mu.Lock()
		point, percent = start.Add(time.Hour), 8
		mu.Unlock()
		collectObservation(t, s, db, token, c, a)
		processEstimate()
		assertReference(1, "8", "collecting_samples", start.Add(time.Hour))
		collectObservation(t, s, db, token, c, a)
		assertReference(1, "8", "collecting_samples", start.Add(time.Hour))
	}
	if _, err = s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{ID: pool.PoolID, Revision: "1", PoolRevision: pool.Revision}); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("stale disable succeeded", err)
	}
	if _, err = s.GetWeeklyWallet(ctx, "", pool.PoolID); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatal("unauthenticated reader saw allocation history", err)
	}
	mu.Lock()
	balance, point, percent = 15, start.Add(2*time.Hour), 16
	mu.Unlock()
	collectObservation(t, s, db, token, c, a)
	if manual {
		assertReference(1, "8", "waiting_latest_estimate", start.Add(time.Hour))
		processEstimate()
		assertReference(2, "16", "collecting_samples", start.Add(2*time.Hour))
		assertUnavailable := func(reason string) {
			t.Helper()
			quote, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
			if err != nil || quote.Proposal != nil || quote.Reference == nil || quote.Reference.Amount != nil ||
				len(quote.Reference.Accounts) != 1 || quote.Reference.Accounts[0].Reason != reason || quote.Reference.Accounts[0].Amount != nil {
				t.Fatalf("expected reference to be unavailable for %s: %+v %v", reason, quote, err)
			}
		}
		var id int64
		var work nativeWeeklyWork
		if err := db.QueryRow(ctx, `SELECT id,work FROM native_weekly_estimates WHERE account_id=$1 AND result IS NOT NULL ORDER BY id DESC LIMIT 1`, a.ID).Scan(&id, &work); err != nil {
			t.Fatal(err)
		}
		olderPeriod := *work.Plan.Period
		olderPeriod.StartAt = olderPeriod.StartAt.Add(-nativeWeek)
		changed := work
		changed.Plan.Period = &olderPeriod
		exec(t, db, `UPDATE native_weekly_estimates SET work=$1 WHERE id=$2`, changed, id)
		assertUnavailable("period_changed")
		changed = work
		changed.Plan.Binding = "previous-source"
		exec(t, db, `UPDATE native_weekly_estimates SET work=$1 WHERE id=$2`, changed, id)
		assertUnavailable("condition_changed")
		exec(t, db, `UPDATE native_weekly_estimates SET work=$1 WHERE id=$2`, work, id)
		exec(t, db, `UPDATE monitoring_config SET stale_after_seconds=interval_seconds WHERE singleton`)
		assertUnavailable("source_stale")
		exec(t, db, `UPDATE monitoring_config SET stale_after_seconds=$1 WHERE singleton`, policy.StaleAfterSeconds)
		if out := configure(false, true); out.Enabled || !out.AutoAllocate {
			t.Fatal("automatic allocation was not enabled in the fixture", out)
		}
		step()
		if len(status().Issuances) != 1 {
			t.Fatal("a read-only two-sample reference triggered automatic settlement")
		}
		configure(true, false)
	}
	mu.Lock()
	point, percent = start.Add(3*time.Hour), 24
	mu.Unlock()
	collectObservation(t, s, db, token, c, a)
	processEstimate()
	var estimateID string
	var qualified nativeWeeklyWork
	if err = db.QueryRow(ctx, `SELECT id::text,work FROM native_weekly_estimates WHERE account_id=$1
	 AND result #>> '{cumulative,confidence}'='trusted' ORDER BY id DESC LIMIT 1`, a.ID).Scan(&estimateID, &qualified); err != nil {
		t.Fatal(err)
	}
	if manual {
		exec(t, db, `UPDATE native_weekly_estimates SET result=jsonb_set(result,'{cumulative,confidence}','"unstable"'),
		 work=work-'wallet_capacity' WHERE id=$1`, estimateID)
		assertReference(3, "24", "unstable_estimate", start.Add(3*time.Hour))
		exec(t, db, `UPDATE native_weekly_estimates SET work=$2 WHERE id=$1`, estimateID, qualified)
		collectSettlementForTest(t, s, ctx, token, member.ID)
		mu.Lock()
		beforeReads := walletReads
		mu.Unlock()
		ref, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		mu.Lock()
		afterReads := walletReads
		mu.Unlock()
		if afterReads != beforeReads {
			t.Fatal("recommendation computation or reading contacted the wallet endpoint")
		}
		if err != nil || ref.Proposal == nil || ref.Proposal.Issuance == nil || !equalStringPtr(ref.Proposal.Issuance.Contributions[0].EstimateID, &estimateID) {
			t.Fatalf("independently trusted actual costs did not qualify: %+v %v", ref, err)
		}
		exec(t, db, `UPDATE native_weekly_estimates SET result=jsonb_set(result,'{cumulative,confidence}','"trusted"') WHERE id=$1`, estimateID)
	}
	mu.Lock()
	point, percent = point.Add(time.Minute), 26
	mu.Unlock()
	collectObservation(t, s, db, token, c, a)
	step()
	if len(status().Issuances) != 1 {
		t.Fatal("advance-only control performed a settlement")
	}
	automatic := !manual
	if out := configure(false, automatic); out.Enabled || out.AutoAllocate != automatic {
		t.Fatal("settlement depends on enabling prepay", out)
	}
	if automatic {
		exec(t, db, `UPDATE monitoring_config SET stale_after_seconds=interval_seconds WHERE singleton`)
		mu.Lock()
		blockAccount = true
		mu.Unlock()
		advanceCollectionFixture(t, db)
		queueAccount(t, s, token, c, a.ID)
		processQueued(t, s)
		step()
		view, err := s.GetEstimateCurrent(ctx, token, a.ID)
		if err != nil || len(status().Issuances) != 1 || view.NativeWeekly == nil || view.NativeWeekly.State != "quota_unavailable" {
			t.Fatalf("a current account read failure reused the stale published estimate: %+v %v", view.NativeWeekly, err)
		}
		mu.Lock()
		blockAccount = false
		mu.Unlock()
		collectObservation(t, s, db, token, c, a)
		view, err = s.GetEstimateCurrent(ctx, token, a.ID)
		if err != nil || view.NativeWeekly == nil || view.NativeWeekly.State != "source_stale" || view.NativeWeekly.Latest == nil ||
			view.NativeWeekly.Latest.ID != estimateID || view.NativeWeekly.Remaining != nil || view.NativeWeekly.Allocation == nil ||
			len(view.NativeWeekly.Allocation.Members) != 1 || view.NativeWeekly.Allocation.Members[0].Remaining != nil {
			t.Fatalf("idle success did not retain authorized capacity through the final projection: %+v %v", view.NativeWeekly, err)
		}
		control := status()
		calibrate := false
		if _, err := s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{
			ID: pool.PoolID, PoolRevision: control.PoolRevision, Revision: control.Revision, AutoAllocate: true, CalibrateBalance: &calibrate,
		}); err != nil {
			t.Fatal(err)
		}
		var advanceConfirmed time.Time
		if err := db.QueryRow(ctx, "SELECT MAX(recorded_at) FROM wallet_application_results WHERE application_id=$1", control.Issuances[0].ApplicationID).Scan(&advanceConfirmed); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		lateWalletUse = advanceConfirmed.UTC().Add(time.Microsecond)
		mu.Unlock()
		var cutoff time.Time
		for range 2 {
			waiting, err := s.applyWeeklyIssuance(ctx, pool.PoolID, member.ID, nil)
			if err != nil || waiting.State != "waiting_evidence" || len(waiting.settlementDemands) != 1 || len(status().Issuances) != 1 {
				t.Fatalf("automatic settlement skipped usage collection: %+v %v", waiting, err)
			}
			requested := waiting.settlementDemands[0].Key.Range.End
			if !cutoff.IsZero() && !requested.Equal(cutoff) {
				t.Fatalf("pending collection cutoff moved from %v to %v", cutoff, requested)
			}
			cutoff = requested
		}
		for range 3 {
			collectUsageTestRound(t, s, ctx)
		}
		var savedUse time.Time
		if err := db.QueryRow(ctx, `SELECT (f.fact->>'created_at')::timestamptz
			FROM usage_day_jobs j JOIN usage_capture_facts f ON f.capture_id=COALESCE(j.work_capture_id,j.published_capture_id)
			WHERE j.account_id=$1 AND f.upstream_id=4`, a.ID).Scan(&savedUse); err != nil || !savedUse.Equal(lateWalletUse) || !savedUse.Before(cutoff) {
			t.Fatalf("late usage did not reach the confirmed cutoff: saved=%s late=%s cutoff=%s err=%v", savedUse, lateWalletUse, cutoff, err)
		}
		settlementAmount = "17"
		if scenario == "usage-changed" {
			readStarted, readRelease := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(readRelease) })
			defer release()
			mu.Lock()
			walletReadStarted, allowWalletRead = readStarted, readRelease
			mu.Unlock()
			done := make(chan error, 1)
			go func() {
				_, err := s.applyWeeklyIssuance(ctx, pool.PoolID, member.ID, nil)
				done <- err
			}()
			select {
			case <-readStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("auto settlement did not reach the wallet check")
			}
			exec(t, db, `UPDATE usage_capture_facts f SET fact=jsonb_set(fact,'{metrics,actual_cost}','"30"')
			 FROM usage_day_jobs j WHERE f.capture_id=COALESCE(j.work_capture_id,j.published_capture_id)
			 AND j.account_id=$1 AND f.upstream_id=4`, a.ID)
			release()
			if err := <-done; err != nil || len(status().Issuances) != 1 {
				t.Fatalf("obsolete usage basis reserved a formal issuance: %v", err)
			}
			background, err := s.GetMonitoringBackground(ctx, token)
			lastError := background.Tasks[backgroundIssuance].LastError
			if err != nil || lastError == nil || lastError.Code != "BASIS_CHANGED" {
				t.Fatalf("obsolete usage basis did not invalidate dispatch: %+v %v", lastError, err)
			}
			settled, err := s.applyWeeklyIssuance(ctx, pool.PoolID, member.ID, nil)
			if err != nil || settled.State != "applied" || settled.ApplicationID != nil || settled.Issuance == nil || settled.Issuance.Amount != "0" {
				t.Fatalf("usage exhausted the allowance but did not record a zero settlement: %+v %v", settled, err)
			}
			s, err = New(db, s.auth, bytes.Repeat([]byte{7}, 32), true)
			if err != nil {
				t.Fatal(err)
			}
			step()
			history := status().Issuances
			mu.Lock()
			sent := writes
			mu.Unlock()
			if len(history) != 2 || history[0].ID != settled.ID || sent != 1 {
				t.Fatal("restarting replayed a zero settlement", history, sent)
			}
			return
		}
	}
	if _, err = s.GetWeeklyWalletRecommendation(ctx, "", member.ID); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatal("unauthenticated reader saw the recommendation", err)
	}
	if manual {
		setTestWriteGrant(t, s, token, writeWallet, false)
		preview, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || preview.State != "ready" || preview.Proposal == nil || preview.Proposal.Basis != nil ||
			preview.Proposal.BlockedReason != writeGrantNeeded ||
			preview.Proposal.Issuance == nil || preview.Proposal.Issuance.Contributions[0].Gross != "30" || preview.Proposal.Delta != settlementAmount {
			t.Fatalf("ungranted preview lost allocation amounts: %+v %v", preview, err)
		}
		var requests int
		if err = db.QueryRow(ctx, `SELECT count(*) FROM wallet_application_requests`).Scan(&requests); err != nil || requests != 1 || len(status().Issuances) != 1 {
			t.Fatal("preview changed the existing wallet history", requests, err)
		}
		mu.Lock()
		before, sent := balance, writes
		mu.Unlock()
		if before != 15 || sent != 1 {
			t.Fatal("preview dispatched a native adjustment", before, sent)
		}
		setTestWriteGrant(t, s, token, writeWallet, true)
	}
	beforeLocal := func() int {
		mu.Lock()
		defer mu.Unlock()
		return upstreamCalls
	}
	before := beforeLocal()
	if _, err := s.QueueWeeklyWalletRecommendation(ctx, token, member.ID); err != nil || beforeLocal() != before {
		t.Fatal("recalculation admission used upstream or failed", err)
	}
	unverified, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
	if err != nil || unverified.Proposal == nil || unverified.Proposal.Basis != nil ||
		unverified.Proposal.BlockedReason != "WALLET_FIELDS_UNVERIFIED" || unverified.Proposal.Delta != settlementAmount || beforeLocal() != before {
		t.Fatalf("missing or failed wallet sample did not preserve a local proposal: %+v %v", unverified, err)
	}
	if ran, err := s.processScheduledWallet(ctx); err != nil || !ran {
		t.Fatal("scheduled wallet sample did not run", ran, err)
	}
	quote, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
	if err != nil || quote.State != "ready" || quote.Reference != nil || quote.Pool == nil || quote.Pool.ID != pool.PoolID || quote.Proposal == nil || quote.Proposal.Basis == nil || quote.Proposal.Delta != settlementAmount ||
		quote.Proposal.Issuance == nil || quote.Proposal.Issuance.Contributions[0].Gross != "30" || quote.Proposal.Issuance.Contributions[0].Share != share ||
		quote.Proposal.Issuance.Contributions[0].Prior != advanceAmount || !equalStringPtr(quote.Proposal.Issuance.Contributions[0].EstimateID, &estimateID) {
		t.Fatal("failed to generate the native recommendation across mixed billing types", quote, err)
	}
	if scenario == "connection" {
		c = save(t, s, token, server.URL)
		before := beforeLocal()
		afterSave, err := s.GetWeeklyWalletRecommendation(ctx, token, member.ID)
		if err != nil || afterSave.Proposal == nil || afterSave.Proposal.Basis != nil ||
			afterSave.Proposal.BlockedReason != "WRITE_PREFLIGHT_REQUIRED" || afterSave.Proposal.Delta != settlementAmount ||
			beforeLocal() != before {
			t.Fatalf("connection revision discarded the readable proposal or reused its proof: %+v %v", afterSave.Proposal, err)
		}
		if ran, err := s.processScheduledWallet(ctx); err != nil || !ran {
			t.Fatal("new revision was not sampled", ran, err)
		}
		collectObservation(t, s, db, token, c, a)
		processEstimate()
		collectSettlementForTest(t, s, ctx, token, member.ID)
		recomputed, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || recomputed.Proposal == nil || recomputed.Proposal.Basis == nil || recomputed.Proposal.BlockedReason != "" ||
			equalStringPtr(recomputed.Proposal.Basis, quote.Proposal.Basis) {
			t.Fatalf("fresh evidence did not restore the new revision's basis: %+v %v", recomputed.Proposal, err)
		}
		return
	}
	request := WeeklyWalletApplyInput{PoolID: pool.PoolID, ParticipantID: member.ID, Basis: *quote.Proposal.Basis}
	if manual {
		for _, blocker := range preflightBlockers {
			reason := blocker.reason
			s.recordWeeklyWalletPreflight(ctx, storedConfig{Configuration: c}, s.monitoringNow(), "")
			withPreflightBlocker(blocker.fault, func() {
				response := weeklyWalletPost(t, s, token, "apply", request)
				var envelope struct {
					Code   string
					Status int
					Data   struct{ Reason string }
				}
				status, code := http.StatusConflict, "WEEKLY_ISSUANCE_BLOCKED"
				if reason == "UPSTREAM_BUSY" {
					status, code = http.StatusServiceUnavailable, "WEEKLY_ISSUANCE_UNAVAILABLE"
				}
				if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || response.Code != status ||
					envelope.Status != status || envelope.Code != code || envelope.Data.Reason != reason ||
					bytes.Contains(response.Body.Bytes(), []byte("private upstream")) {
					t.Fatalf("preflight response for %s: %d %s, %v", reason, response.Code, response.Body, err)
				}
				before := beforeLocal()
				readback, err := s.GetWeeklyWalletRecommendation(ctx, token, member.ID)
				if err != nil || readback.Proposal == nil || readback.Proposal.Basis != nil ||
					readback.Proposal.BlockedReason != weeklyIssuanceBlock(reason) ||
					readback.Proposal.Delta != settlementAmount || beforeLocal() != before {
					t.Fatalf("live blocker %s did not reach the local proposal: %+v %v", reason, readback.Proposal, err)
				}
			})
		}
		var requests int
		if err = db.QueryRow(ctx, "SELECT count(*) FROM wallet_application_requests").Scan(&requests); err != nil || requests != 1 {
			t.Fatal("blocked manual application wrote a new intent", requests, err)
		}
		mu.Lock()
		sent := writes
		mu.Unlock()
		if sent != 1 {
			t.Fatal("blocked manual application posted a balance change", sent)
		}
	}
	mu.Lock()
	balance, frozen, hideProof, hideBalance = 14, 10, true, true
	mu.Unlock()
	if manual {
		got, err := s.ApplyWeeklyWallet(ctx, token, request)
		if err != nil || got.State != "unknown" || got.ApplicationID == nil {
			t.Fatal("manual settlement lost its native receipt", got, err)
		}
		_, err = s.ApplyWeeklyWallet(ctx, token, request)
		requireWeeklyIssuanceBlock(t, err, "PENDING_ADJUSTMENT")
	} else {
		dispatch, abort := context.WithCancel(ctx)
		mu.Lock()
		interruptDispatch = abort
		mu.Unlock()
		_, err := s.applyWeeklyIssuance(dispatch, pool.PoolID, member.ID, nil)
		abort()
		if !errors.Is(err, context.Canceled) {
			t.Fatal("interrupted POST did not stop receipt publication", err)
		}
		if last := status().Issuances[0]; last.State != "pending" || last.ApplicationID == nil {
			t.Fatal("interrupted POST lost its committed intent", last)
		}
		s, err = New(db, s.auth, bytes.Repeat([]byte{7}, 32), true)
		if err != nil {
			t.Fatal(err)
		}
		step()
	}
	now = status()
	last := now.Issuances[0]
	if len(now.Entries) != historical || len(now.Issuances) != 2 || last.State != "unknown" || last.Phase != "settlement" ||
		last.Issuance.Contributions[0].Gross != "30" || last.Issuance.Amount != settlementAmount || last.Issuance.Balance != nil {
		t.Fatalf("uncertain or inexact native settlement: plan=%+v status=%+v expected amount=%s", last.Issuance, now, settlementAmount)
	}
	if automatic {
		var usage []weeklySettlementUsage
		if err = db.QueryRow(ctx, "SELECT snapshot->'settlement_usage' FROM weekly_wallet_issuances WHERE id=$1", last.ID).Scan(&usage); err != nil {
			t.Fatal(err)
		}
		if len(usage) != 1 || usage[0].Spent != "13" || usage[0].AdvanceSpent != "10" ||
			len(usage[0].Captures) < 2 || !usage[0].Cutoff.After(lateWalletUse) {
			t.Fatalf("receipt did not retain the settlement usage: %+v", usage)
		}
	}
	s, err = New(db, s.auth, bytes.Repeat([]byte{7}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	step()
	mu.Lock()
	gotBalance, sent := balance, writes
	hideProof = false
	mu.Unlock()
	credit, _ := strconv.Atoi(settlementAmount)
	if gotBalance != 14+credit || sent != 2 {
		t.Fatal("restart re-dispatched a possibly applied credit", gotBalance, sent)
	}
	replacement := SaveInput{Revision: c.Revision, BaseURL: server.URL + "/replacement", CredentialAction: "clear", Confirmation: "更换地址"}
	if _, err = s.Save(ctx, token, replacement); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("source switch did not block on an unknown result", err)
	}
	c = save(t, s, token, server.URL)
	setTestWriteGrant(t, s, token, writeWallet, false)
	out, err := s.ReconcileWalletApplication(ctx, token, *last.ApplicationID)
	if err != nil || out.State != "applied" || out.Details.NativeAdjustment.BalanceAfter != nil ||
		out.Details.NativeAdjustment.LedgerID == "" || out.Details.Input.NativeDelta != settlementAmount {
		t.Fatal("credit was not confirmed by its original native record", out, err)
	}
	step()
	now = status()
	if len(now.Issuances) != 2 || now.Issuances[0].State != "applied" || now.Issuances[0].Issuance.Amount != settlementAmount {
		t.Fatal("lost the confirmed credit", now)
	}
	mu.Lock()
	sent = writes
	readsOfVersion := versionReads
	mu.Unlock()
	if sent != 2 {
		t.Fatalf("expected two credits, got %d adjustments", sent)
	}
	if readsOfVersion != 0 {
		t.Fatalf("weekly payout or receipt depended on %d version requests", readsOfVersion)
	}
	replacement.Revision = c.Revision
	switched, err := s.Save(ctx, token, replacement)
	if err != nil || !switched.SourceChanged || equalStringPtr(c.SourceID, switched.Configuration.SourceID) {
		t.Fatal("changed address did not allocate a separate source", switched, err)
	}
	if got := status(); got.State == "enabled" || len(got.Issuances) != 2 || !equalStringPtr(got.Issuances[0].ApplicationID, last.ApplicationID) {
		t.Fatal("source switch reused controls or lost an original receipt", got)
	}
	view, err := s.GetEstimateCurrent(ctx, token, a.ID)
	if err != nil || view.NativeWeekly == nil || view.NativeWeekly.State != "condition_changed" || view.NativeWeekly.Latest != nil || view.NativeWeekly.Allocation != nil {
		t.Fatalf("old source supplied current allocation evidence after switching: %+v %v", view.NativeWeekly, err)
	}
}
