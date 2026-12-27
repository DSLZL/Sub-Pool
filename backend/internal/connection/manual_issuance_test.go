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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/fakesub2api"
)

func TestManualIssuanceAmounts(t *testing.T) {
	for _, tc := range []struct {
		dist string
		want [3]int64
	}{
		{"each", [3]int64{10000, 10000, 10000}},
		{"weighted", [3]int64{6000, 3000, 1000}},
		{"equal", [3]int64{3334, 3333, 3333}},
		{"individual", [3]int64{100, 200, 300}},
	} {
		in := ManualIssuanceInput{manualTerms: manualTerms{Distribution: tc.dist, Split: "single", Source: "amount"}, Amount: "100", Pools: []manualPool{{PoolMemberInput: PoolMemberInput{ID: "p"}}}}
		selected := map[string]*manualSelection{}
		for i, id := range []string{"c", "a", "b"} {
			in.Members = append(in.Members, manualMember{manualAmount: manualAmount{id, []string{"3", "1", "2"}[i]}})
			selected[id] = &manualSelection{Targets: []manualTarget{{weeklyWalletAccountKey: weeklyWalletAccountKey{"p", "a"}, Units: []int64{10, 60, 30}[i] * 1000000}}}
		}
		if err := in.allocate(selected); err != nil {
			t.Fatal(err)
		}
		for i, id := range []string{"a", "b", "c"} {
			if got := selected[id].Targets[0].Cents; got != tc.want[i] {
				t.Fatalf("%s %s: %d", tc.dist, id, got)
			}
		}
	}
	if _, err := distributeManualCents(10, map[string]int64{"a": 0}); !errors.Is(err, auth.ErrInput) {
		t.Fatal("zero weights accepted")
	}
	in := ManualIssuanceInput{manualTerms: manualTerms{Source: "amount", Distribution: "each", Split: "weighted"}, Amount: "100", Members: []manualMember{{manualAmount: manualAmount{ID: "m"}}}}
	parts := []manualTarget{{weeklyWalletAccountKey: weeklyWalletAccountKey{"p", "a"}, Units: 60}, {weeklyWalletAccountKey: weeklyWalletAccountKey{"p", "b"}, Units: 60}, {weeklyWalletAccountKey: weeklyWalletAccountKey{"q", "c"}, Units: 40}}
	selected := map[string]*manualSelection{"m": {Targets: parts}}
	if err := in.allocate(selected); err != nil || parts[0].Cents != 3000 || parts[1].Cents != 3000 || parts[2].Cents != 4000 {
		t.Fatal("pool weights counted twice", parts, err)
	}
	in.Split = "custom"
	in.Members[0].Splits = []manualAmount{{"p", "80"}, {"q", "21"}}
	if in.allocate(selected) == nil {
		t.Fatal("over-allocation accepted")
	}
	in.Members[0].Splits[1].Amount = "20"
	if err := in.allocate(selected); err != nil || parts[2].Cents != 2000 {
		t.Fatal("custom split", parts, err)
	}
}

func TestManualIssuanceWallet(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	h, event := fakesub2api.NewBrowserSmoke(time.Now(), "0.2.23")
	if _, err := event(fakesub2api.BrowserEvent{Kind: "reset_weekly_data"}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	defer server.Close()
	c := save(t, s, token, server.URL)
	a := passiveManaged(t, s, token, c, 1)
	m := createParticipant(t, s, token, c, 21, "Manual member")
	p := savePool(t, s, token, PoolUpdate{PoolInput: poolInput(c, []ManagedAccount{a}, []Participant{m}, []string{"100"})})
	setTestWriteGrant(t, s, token, writeWallet, true)
	no := false
	if _, err := s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{ID: p.PoolID, PoolRevision: p.Revision, Revision: "1", Enabled: true, AutoAllocate: true, CalibrateBalance: &no}); err != nil {
		t.Fatal(err)
	}
	policy, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	policy.Enabled, policy.UsageEnabled = true, true
	if _, err = s.UpdateMonitoringConfig(ctx, token, policy); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err = event(fakesub2api.BrowserEvent{Kind: "observe", At: now.Add(-time.Second), ResetAt: now.Add(24 * time.Hour), UsedPercent: 8}); err != nil {
		t.Fatal(err)
	}
	collectObservation(t, s, db, token, c, a)
	in := ManualIssuanceInput{manualTerms: manualTerms{Mode: "advance", Source: "amount", Distribution: "each", Split: "single", Note: "admin note"},
		Amount: "20", Pools: []manualPool{{PoolMemberInput{p.PoolID, p.Revision}, []string{a.ID}}}, Members: []manualMember{{manualAmount: manualAmount{ID: m.ID}}}}
	if _, err = s.PlanManualIssuance(ctx, "", in); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatal("anonymous plan", err)
	}
	preview := func(mode string) ManualIssuanceItem {
		t.Helper()
		in.Mode = mode
		batch, err := s.PlanManualIssuance(ctx, token, in)
		if err != nil || len(batch.Items) != 1 {
			t.Fatal("plan", err)
		}
		row, err := s.PreviewManualIssuance(ctx, token, ManualPreviewInput{RequestID: batch.Items[0].RequestID})
		if err != nil {
			t.Fatal("preview", mode, err)
		}
		return row
	}
	apply := func(row ManualIssuanceItem, want string) ManualIssuanceItem {
		t.Helper()
		if row.State != "ready" || row.Issuance == nil || row.Issuance.nativeDelta() != want {
			t.Fatalf("preview %s want %s: %+v", row.Mode, want, row)
		}
		confirm := ManualConfirmInput{RequestID: row.RequestID, Basis: row.Basis}
		out, err := s.ApplyManualIssuance(ctx, token, confirm)
		if err != nil || out.State != "applied" || out.IssuanceID == "" {
			t.Fatalf("apply %s: %+v %v", row.Mode, out, err)
		}
		again, err := s.ApplyManualIssuance(ctx, token, confirm)
		if err != nil || again.ApplicationID != out.ApplicationID || again.State != "applied" {
			t.Fatal("replayed", again, err)
		}
		if _, err = s.PreviewManualIssuance(ctx, token, ManualPreviewInput{RequestID: row.RequestID, Retry: true}); !errors.Is(err, auth.ErrConflict) {
			t.Fatal("retried success", err)
		}
		return out
	}
	if r := preview("fixed"); r.Reason != "USAGE_UNAVAILABLE" {
		t.Fatal("settlement bypassed usage", r)
	}
	in.Source, in.Amount, in.Distribution, in.Split = "previous", "", "basis", "basis"
	if r := preview("advance"); r.Reason != "NO_PREVIOUS_FORMAL" {
		t.Fatal("invented prior week", r)
	}
	in.Source = "reference"
	if r := preview("advance"); r.Reason != "REFERENCE_UNAVAILABLE" {
		t.Fatal("invented reference", r)
	}
	in.Source, in.Amount, in.Distribution, in.Split = "amount", "20", "each", "single"
	revoked := preview("advance")
	setTestWriteGrant(t, s, token, writeWallet, false)
	if r, err := s.ApplyManualIssuance(ctx, token, ManualConfirmInput{RequestID: revoked.RequestID, Basis: revoked.Basis}); err != nil || r.State != "not_dispatched" {
		t.Fatal("revoked grant", r, err)
	}
	setTestWriteGrant(t, s, token, writeWallet, true)
	exec(t, db, `UPDATE managed_accounts SET identity_state='unverified' WHERE id=$1`, a.ID)
	if r := preview("advance"); r.State != "blocked" {
		t.Fatal("unverified identity", r)
	}
	exec(t, db, `UPDATE managed_accounts SET identity_state='verified' WHERE id=$1`, a.ID)
	advance := preview("advance")
	if !advance.UsagePending || len(advance.Lines) != 1 || advance.Lines[0].Previous != nil {
		t.Fatal("wrong first cycle", advance)
	}
	stale := preview("advance")
	applied := apply(advance, "20")
	result, err := s.ApplyManualIssuance(ctx, token, ManualConfirmInput{RequestID: stale.RequestID, Basis: stale.Basis})
	if err != nil || result.State != "not_dispatched" {
		t.Fatalf("stale quote %+v %v", result, err)
	}
	batch, err := s.GetManualIssuance(ctx, token, idInput{ID: advance.BatchID})
	if err != nil || len(batch.Items) != 1 || batch.Items[0].ApplicationID != applied.ApplicationID || batch.Items[0].Note != "admin note" {
		t.Fatal("batch", batch, err)
	}
	for range 12 {
		collectUsageTestRound(t, s, ctx)
	}
	in.Amount = "80"
	apply(preview("fixed"), "60")
	if r := preview("fixed"); r.Reason != "ALREADY_SETTLED" {
		t.Fatal("duplicate settlement", r)
	}
	in.Amount = "20"
	for _, mode := range []string{"week_extra", "raise", "permanent"} {
		apply(preview(mode), "20")
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	book, err := readWeeklyIssuanceBook(ctx, tx, m)
	if err != nil || len(book) != 5 || book.formalGross(&book[1]).RatString() != "100" || selectedCredit(book[4], m.Binding.ID) {
		t.Fatal("unsupported week change", book, err)
	}
}

func TestManualIssuanceModes(t *testing.T) {
	end := time.Now().UTC()
	cycle := weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{"a", "b"}, Start: end.Add(-nativeWeek), End: end}
	position := func(mode, amount string) weeklyIssuancePosition {
		item := weeklyIssuanceContribution{weeklyWalletCycle: cycle, Phase: "advance", ManualMode: mode, Gross: amount, Amount: amount, Debt: "0", bindingID: "1"}
		if mode == "fixed" {
			item.Phase = "settlement"
		}
		return weeklyIssuancePosition{weeklyIssuanceContribution: item, origin: "issuance:1:0", confirmedAt: &end, ledgerID: "1"}
	}
	for mode, want := range map[string]string{"advance": "70", "gift": "100"} {
		book := weeklyIssuanceBook{position(mode, "30")}
		plan := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{{weeklyWalletCycle: cycle, Phase: "settlement", Gross: "100", bindingID: "1"}}}
		if issues := book.apply(&plan); len(issues) != 0 || plan.Amount != want {
			t.Fatal(mode, plan, issues)
		}
	}
	for mode, want := range map[string]string{"week_extra": "50", "raise": "60", "permanent": "50"} {
		book := weeklyIssuanceBook{position("fixed", "100"), position(mode, "20")}
		if half := new(big.Rat).Quo(book.formalGross(&book[0]), big.NewRat(2, 1)); usageDecimal(half) != want {
			t.Fatal(mode, half)
		}
		if selectedCredit(book[1], "1") != (mode != "permanent") {
			t.Fatal("credit protection", mode)
		}
	}
}

func TestManualIssuanceRequiresAdminSession(t *testing.T) {
	s, _, token := setup(t)
	ctx := context.Background()
	_, err := s.auth.CreateUser(ctx, token, auth.UserCreate{Username: "manual-reader", Password: "ReaderPassword123", Enabled: true,
		Grants: auth.Grants{Features: []string{}, AccountIDs: []string{}, ParticipantIDs: []string{}}})
	if err != nil {
		t.Fatal(err)
	}
	_, reader, err := s.auth.Login(ctx, "manual-reader", "ReaderPassword123", netip.MustParseAddr("127.0.0.2"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.GetManualIssuance(ctx, reader, idInput{}); !errors.Is(err, auth.ErrForbidden) {
		t.Fatal(err)
	}
	key, err := s.auth.IssueAPIKey(ctx, token, "manual test", "management")
	if err != nil {
		t.Fatal(err)
	}
	boundary, err := auth.NewHandler(s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	h := &PoolsHandler{Service: s, Boundary: boundary}
	for _, action := range []string{"sources", "plan", "preview", "apply", "get"} {
		body, _ := json.Marshal(map[string]string{"id": ""})
		resp := serveJSON(t, h, http.MethodPost, "http://127.0.0.1:3000/api/v1/pools/manual-issuance/"+action, string(body), jsonTestOptions{authorization: "Bearer " + key.Secret, remoteAddr: "127.0.0.1:5000"})
		if resp.Code != 403 {
			t.Fatal("machine endpoint", action, resp.Code)
		}
	}
}

func TestManualIssuancePartialBatch(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	base, _ := fakesub2api.NewBrowserSmoke(time.Now(), "0.2.23")
	var mu sync.Mutex
	var writes [10]int
	var notes [10]string
	var changed, replaced bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, "/api/v1/admin/users/")
		if !ok {
			base.ServeHTTP(w, r)
			return
		}
		user, action, _ := strings.Cut(path, "/")
		id, _ := strconv.Atoi(user)
		i := id - 21
		if i < 0 || i >= 10 {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch action {
		case "balance":
			var body struct {
				Notes string `json:"notes"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Notes == "" {
				t.Error("missing request reference")
			}
			writes[i]++
			notes[i] = body.Notes
			if i == 9 {
				http.Error(w, "connection lost", 502)
				return
			}
			respond(w, map[string]int{"id": id})
		case "balance-history":
			list := []map[string]any{}
			if notes[i] != "" && i != 9 {
				list = append(list, map[string]any{"id": id, "used_by": id, "value": 10, "type": "admin_balance", "status": "used", "notes": notes[i]})
			}
			respond(w, map[string]any{"items": list, "page": 1, "page_size": 100, "total": len(list)})
		default:
			row := nativeUserRow(id)
			if replaced && i == 0 {
				row["created_at"] = "2025-01-01T00:00:00Z"
			}
			row["balance"], row["frozen_balance"] = 10*writes[i], 0
			if i == 8 && changed {
				row["balance"] = 1 + 10*writes[i]
			}
			respond(w, row)
		}
	}))
	defer server.Close()
	c := save(t, s, token, server.URL)
	a := passiveManaged(t, s, token, c, 1)
	in := ManualIssuanceInput{manualTerms: manualTerms{Mode: "advance", Source: "amount", Distribution: "equal", Split: "single", Note: "ten"}, Amount: "100"}
	var members []Participant
	var shares []string
	for i := range 10 {
		m := createParticipant(t, s, token, c, 21+i, "Batch "+strconv.Itoa(i))
		members = append(members, m)
		shares = append(shares, "10")
		in.Members = append(in.Members, manualMember{manualAmount: manualAmount{ID: m.ID}})
	}
	p := savePool(t, s, token, PoolUpdate{PoolInput: poolInput(c, []ManagedAccount{a}, members, shares)})
	in.Pools = []manualPool{{PoolMemberInput{p.PoolID, p.Revision}, []string{a.ID}}}
	setTestWriteGrant(t, s, token, writeWallet, true)
	cfg, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Enabled = true
	if _, err = s.UpdateMonitoringConfig(ctx, token, cfg); err != nil {
		t.Fatal(err)
	}
	collectObservation(t, s, db, token, c, a)
	batch, err := s.PlanManualIssuance(ctx, token, in)
	if err != nil || len(batch.Items) != 10 {
		t.Fatal("batch", err)
	}
	mu.Lock()
	replaced = true
	mu.Unlock()
	firstOnly := in
	firstOnly.Members = in.Members[:1]
	probe, err := s.PlanManualIssuance(ctx, token, firstOnly)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := s.PreviewManualIssuance(ctx, token, ManualPreviewInput{RequestID: probe.Items[0].RequestID}); err != nil || r.State != "blocked" {
		t.Fatal("replaced wallet", r, err)
	}
	mu.Lock()
	replaced = false
	mu.Unlock()
	for i, item := range batch.Items {
		row, err := s.PreviewManualIssuance(ctx, token, ManualPreviewInput{RequestID: item.RequestID})
		if err != nil || row.State != "ready" || row.Issuance.Amount != "10" {
			t.Fatal(i, row.State, row.Reason, err)
		}
		batch.Items[i] = row
	}
	mu.Lock()
	changed = true
	mu.Unlock()
	for i, row := range batch.Items {
		result, err := s.ApplyManualIssuance(ctx, token, ManualConfirmInput{RequestID: row.RequestID, Basis: row.Basis})
		want := "applied"
		if i == 8 {
			want = "not_dispatched"
		} else if i == 9 {
			want = "unknown"
		}
		if err != nil || result.State != want {
			t.Fatal(i, result.State, result.Reason, err)
		}
	}
	restarted, err := New(db, s.auth, bytes.Repeat([]byte{7}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := restarted.GetManualIssuance(ctx, token, idInput{ID: batch.ID})
	if err != nil || len(restored.Items) != 10 {
		t.Fatal("reload", err)
	}
	for _, item := range restored.Items {
		retry, err := restarted.PreviewManualIssuance(ctx, token, ManualPreviewInput{RequestID: item.RequestID, Retry: true})
		if item.State != "not_dispatched" {
			if !errors.Is(err, auth.ErrConflict) {
				t.Fatal("unsafe retry", item, err)
			}
			replay, err := restarted.ApplyManualIssuance(ctx, token, ManualConfirmInput{RequestID: item.RequestID, Basis: item.Basis})
			if err != nil || replay.ApplicationID != item.ApplicationID {
				t.Fatal("request not stable", err)
			}
			continue
		}
		if err != nil || retry.State != "ready" || retry.Replaces != item.RequestID {
			t.Fatal("re-preview", retry, err)
		}
		result, err := restarted.ApplyManualIssuance(ctx, token, ManualConfirmInput{RequestID: retry.RequestID, Basis: retry.Basis})
		if err != nil || result.State != "applied" {
			t.Fatal("retry", result, err)
		}
	}
	in.Members = in.Members[9:]
	next, err := s.PlanManualIssuance(ctx, token, in)
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := s.PreviewManualIssuance(ctx, token, ManualPreviewInput{RequestID: next.Items[0].RequestID})
	if err != nil || blocked.Reason != "PENDING_ADJUSTMENT" || blocked.ApplicationID == "" {
		t.Fatal("pending wallet", blocked, err)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, n := range writes {
		if n != 1 {
			t.Fatal(i, "was written", n, "times")
		}
	}
}

func TestManualIssuanceThenAutomatic(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{{"advance", "70"}, {"gift", "100"}, {"fixed", "0"}} {
		t.Run(tc.mode, func(t *testing.T) {
			s, db, token := setup(t)
			ctx := context.Background()
			h, event := fakesub2api.NewBrowserSmoke(time.Now(), "0.2.23")
			change := func(e fakesub2api.BrowserEvent) {
				if _, err := event(e); err != nil {
					t.Fatal(err)
				}
			}
			change(fakesub2api.BrowserEvent{Kind: "reset_weekly_data"})
			up := httptest.NewServer(h)
			defer up.Close()
			c := save(t, s, token, up.URL)
			a := passiveManaged(t, s, token, c, 1)
			m := createParticipant(t, s, token, c, 21, "Automatic member")
			p := savePool(t, s, token, PoolUpdate{PoolInput: poolInput(c, []ManagedAccount{a}, []Participant{m}, []string{"100"})})
			setTestWriteGrant(t, s, token, writeWallet, true)
			no := false
			if _, err := s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{ID: p.PoolID, PoolRevision: p.Revision, Revision: "1", AutoAllocate: true, CalibrateBalance: &no}); err != nil {
				t.Fatal(err)
			}
			cfg, err := s.GetMonitoringConfig(ctx, token)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Enabled, cfg.UsageEnabled, cfg.StaleAfterSeconds = true, true, 3*24*60*60
			if _, err = s.UpdateMonitoringConfig(ctx, token, cfg); err != nil {
				t.Fatal(err)
			}
			start := time.Now().UTC().Truncate(24 * time.Hour).Add(-12 * time.Hour)
			for i := range 3 {
				change(fakesub2api.BrowserEvent{Kind: "observe", At: start.Add(time.Duration(i+1) * time.Hour), ResetAt: start.Add(nativeWeek), UsedPercent: float64(10 * (i + 1)), ActualCost: "10", TotalCost: "10"})
				collectObservation(t, s, db, token, c, a)
				for range 4 {
					collectWeeklyTestRound(t, s, ctx, "")
				}
			}
			now := time.Now().UTC().Add(time.Second)
			s.clock = func() time.Time { return now }
			collectSettlementForTest(t, s, ctx, token, m.ID)
			if tc.mode == "advance" {
				exec(t, db, `INSERT INTO weekly_wallet_allocations(pool_id,account_id,participant_id,binding_id,period_end,phase,recorded_at,snapshot)
       VALUES($1,$2,$3,$4,$5,'settlement',$6,$7)`, p.PoolID, a.ID, m.ID, m.Binding.ID, start, start.Add(-time.Hour),
					weeklyWalletPlan{Gross: "30", Debt: "0", ContractID: p.ID, EstimateID: &p.ID})
			}
			in := ManualIssuanceInput{manualTerms: manualTerms{Mode: tc.mode, Source: "amount", Distribution: "each", Split: "single"}, Amount: "30",
				Pools: []manualPool{{PoolMemberInput{p.PoolID, p.Revision}, []string{a.ID}}}, Members: []manualMember{{manualAmount: manualAmount{ID: m.ID}}}}
			preview := func(input ManualIssuanceInput) ManualIssuanceItem {
				t.Helper()
				batch, err := s.PlanManualIssuance(ctx, token, input)
				if err != nil {
					t.Fatal(err)
				}
				r, err := s.PreviewManualIssuance(ctx, token, ManualPreviewInput{RequestID: batch.Items[0].RequestID})
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			if tc.mode == "advance" {
				in.Source, in.Amount, in.Distribution, in.Split = "reference", "", "basis", "basis"
				check := manualSourcesInput{Pools: in.Pools, Members: []string{m.ID}}
				if avail, err := s.manualIssuanceSources(ctx, token, check); err != nil || !avail.Reference || !avail.Previous {
					t.Fatal(avail, err)
				}
				quote := preview(in)
				if quote.State != "ready" || quote.Issuance.Amount != "100" || quote.Lines[0].ReferenceAt == nil {
					t.Fatal("reference", quote)
				}
				now = now.Add(72 * time.Hour)
				if avail, err := s.manualIssuanceSources(ctx, token, check); err != nil || avail.Reference || !avail.Previous {
					t.Fatal("stale", avail, err)
				}
				if stale := preview(in); stale.State != "blocked" || stale.Reason != "REFERENCE_UNAVAILABLE" {
					t.Fatal("stale reference", stale)
				}
				now = now.Add(-72 * time.Hour)
				in.Source = "previous"
			}
			quote := preview(in)
			if quote.State != "ready" || quote.Issuance.Amount != "30" {
				t.Fatal("manual preview", quote)
			}
			r, err := s.ApplyManualIssuance(ctx, token, ManualConfirmInput{RequestID: quote.RequestID, Basis: quote.Basis})
			if err != nil || r.State != "applied" {
				t.Fatal("manual apply", r, err)
			}
			next, err := s.applyWeeklyIssuance(ctx, p.PoolID, m.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "0" {
				if next.State != "not_due" {
					t.Fatal("fixed amount overwritten", next)
				}
			} else if next.Issuance == nil || next.Issuance.Amount != tc.want || next.State != "applied" {
				t.Fatal("automatic difference", next, tc.want)
			}
		})
	}
}
