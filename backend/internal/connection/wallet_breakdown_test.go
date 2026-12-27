package connection

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sub-pool/backend/internal/auth"
	"testing"
	"time"
)

func TestWalletBreakdownScope(t *testing.T) {
	f := newWalletFixture(t, false)
	ctx := context.Background()
	a := passiveManaged(t, f.s, f.token, f.c, 1)
	hidden := passiveManaged(t, f.s, f.token, f.c, 2)
	scope := func(account ManagedAccount, name string) string {
		in := poolInput(f.c, []ManagedAccount{account}, []Participant{f.p}, []string{"100"})
		in.Name = name
		return savePool(t, f.s, f.token, PoolUpdate{PoolInput: in}).PoolID
	}
	first, second := scope(a, "Visible"), scope(hidden, "SecretPool")
	at := time.Now().UTC()
	credit := func(pool, account, offset string) weeklyIssuanceContribution {
		return weeklyIssuanceContribution{weeklyWalletCycle: weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{pool, account}, Start: at, End: at.Add(nativeWeek)}, Name: "admin-only", Phase: "advance", Gross: offset, Amount: "0", Offsets: []weeklyIssuanceOffset{{Origin: "admin-note", Amount: offset}}}
	}
	exec(t, f.db, `INSERT INTO weekly_wallet_issuances(binding_id,recorded_at,basis,snapshot) VALUES($1,$2,repeat('a',64),$3)`, f.p.Binding.ID, at,
		weeklyIssuancePlan{Amount: "0", Contributions: []weeklyIssuanceContribution{credit(first, a.ID, "7"), credit(second, hidden.ID, "87654.32")}})
	q := breakdownQuery{ParticipantID: f.p.ID, Limit: 1}
	full, err := f.s.WalletBreakdown(ctx, f.token, q)
	if err != nil || len(full.Sources) != 2 || full.Total != 4 {
		t.Fatal(full, err)
	}
	login := func(name string, accounts, participants, features []string) string {
		user, err := f.s.auth.CreateUser(ctx, f.token, auth.UserCreate{Username: name, Password: "ReaderPassword123", Enabled: true, Grants: auth.Grants{Features: features, AccountIDs: accounts, ParticipantIDs: participants}})
		if err != nil {
			t.Fatal(err)
		}
		_, token, err := f.s.auth.Login(ctx, user.Username, "ReaderPassword123", netip.MustParseAddr("198.51.100.7"))
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	features := []string{"balances", "accounts"}
	token := login("visible-wallet", []string{a.ID}, []string{f.p.ID}, features)
	boundary, err := auth.NewHandler(f.s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	h := &WalletsHandler{Service: f.s, Boundary: boundary}
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: token}}
	seen := map[string]bool{}
	for i := range 2 {
		raw, _ := json.Marshal(q)
		w := serveJSON(t, h, http.MethodPost, opts.origin+"/api/v1/wallets/breakdown", string(raw), opts)
		var page walletBreakdown
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Sources) != 1 || page.Total != 2 || len(page.Changes) != 1 || page.Changes[0].Pool != first || seen[page.Changes[0].ID] || (page.Next == nil) != (i == 1) {
			t.Fatal(w.Code, w.Body.String())
		}
		for _, private := range []string{second, hidden.ID, "SecretPool", "87654.32", "admin-only", "admin-note", "upstream_user_id"} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("leaked", private)
			}
		}
		seen[page.Changes[0].ID] = true
		if page.Next != nil {
			q.After = *page.Next
		}
	}
	q.After = ""
	for _, empty := range []string{login("no-wallet-accounts", []string{}, []string{f.p.ID}, features), login("no-wallet-feature", []string{a.ID}, []string{f.p.ID}, []string{"balances"})} {
		page, err := f.s.WalletBreakdown(ctx, empty, q)
		if err != nil || len(page.Sources) != 0 || page.Total != 0 || page.Next != nil {
			t.Fatal(page, err)
		}
	}
	if _, err = f.s.WalletBreakdown(ctx, login("no-member", []string{a.ID}, []string{}, features), q); !errors.Is(err, auth.ErrNotFound) {
		t.Fatal("participant scope", err)
	}
}
