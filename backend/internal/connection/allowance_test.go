package connection

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
)

func TestAllowanceAllocation(t *testing.T) {
	if allowanceAvailable(big.NewRat(1000, 1), big.NewRat(180, 1), big.NewRat(30, 1), 10) != 5000 {
		t.Fatal("reserve")
	}
	m := []allowanceDemand{{manualAmount{"a", "20"}, "10"}, {manualAmount{"b", "80"}, "50"}, {manualAmount{"c", "80"}, "40"}}
	shares := map[string]int64{"a": 60, "b": 30, "c": 10}
	requests := append([]allowanceDemand(nil), m...)
	for i := range requests {
		requests[i].Assigned = ""
	}
	for strategy, want := range map[string]map[string]int64{
		"share": {"a": 2000, "b": 6000, "c": 2000}, "arrival": {"a": 2000, "b": 8000, "c": 0},
		"demand": {"a": 1111, "b": 4445, "c": 4444}, "manual": {"a": 1000, "b": 5000, "c": 4000},
	} {
		input := requests
		if strategy == "manual" {
			input = m
		}
		got, err := allowanceSplit(strategy, 10000, input, shares)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal(strategy, got, err)
		}
	}
	shares["a"] = 0
	if _, err := allowanceSplit("share", 1, requests, shares); err == nil {
		t.Fatal("missing weight")
	}
	if _, err := allowanceSplit("manual", 9999, m, shares); err == nil {
		t.Fatal("overdrawn")
	}
	for _, tc := range []struct{ left, rate, budget, want int64 }{{0, 0, 3000, 2000}, {0, 7, 3000, 1400}, {2, 7, 3000, 1200}, {7, 7, 3000, 0}, {0, 90, 800, 800}, {0, 7, 0, 0}} {
		if got := allowanceRefill(2000, big.NewRat(tc.left, 1), big.NewRat(tc.rate, 1), tc.budget); got != tc.want {
			t.Fatal(tc, got)
		}
	}
}

func TestAllowanceRenewalPreservesDebit(t *testing.T) {
	now := time.Now()
	use := weeklyWalletUse{ID: "42", At: now, Cost: "7"}
	p := allowanceProof{cutoff: now, debits: map[string][]allowanceDebit{"earlier": {{"42", now, "5", "first"}}},
		credits: []allowanceCredit{{id: "next", round: "later", end: now.Add(time.Hour), remaining: big.NewRat(10, 1)}}}
	if err := p.apply([]weeklyWalletUse{use}, time.Minute); err != nil || len(p.debits["later"]) != 1 || p.debits["later"][0].Amount != "2" {
		t.Fatal(p.debits, err)
	}
}

func TestAllowanceNormalFirst(t *testing.T) {
	now := time.Now()
	p := allowanceProof{cutoff: now}
	for _, c := range []struct {
		id, round string
		n         int64
		end       time.Duration
	}{{"late", "b", 30, 2 * time.Hour}, {"normal", "", 20, 3 * time.Hour}, {"early", "a", 30, time.Hour}} {
		p.credits = append(p.credits, allowanceCredit{c.id, c.round, "1", now.Add(-time.Hour), now.Add(-time.Minute), now.Add(c.end), big.NewRat(c.n, 1)})
	}
	u := weeklyWalletUse{ID: "cost", At: now.Add(-time.Second), Cost: "25"}
	if err := p.apply([]weeklyWalletUse{u, u}, time.Minute); err != nil {
		t.Fatal(err)
	}
	r := allowanceRound{ID: "a", Input: allowanceInput{Source: "overdraft"}}
	l := allowanceLine{Issued: "30", Committed: "30", Used: "0", Recovered: "0"}
	for range 2 {
		if err := l.accountFor(&r, &p); err != nil || l.Used != "5" || l.Debt != "5" || len(l.Debits) != 1 || l.Debits[0].Operation != "early" || p.normal.Sign() != 0 || len(p.debits["b"]) != 0 {
			t.Fatal(l, err)
		}
	}
	if limit := p.protection("a"); limit.Protected != "30" || limit.Credits[0].Limit != "25" {
		t.Fatal(limit)
	}
	if l.held(now).Cmp(big.NewRat(25, 1)) != 0 || l.held(now.Add(-time.Minute)).Cmp(big.NewRat(30, 1)) != 0 {
		t.Fatal("held")
	}
}

func TestAllowanceResetBoundaries(t *testing.T) {
	start := time.Date(2026, 12, 27, 23, 0, 0, 0, time.UTC)
	until := start.Add(3 * time.Hour)
	r := allowanceRound{Input: allowanceInput{Mode: "both", Until: &until}, Lines: []allowanceLine{
		{weeklyWalletCycle: weeklyWalletCycle{End: start.Add(time.Hour)}, Issued: "20", Committed: "20", Used: "0", Recovered: "0"},
		{weeklyWalletCycle: weeklyWalletCycle{End: start.Add(2 * time.Hour)}, Issued: "20", Committed: "20", Used: "0", Recovered: "0"},
	}}
	for i := range r.Lines {
		l := &r.Lines[i]
		if r.expires(l, l.End.Add(-time.Second)) || !r.expires(l, l.End) {
			t.Fatal("wrong account deadline", i)
		}
		r.Input.CrossPeriod = true
		if r.expires(l, l.End) || !r.expires(l, until) || l.held(l.End).Cmp(big.NewRat(20, 1)) != 0 {
			t.Fatal("lost cross-period obligation")
		}
		r.Input.CrossPeriod = false
	}
}

func TestAllowancePoolReserve(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	ids := []string{"AAAAAAAAAAAAAAAAAAAAAA", "BBBBBBBBBBBBBBBBBBBBBA"}
	for _, key := range ids {
		exec(t, db, `INSERT INTO pools(id,name,enabled,created_at,saved_at) VALUES($1,$1,true,now(),now())`, key)
	}
	r, err := s.allowanceReserve(ctx, token, allowanceReserve{PoolMemberInput{ids[0], ""}, 0}, false)
	if err != nil || r.Percent != 10 || r.Revision != "1" {
		t.Fatal(r, err)
	}
	r.Percent = 25
	if _, err = s.allowanceReserve(ctx, "", r, true); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatal(err)
	}
	if x, err := s.allowanceReserve(ctx, token, r, true); err != nil || x.Percent != 25 || x.Revision != "2" {
		t.Fatal(x, err)
	}
	if _, err = s.allowanceReserve(ctx, token, r, true); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("stale", err)
	}
	r.ID = ids[1]
	if x, err := s.allowanceReserve(ctx, token, r, false); err != nil || x.Percent != 10 {
		t.Fatal(x, err)
	}
}
