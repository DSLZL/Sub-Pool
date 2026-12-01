package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/database"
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

func TestWeeklyWalletDebtCarriesWithoutChargingUsageTwice(t *testing.T) {
	old := &weeklyWalletEntry{Plan: weeklyWalletPlan{Gross: "100", Debt: "0"}}
	advance, ok := calculateWeeklyWallet(weeklyWalletAmount("50"), "8", old, false)
	if !ok || advance.Target != "50" || advance.Debt != "0" {
		t.Fatal(advance, ok)
	}
	previous := &weeklyWalletEntry{Plan: advance}
	final, ok := calculateWeeklyWallet(weeklyWalletAmount("30"), "15", previous, true)
	if !ok || final.Spent != "35" || final.Target != "0" || final.Debt != "5" {
		t.Fatal(final, ok)
	}
	previous.Plan = final
	nextAdvance, ok := calculateWeeklyWallet(weeklyWalletAmount("3"), "0", previous, false)
	if !ok || nextAdvance.Target != "0" || nextAdvance.Debt != "2" || nextAdvance.OpeningDebt != "5" {
		t.Fatal(nextAdvance, ok)
	}
	previous.Plan = nextAdvance
	nextFinal, ok := calculateWeeklyWallet(weeklyWalletAmount("3"), "0", previous, true)
	if !ok || nextFinal.Target != "0" || nextFinal.Debt != "2" {
		t.Fatal("a final calculation credited or recovered the same opening debt twice", nextFinal, ok)
	}
	previous.Plan = nextFinal
	following, ok := calculateWeeklyWallet(weeklyWalletAmount("10"), "0", previous, false)
	if !ok || following.Target != "8" || following.Debt != "0" {
		t.Fatal("the next grant did not recover the remaining debt", following, ok)
	}
	if pre, ok := calculateWeeklyWallet(weeklyWalletAmount("50"), "-2", old, false); !ok || pre.Target != "48" || pre.OpeningDebt != "2" {
		t.Fatal("native overdraft was not carried independently", pre, ok)
	}
	if _, ok := calculateWeeklyWallet(weeklyWalletAmount("60"), "51", &weeklyWalletEntry{Plan: advance}, true); ok {
		t.Fatal("an unexpected credit was counted as negative usage")
	}
}

func TestWeeklyWalletWorkerNativeAdvanceSettlementAndNoReplay(t *testing.T) {
	for _, version := range []string{"0.2.23", "0.2.24", "0.3.0", "dev-preview+local", ""} {
		name := version
		if name == "" {
			name = "version route unavailable"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("automatic without prepay enabled", func(t *testing.T) { testWeeklyWalletSettlement(t, false, version, false, false) })
			t.Run("manual recommendation without automation", func(t *testing.T) { testWeeklyWalletSettlement(t, true, version, false, false) })
		})
	}
}

func requireWeeklyIssuanceBlock(t *testing.T, err error, reason string) {
	t.Helper()
	var failure *auth.Failure
	if !errors.As(err, &failure) || failure.Code != "WEEKLY_ISSUANCE_BLOCKED" || failure.Status != http.StatusConflict || failure.Reason != reason {
		t.Fatalf("expected conflict for %s, got %#v", reason, err)
	}
}

func weeklyWalletApplyResponse(t *testing.T, s *Service, token string, input WeeklyWalletApplyInput) *httptest.ResponseRecorder {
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
	request := httptest.NewRequest(http.MethodPost, origin+"/api/v1/pools/weekly-wallet/apply", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", origin)
	request.AddCookie(&http.Cookie{Name: "sub_pool_dev_session", Value: token})
	response := httptest.NewRecorder()
	(&PoolsHandler{Service: s, Boundary: boundary}).ServeHTTP(response, request)
	return response
}

func TestWeeklyWalletRecommendationConnectionRevision(t *testing.T) {
	testWeeklyWalletSettlement(t, true, "0.2.24", true, false)
}

func TestWeeklyWalletCalibrationReclaimsWithoutIssuance(t *testing.T) {
	testWeeklyWalletSettlement(t, true, "0.2.23", false, true)
}

func testWeeklyWalletSettlement(t *testing.T, manual bool, version string, reviseConnection, calibrate bool) {
	s, db, token := setup(t)
	ctx := context.Background()
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(-12 * time.Hour)
	reset := start.Add(nativeWeek)
	var mu sync.Mutex
	point, percent := start.Add(time.Hour), 8
	balance, writes := 0, 0
	hideProof, blockAccount, hideBalance := false, false, false
	var preflightBlocker string
	frozen, concurrentDebit := 0, 0
	var ledger []map[string]any
	var walletReads, versionReads, upstreamCalls int
	var walletReadStarted, allowWalletRead chan struct{}
	var writeStarted, allowWrite, ledgerStarted, allowLedger chan struct{}
	var interruptDispatch context.CancelFunc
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
			size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
			total := len(items)
			if r.URL.Query().Get("start_date") != start.Format(weeklyDate) {
				items, total = items[:0], 0
			} else if r.URL.Query().Get("sort_order") == "desc" {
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
			row["frozen_balance"] = frozen
			if hideBalance {
				delete(row, "balance")
			} else {
				row["balance"] = balance
			}
			respond(w, row)
		case "/api/v1/admin/users/21/balance":
			var in struct {
				Balance   int    `json:"balance"`
				Operation string `json:"operation"`
				Notes     string `json:"notes"`
			}
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&in) != nil || in.Notes == "" ||
				in.Notes != r.Header.Get("Idempotency-Key") || in.Balance <= 0 {
				t.Error("missing atomic adjustment identity")
				http.Error(w, "bad", 400)
				return
			}
			delta := in.Balance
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
			ledger = append([]map[string]any{{"id": writes, "notes": in.Notes, "type": "admin_balance", "status": "used", "used_by": 21, "value": delta}}, ledger...)
			if interruptDispatch != nil {
				interruptDispatch()
				interruptDispatch = nil
				<-r.Context().Done()
				return
			}
			// The operation succeeds even though its transport acknowledgement is lost.
			if hideProof {
				http.Error(w, "ack lost", 502)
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
	if calibrate {
		mu.Lock()
		balance = 50
		point, percent = start.Add(time.Minute), 0
		mu.Unlock()
		collectObservation(t, s, db, token, c, a)
		setTestWriteGrant(t, s, token, writeWallet, true)
		if ok, err := s.processScheduledWallet(ctx); err != nil || !ok {
			t.Fatal("failed to sample the wallet", err)
		}
		preview, err := s.PreviewWeeklyWalletCalibration(ctx, token, pool.PoolID, "", 25)
		if err != nil || len(preview.Rows) != 1 || preview.Rows[0].Reclaim == nil || *preview.Rows[0].Reclaim != "50" || preview.Rows[0].ReadAt == nil {
			t.Fatalf("unexpected preview: %+v %v", preview, err)
		}
		quote, err := recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || quote.State != "reclaim_ready" || quote.Proposal == nil || quote.Proposal.Basis == nil ||
			quote.Proposal.ReclaimConfirmation == "" || quote.Proposal.Delta != "-50" {
			t.Fatalf("unexpected reclaim suggestion: %+v %v", quote, err)
		}
		input := WeeklyWalletApplyInput{PoolID: pool.PoolID, ParticipantID: member.ID, Basis: *quote.Proposal.Basis, ReclaimConfirmation: "incorrect"}
		_, err = s.ApplyWeeklyWallet(ctx, token, input)
		requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")
		mu.Lock()
		balance = 52
		mu.Unlock()
		input.ReclaimConfirmation = quote.Proposal.ReclaimConfirmation
		applied, err := s.ApplyWeeklyWallet(ctx, token, input)
		if err != nil || applied.State != "applied" || applied.ApplicationID == nil ||
			applied.Issuance.Delta != "-50" || applied.Issuance.Target != "2" {
			t.Fatalf("manual recovery was not capped and confirmed: %+v %v", applied, err)
		}
		mu.Lock()
		if balance != 2 || writes != 1 {
			t.Error("manual recovery changed more than the confirmed amount", balance, writes)
		}
		balance = 50
		mu.Unlock()
		_, err = s.ApplyWeeklyWallet(ctx, token, input)
		requireWeeklyIssuanceBlock(t, err, "BASIS_CHANGED")

		quote, err = recomputeWeeklyWalletForTest(t, s, ctx, token, member.ID)
		if err != nil || quote.Proposal == nil || quote.Proposal.Basis == nil || quote.Proposal.Delta != "-50" {
			t.Fatalf("unexpected second quote: %+v %v", quote, err)
		}
		mu.Lock()
		balance, frozen, concurrentDebit = 50, 20, 5
		mu.Unlock()
		input.Basis, input.ReclaimConfirmation = *quote.Proposal.Basis, quote.Proposal.ReclaimConfirmation
		applied, err = s.ApplyWeeklyWallet(ctx, token, input)
		if err != nil || applied.State != "applied" || applied.ApplicationID == nil ||
			applied.Issuance.Delta != "-30" || applied.Issuance.Target != "0" {
			t.Fatalf("manual recovery ignored the lower live balance: %+v %v", applied, err)
		}
		receipt, err := s.GetWalletApplication(ctx, token, *applied.ApplicationID)
		if err != nil || receipt.Details == nil || receipt.Details.NativeAdjustment == nil {
			t.Fatalf("missing wallet receipt: %+v %v", receipt, err)
		}
		actual := receipt.Details.NativeAdjustment
		if actual.BalanceAfter == nil || *actual.BalanceAfter != "15" ||
			actual.WeeklyAvailableAfter == nil || *actual.WeeklyAvailableAfter != "-5" {
			t.Fatalf("receipt lost the concurrent spend: %+v", actual)
		}

		mu.Lock()
		balance, frozen, preflightBlocker = 100, 0, "AFFILIATE_REBATE_ACTIVE"
		mu.Unlock()
		firstCapacity = &map[string]string{a.ID: "100"}
		configure(true, false)
		if _, err = s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := status(); len(got.Issuances) != 3 || got.Issuances[0].Phase != "advance" ||
			got.Issuances[0].State != "applied" || got.Issuances[0].Issuance.Delta != "-80" ||
			got.Issuances[0].Issuance.Target != "20" {
			t.Fatalf("advance and reclaim did not dispatch as one debit: %+v", got.Issuances)
		}

		for i, used := range []int{8, 16, 24} {
			mu.Lock()
			point, percent = start.Add(time.Duration(i+1)*time.Hour), used
			mu.Unlock()
			collectObservation(t, s, db, token, c, a)
			for range 4 {
				collectWeeklyTestRound(t, s, ctx, "")
			}
		}
		configure(true, true)
		if _, err = s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := status(); len(got.Issuances) != 4 || got.Issuances[0].Phase != "settlement" ||
			got.Issuances[0].State != "applied" || got.Issuances[0].Issuance.Delta != "-2" ||
			got.Issuances[0].Issuance.Target != "18" || got.Issuances[0].Issuance.Reclaim == nil ||
			len(got.Issuances[0].Issuance.Reclaim.Cycles) != 1 || got.Issuances[0].Issuance.Reclaim.Cycles[0].Spent != "12" {
			t.Fatalf("settlement lost spend from the beginning of the cycle: %+v", got.Issuances)
		}
		configure(false, false)
		otherAccount := passiveManaged(t, s, token, c, 9)
		collectObservation(t, s, db, token, c, otherAccount)
		otherInput := poolInput(c, []ManagedAccount{otherAccount}, []Participant{member}, []string{share})
		otherInput.Name = "Other wallet pool"
		otherPool := savePool(t, s, token, PoolUpdate{PoolInput: otherInput})
		exec(t, db, `UPDATE pools SET weekly_wallet=weekly_wallet-'calibrate_balance' WHERE id=$1`, otherPool.PoolID)
		mu.Lock()
		if balance != 18 || writes != 4 {
			t.Errorf("wallet after advance and settlement: balance=%d writes=%d", balance, writes)
		}
		balance = 50
		mu.Unlock()
		s.clock = func() time.Time { return reset.Add(time.Minute) }
		assertNoRecovery := func(reason string) {
			t.Helper()
			if _, err := s.processWeeklyWallet(ctx, ""); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if balance != 50 || writes != 4 {
				t.Errorf("unexpected adjustment with %s: balance=%d writes=%d", reason, balance, writes)
			}
		}
		assertNoRecovery("calibration disabled in another active pool")
		otherStatus, err := s.GetWeeklyWallet(ctx, token, otherPool.PoolID)
		if err != nil || otherStatus.CalibrateBalance {
			t.Fatalf("existing pool was enabled by default: %+v %v", otherStatus, err)
		}
		calibrateBalance := true
		_, err = s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{
			ID: otherPool.PoolID, Revision: otherStatus.Revision, PoolRevision: otherStatus.PoolRevision, CalibrateBalance: &calibrateBalance,
		})
		if err != nil {
			t.Fatal(err)
		}
		setTestWriteGrant(t, s, token, writeWallet, false)
		assertNoRecovery("wallet grant revoked")
		setTestWriteGrant(t, s, token, writeWallet, true)
		if _, err = s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := status(); len(got.Issuances) != 5 || got.Issuances[0].State != "applied" || got.Issuances[0].Issuance.Delta != "-50" {
			t.Fatalf("automatic expiry collection did not confirm: %+v", got)
		}
		mu.Lock()
		balance = 10
		mu.Unlock()
		if _, err = s.processWeeklyWallet(ctx, ""); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		if balance != 10 || writes != 5 {
			t.Error("a processed expiry was applied twice", balance, writes)
		}
		mu.Unlock()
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
		legacy := `UPDATE pools SET weekly_wallet=weekly_wallet-'source_continuity' WHERE id=$1`
		exec(t, db, legacy, pool.PoolID)
		before := status()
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
		upgrade := func() {
			t.Helper()
			exec(t, db, `ALTER TABLE auth_users DROP COLUMN background_min_revision;
				DELETE FROM schema_migrations WHERE name='migrations/040_background_authority.sql'`)
			if err := database.Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
		}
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
		exec(t, db, `UPDATE auth_users SET revision=revision+1 WHERE username='admin'`)
		upgrade()
		assertPaused()
		configure(true, false)
		upgrade()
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
		go func() { done <- s.runWeeklyWallet(ctx, pool.PoolID, member.ID) }()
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
		go func() { done <- s.runWeeklyWallet(ctx, pool.PoolID, member.ID) }()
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
		observePoolWait(t, db, "%UPDATE auth_users SET must_change_password=true%")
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
	if reviseConnection {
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
				response := weeklyWalletApplyResponse(t, s, token, request)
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
		err := s.runWeeklyWallet(dispatch, pool.PoolID, member.ID)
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
		t.Fatal("uncertain or inexact native settlement", now)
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
