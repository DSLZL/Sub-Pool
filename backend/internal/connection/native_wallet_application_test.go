package connection

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
)

func TestNativeWalletAdjustmentReconcilesWithoutRepeatingPost(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	var mu sync.Mutex
	var requests int
	var ledgerShown bool
	var searchCase string
	ledgerID := 7
	balance, ledgerValue, marker := json.Number("0"), json.Number("0"), ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		const user = "/api/v1/admin/users/21"
		if r.Header.Get("Authorization") != "Bearer wallet-native-test" || r.Header.Get("Cookie") != "" {
			t.Error("native credential or destination boundary changed")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/auth/me":
			respond(w, map[string]any{"role": "admin", "run_mode": "standard"})
		case r.Method == http.MethodGet && r.URL.Path == user:
			row := nativeUserRow(21)
			row["balance"], row["frozen_balance"] = balance, 0
			respond(w, row)
		case r.Method == http.MethodPost && r.URL.Path == user+"/balance":
			var in struct {
				Balance   json.Number
				Operation string
				Notes     string
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Notes == "" || in.Notes != r.Header.Get("Idempotency-Key") {
				t.Error("unexpected original Sub2API adjustment request")
			}
			requests++
			marker = in.Notes
			if requests == 1 {
				if in.Balance != "0.25" || in.Operation != "add" {
					t.Error("unexpected credit amount or operation", in.Balance, in.Operation)
				}
				balance, ledgerValue = "0.25", in.Balance
				http.Error(w, "upstream reply lost", http.StatusBadGateway)
				return
			}
			if requests != 2 || in.Balance != "0.10" || in.Operation != "subtract" {
				t.Error("unexpected debit dispatch", requests, in.Balance, in.Operation)
			}
			balance, ledgerValue, ledgerID = "0.273456781", "-0.10", 8
			respond(w, map[string]any{"balance": balance})
		case r.Method == http.MethodGet && r.URL.Path == user+"/balance-history":
			rows := []map[string]any{}
			if searchCase != "" {
				page := 1
				if r.URL.Query().Get("page") == "2" {
					page = 2
				}
				if page == 1 {
					for i := range 100 {
						tag := "other"
						if i == 99 && searchCase == "conflict" {
							tag = marker
						}
						rows = append(rows, map[string]any{"id": 107 - i, "used_by": 21, "type": "admin_balance", "status": "used", "notes": tag, "value": ledgerValue})
					}
				} else {
					if searchCase == "pagination" {
						page = 1
					}
					rows = append(rows, map[string]any{"id": 7, "used_by": 21, "type": "admin_balance", "status": "used", "notes": marker, "value": ledgerValue})
				}
				respond(w, map[string]any{"items": rows, "total": 101, "page": page, "page_size": 100})
				return
			}
			if ledgerShown {
				rows = append(rows, map[string]any{"id": ledgerID, "used_by": 21, "type": "admin_balance", "status": "used", "notes": marker, "value": ledgerValue})
			}
			respond(w, map[string]any{"items": rows, "total": len(rows), "page": 1, "page_size": 100})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	initial := save(t, s, token, server.URL)
	saved, err := s.Save(ctx, token, SaveInput{Revision: initial.Revision, BaseURL: server.URL, CredentialAction: "replace", Credential: "Bearer wallet-native-test"})
	if err != nil {
		t.Fatal(err)
	}
	c := saved.Configuration
	p := createParticipant(t, s, token, c, 21, "Native test user")
	archived := seedArchivedWalletApplication(t, db, p)
	read, err := s.RefreshWallet(ctx, token, walletExpected(p, c, "0"))
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.GetWallet(ctx, token, p.ID)
	if err != nil || view.LatestRead == nil || view.LatestRead.ID != read.ID || view.LatestRecommendation != nil {
		t.Fatal("native read lost its head or produced a legacy recommendation", view, err)
	}
	input := WalletApplicationInput{WalletExpected: walletExpected(p, c, read.ID), RequestID: "AAAAAAAAAAAAAAAAAAAAAQ",
		RecommendationID: "0", NativeDelta: "0.25"}
	stale := input
	stale.LatestID = "0"
	if _, err = s.RequestWalletApplication(ctx, token, stale); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("native request accepted a stale wallet read", err)
	}
	blocked := input
	blocked.RequestID = "BBBBBBBBBBBBBBBBBBBBBA"
	denied, err := s.RequestWalletApplication(ctx, token, blocked)
	if err != nil || denied.DispatchState != "not_dispatched" || denied.Reason != writeGrantNeeded {
		t.Fatal("an ungranted native adjustment was eligible", denied, err)
	}
	setTestWriteGrant(t, s, token, writeWallet, true)
	legacyInput := input
	legacyInput.RequestID, legacyInput.NativeDelta = "CCCCCCCCCCCCCCCCCCCCCA", "0.12345678"
	if _, err = s.RequestWalletApplication(ctx, token, legacyInput); !errors.Is(err, auth.ErrInput) {
		t.Fatal("new wallet adjustment accepted more than two decimal places", err)
	}
	repeatDenied, err := s.RequestWalletApplication(ctx, token, blocked)
	if err != nil || repeatDenied.ID != denied.ID || repeatDenied.DispatchState != "not_dispatched" || repeatDenied.Details.EvaluatedBasisHash != denied.Details.EvaluatedBasisHash {
		t.Fatal("grant reactivated a denied request", repeatDenied, err)
	}
	out, err := s.RequestWalletApplication(ctx, token, input)
	if err != nil || out.State != "unknown" || out.Details.NativeAdjustment.LedgerID != "" {
		t.Fatal("lost reply must remain unknown", out, err)
	}
	basisHash := out.Details.EvaluatedBasisHash
	decoded, err := hex.DecodeString(basisHash)
	if err != nil || len(decoded) != sha256.Size || basisHash != denied.Details.EvaluatedBasisHash {
		t.Fatal("the same wallet and amount must have the same basis across request keys", basisHash, err)
	}
	repeat, err := s.RequestWalletApplication(ctx, token, input)
	if err != nil || repeat.ID != out.ID || repeat.State != "unknown" || repeat.Details.EvaluatedBasisHash != basisHash {
		t.Fatal("same key did not read back the unknown adjustment", repeat, err)
	}
	another := input
	another.RequestID = "AAAAAAAAAAAAAAAAAAAAAA"
	if _, err = s.RequestWalletApplication(ctx, token, another); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("an unresolved adjustment accepted a new request", err)
	}
	mu.Lock()
	ledgerShown = true
	mu.Unlock()
	setTestWriteGrant(t, s, token, writeWallet, false)
	if _, err = s.ReconcileWalletApplication(ctx, "", out.ID); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatal("native reconciliation accepted an unauthenticated request", err)
	}
	reader, err := s.auth.CreateUser(ctx, token, auth.UserCreate{
		Username: "wallet-reader", Password: "WalletReader123", Enabled: true,
		Grants: auth.Grants{Features: []string{"balances"}, AccountIDs: []string{}, ParticipantIDs: []string{p.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, readerToken, err := s.auth.Login(ctx, reader.Username, "WalletReader123", netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReconcileWalletApplication(ctx, readerToken, out.ID); !errors.Is(err, auth.ErrForbidden) {
		t.Fatal("wallet read permission authorized native reconciliation", err)
	}
	const origin = "http://127.0.0.1:3000"
	boundary, err := auth.NewHandler(s.auth, origin, true)
	if err != nil {
		t.Fatal(err)
	}
	h := &WalletApplicationsHandler{Service: s, Boundary: boundary}
	const reconcilePath = "/api/v1/wallet-applications/reconcile"
	body := `{"id":"` + out.ID + `"}`
	for _, mode := range []string{"read", "management"} {
		key, err := s.auth.IssueAPIKey(ctx, token, "reconciliation "+mode, mode)
		if err != nil {
			t.Fatal(err)
		}
		if response := machineCall(h, reconcilePath, body, key.Secret); response.Code != http.StatusForbidden {
			t.Fatal("machine key reached native reconciliation", mode, response.Code)
		}
	}
	for _, test := range []string{"pagination", "conflict"} {
		mu.Lock()
		searchCase = test
		mu.Unlock()
		result, err := s.ReconcileWalletApplication(ctx, token, out.ID)
		if err != nil || result.State != "unknown" || result.Details.NativeAdjustment.Search.Limit != test {
			t.Fatal(test, result, err)
		}
	}
	mu.Lock()
	searchCase = "last"
	mu.Unlock()
	response := serveJSON(t, h, http.MethodPost, origin+reconcilePath, body, jsonTestOptions{
		origin: origin, cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: token},
	})
	var reconciled WalletApplication
	err = json.Unmarshal(response.Body.Bytes(), &reconciled)
	if response.Code != http.StatusOK || err != nil || reconciled.State != "applied" || reconciled.Details.NativeAdjustment.LedgerID != "7" ||
		reconciled.Details.NativeAdjustment.BalanceAfter == nil || *reconciled.Details.NativeAdjustment.BalanceAfter != "0.25" || reconciled.Details.EvaluatedBasisHash != basisHash {
		t.Fatal("stock history and user read did not prove the exact request", reconciled, err)
	}
	mu.Lock()
	searchCase = ""
	mu.Unlock()
	if scan := reconciled.Details.NativeAdjustment.Search; scan == nil || scan.Pages != 2 || scan.Records != 101 || scan.LastID != "7" {
		t.Fatal(scan)
	}
	if again, err := s.ReconcileWalletApplication(ctx, token, out.ID); err != nil || again.State != "applied" || requests != 1 {
		t.Fatal("replayed", err)
	}
	another.NativeDelta = "-0.26"
	setTestWriteGrant(t, s, token, writeWallet, true)
	rejected, err := s.RequestWalletApplication(ctx, token, another)
	if err != nil || rejected.DispatchState != "not_dispatched" || rejected.Reason != "NATIVE_WALLET_INSUFFICIENT_BALANCE" || rejected.Details.EvaluatedBasisHash == basisHash {
		t.Fatal("insufficient debit must stop before dispatch", rejected, err)
	}

	// Seed a pre-upgrade uncertain request with its original idempotency digest.
	legacy := out
	details := *out.Details
	details.Input.WalletApplicationInput = legacyInput
	details.EvaluatedBasisHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	legacyBefore := "0.250000001"
	details.NativeAdjustment = &nativeWalletAdjustment{BalanceBefore: &legacyBefore}
	legacy.Details = &details
	legacyBody, err := json.Marshal(legacy.WalletApplicationSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	inputBody, err := json.Marshal(legacyInput)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(inputBody)
	err = db.QueryRow(ctx, `INSERT INTO wallet_application_requests(actor_id,request_id,request_digest,participant_id,binding_id,attempted_at,snapshot)
		VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id::text`, details.ActorID, legacyInput.RequestID, hex.EncodeToString(digest[:]), p.ID, p.Binding.ID,
		time.Now().UTC(), legacyBody).Scan(&legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := s.RequestWalletApplication(ctx, token, legacyInput)
	if err != nil || replayed.ID != legacy.ID || replayed.State != "unknown" || replayed.Details.EvaluatedBasisHash != details.EvaluatedBasisHash {
		t.Fatal("historical request did not retain idempotency", replayed, err)
	}
	mu.Lock()
	balance, ledgerValue, marker = "0.373456781", json.Number(legacyInput.NativeDelta), nativeWalletRequestKey(&legacy)
	mu.Unlock()
	proven, err := s.ReconcileWalletApplication(ctx, token, legacy.ID)
	if err != nil || proven.State != "applied" || proven.Details.Input.NativeDelta != legacyInput.NativeDelta ||
		proven.Details.NativeAdjustment.BalanceAfter == nil || *proven.Details.NativeAdjustment.BalanceAfter != "0.373456781" || proven.Details.EvaluatedBasisHash != details.EvaluatedBasisHash {
		t.Fatal("legacy wallet readback lost the recorded precision", proven, err)
	}
	mu.Lock()
	count := requests
	mu.Unlock()
	if count != 1 {
		t.Fatal("native adjustment was dispatched more than once", count)
	}
	latest, err := s.RefreshWallet(ctx, token, walletExpected(p, c, read.ID))
	if err != nil {
		t.Fatal(err)
	}
	debit := WalletApplicationInput{WalletExpected: walletExpected(p, c, latest.ID), RequestID: "DDDDDDDDDDDDDDDDDDDDDA",
		RecommendationID: "0", NativeDelta: "-0.10"}
	debited, err := s.RequestWalletApplication(ctx, token, debit)
	if err != nil || debited.State != "applied" || debited.DispatchState != "confirmed" {
		t.Fatal("native debit did not produce a confirmed receipt", debited, err)
	}
	adjustment := debited.Details.NativeAdjustment
	if adjustment.LedgerID != "8" || adjustment.BalanceBefore == nil || *adjustment.BalanceBefore != "0.373456781" ||
		adjustment.BalanceAfter == nil || *adjustment.BalanceAfter != "0.273456781" {
		t.Fatal("native debit receipt does not match its wallet and ledger", adjustment)
	}
	if replayed, err = s.RequestWalletApplication(ctx, token, debit); err != nil || replayed.ID != debited.ID || replayed.Details.EvaluatedBasisHash != debited.Details.EvaluatedBasisHash {
		t.Fatal("native debit retry did not retain its receipt", replayed, err)
	}
	if receipt, err := s.ReconcileWalletApplication(ctx, token, archived); err != nil || receipt.State != "unknown" || receipt.Unit != "simulated_wallet_usd" {
		t.Fatal("native adjustment changed the archived simulation", receipt, err)
	}
	var archivedResults int
	if err = db.QueryRow(ctx, `SELECT count(*) FROM wallet_application_results WHERE application_id=$1`, archived).Scan(&archivedResults); err != nil || archivedResults != 0 {
		t.Fatal("historical reconciliation wrote a new result", archivedResults, err)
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
	mode, since := "standard", time.Now().Add(-time.Minute)
	diagnostic := Diagnostic{RunMode: &mode, VersionSince: &since, Checks: []Check{
		{ID: "management_auth", State: "available"},
		{ID: "run_mode", State: "available"},
		unknown("wallet.write", "WRITE_NOT_PROBED"),
	}}
	if err = s.projectWriteCapabilities(ctx, tx, config, &diagnostic); err != nil {
		t.Fatal(err)
	}
	check := diagnostic.capability("wallet.write")
	if check.Reason != "VERIFIED_WRITE" || check.Evidence == nil || check.Evidence.UpstreamID != "21" {
		t.Fatal("diagnostics did not bind the native write to the verified user", check)
	}
	// A competing reader may take the next slot between preflight and final admission.
	release, err := s.EnableUpstreamLimits(ctx, db, "wallet-test", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	exec(t, db, `INSERT INTO upstream_request_budgets(origin,max_in_flight,requests_per_second,retry_at)
		VALUES($1,1,10,now()+interval '1 minute')`, server.URL)
	grant, reason, err := s.writeGrant(ctx, tx, config, writeWallet, false)
	if err != nil || reason != "" {
		t.Fatal(err, reason)
	}
	sent, err := s.dispatchNativeWalletAdjustment(tryUpstreamOnce(ctx), tx, config, "bearer", "wallet-native-test", grant, &debited, func() (bool, error) { return true, nil })
	if err != nil || sent || debited.Reason != "UPSTREAM_BUSY" || requests != 2 {
		t.Fatal("unexpected admission denial", sent, debited.Reason, requests, err)
	}
}
