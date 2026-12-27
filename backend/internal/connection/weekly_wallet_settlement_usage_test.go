package connection

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"sub-pool/backend/internal/fakesub2api"
)

func TestWeeklyWalletFormalSettlementParity(t *testing.T) {
	for _, tc := range []struct {
		name, gross, before, advance, after, offset, want string
	}{
		{"first settlement", "20", "6", "0", "0", "0", "14"},
		{"without advance", "100", "30", "0", "0", "0", "70"},
		{"after advance", "100", "0", "30", "10", "0", "70"},
		{"before advance", "100", "10", "30", "0", "0", "60"},
		{"both sides", "100", "20", "50", "10", "0", "30"},
		{"opening offset", "100", "0", "40", "0", "10", "50"},
	} {
		for _, path := range []string{"manual", "automatic"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				s, db, token := setup(t)
				ctx := context.Background()
				h, event := fakesub2api.NewBrowserSmoke(time.Now(), "0.2.23")
				change := func(e fakesub2api.BrowserEvent) {
					t.Helper()
					if _, err := event(e); err != nil {
						t.Fatal(err)
					}
				}
				change(fakesub2api.BrowserEvent{Kind: "reset_weekly_data"})
				up := httptest.NewServer(h)
				defer up.Close()
				c := save(t, s, token, up.URL)
				a := passiveManaged(t, s, token, c, 1)
				m := createParticipant(t, s, token, c, 21, "Weekly member")
				p := savePool(t, s, token, PoolUpdate{PoolInput: poolInput(c, []ManagedAccount{a}, []Participant{m}, []string{"100"})})
				setTestWriteGrant(t, s, token, writeWallet, true)
				no := false
				// Capacity samples predate the binding. Only the wallet events below
				// belong to the member, including any spend before the advance.
				start := time.Now().UTC().Truncate(24 * time.Hour).Add(-12 * time.Hour)
				input := WeeklyWalletInput{ID: p.PoolID, PoolRevision: p.Revision, Revision: "1", AutoAllocate: true, CalibrateBalance: &no}
				if tc.advance != "0" {
					input.Enabled = true
					capacity := "100"
					if tc.advance == "30" {
						capacity = "60"
					}
					input.FirstWeekCapacity = &map[string]string{a.ID: capacity}
				}
				if tc.offset != "0" {
					exec(t, db, `INSERT INTO weekly_wallet_allocations(pool_id,account_id,participant_id,binding_id,period_end,phase,recorded_at,snapshot)
 VALUES($1,$2,$3,$4,$5,'settlement',$6,$7)`, p.PoolID, a.ID, m.ID, m.Binding.ID, start, start.Add(-time.Hour),
						weeklyWalletPlan{Gross: "100", Debt: tc.offset, ContractID: p.ID, EstimateID: &p.ID})
				}
				if _, err := s.ConfigureWeeklyWallet(ctx, token, input); err != nil {
					t.Fatal(err)
				}
				policy, err := s.GetMonitoringConfig(ctx, token)
				if err != nil {
					t.Fatal(err)
				}
				policy.Enabled, policy.UsageEnabled, policy.StaleAfterSeconds = true, true, 3*24*60*60
				if _, err = s.UpdateMonitoringConfig(ctx, token, policy); err != nil {
					t.Fatal(err)
				}
				observe := func(at time.Time, percent float64, cost string) {
					change(fakesub2api.BrowserEvent{Kind: "observe", At: at, ResetAt: start.Add(nativeWeek), UsedPercent: percent, TotalCost: json.Number(cost), ActualCost: json.Number(cost)})
				}
				cost := "10"
				if tc.gross == "20" {
					cost = "2"
				}
				for i := range 3 {
					observe(start.Add(time.Duration(i+1)*time.Hour), float64(10*(i+1)), cost)
					collectObservation(t, s, db, token, c, a)
					if i == 0 {
						if tc.before != "0" {
							observe(time.Now().UTC(), 30, tc.before)
						}
						if input.Enabled {
							adv, err := s.applyWeeklyIssuance(ctx, p.PoolID, m.ID, nil)
							if err != nil || adv.State != "applied" || adv.Issuance == nil || adv.Issuance.Amount != tc.advance {
								t.Fatalf("advance: %s %+v %v", adv.State, adv.Issuance, err)
							}
							if tc.after != "0" {
								// The fixture records each expense 1 ms before its observation.
								observe(time.Now().UTC().Add(100*time.Millisecond), 30, tc.after)
							}
						}
					}
					for range 4 {
						collectWeeklyTestRound(t, s, ctx, "")
					}
				}
				now := time.Now().UTC().Add(time.Second)
				s.clock = func() time.Time { return now }
				if _, err := s.processScheduledWallet(ctx); err != nil {
					t.Fatal(err)
				}
				collectSettlementForTest(t, s, ctx, token, m.ID)
				now = now.Add(time.Millisecond)
				quote, err := recomputeWeeklyWalletForTest(t, s, ctx, token, m.ID)
				if err != nil || quote.Proposal == nil || quote.Proposal.Basis == nil || quote.Proposal.Issuance == nil {
					t.Fatalf("quote: %+v, %v", quote, err)
				}
				if quote.Proposal.Delta != tc.want {
					t.Fatalf("want %s, preview %+v", tc.want, quote.Proposal.Issuance.Contributions)
				}
				var entry weeklyWalletEntry
				if path == "manual" {
					now = now.Add(time.Second)
					entry, err = s.ApplyWeeklyWallet(ctx, token, WeeklyWalletApplyInput{PoolID: p.PoolID, ParticipantID: m.ID, Basis: *quote.Proposal.Basis})
				} else {
					entry, err = s.applyWeeklyIssuance(ctx, p.PoolID, m.ID, nil)
				}
				if err != nil || entry.State != "applied" || entry.Issuance == nil || entry.Issuance.Amount != tc.want {
					t.Fatalf("settlement: %s %+v, %v", entry.State, entry.Issuance, err)
				}
				spent := weeklyWalletAmount(tc.before)
				spent.Add(spent, weeklyWalletAmount(tc.after))
				left := weeklyWalletAmount(tc.advance)
				left.Sub(left, weeklyWalletAmount(tc.after))
				for _, plan := range []*weeklyIssuancePlan{quote.Proposal.Issuance, entry.Issuance} {
					item := plan.Contributions[0]
					detail := item.Settlement
					if item.Gross != tc.gross || detail == nil || detail.Spent != usageDecimal(spent) || detail.AdvanceSpent != tc.after ||
						detail.AdvanceRemaining != usageDecimal(left) || detail.HistoricalOffset != tc.offset || !detail.Cutoff.Equal(quote.Proposal.Issuance.Contributions[0].Settlement.Cutoff) {
						t.Fatalf("wrong settlement evidence: %+v, %+v", item, detail)
					}
				}
				if tc.name == "first settlement" && path == "automatic" {
					detail := entry.Issuance.Contributions[0].Settlement
					observe(detail.Cutoff.Add(-time.Millisecond), 30, "1")
					now = now.Add(2 * time.Second)
					for range 3 {
						exec(t, db, `UPDATE usage_day_jobs SET retry_at=now() WHERE day=$1::date`, detail.Cutoff.Format(weeklyDate))
						collectUsageTestRound(t, s, ctx)
					}
					history, err := s.GetWeeklyWallet(ctx, token, p.PoolID)
					if err != nil || len(history.Issuances) != 1 || !history.Issuances[0].UsageRevised ||
						history.Issuances[0].Issuance.Amount != tc.want || !history.Issuances[0].Issuance.Contributions[0].Settlement.Cutoff.Equal(detail.Cutoff) {
						t.Fatalf("late usage must flag the original settlement for review without changing it: %+v %v", history.Issuances, err)
					}
				}
			})
		}
	}
}

// Queue the day coverage a formal quote now needs, separately from reading it.
func collectSettlementForTest(t *testing.T, s *Service, ctx context.Context, token, participant string) {
	t.Helper()
	if _, err := recomputeWeeklyWalletForTest(t, s, ctx, token, participant); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		collectUsageTestRound(t, s, ctx)
	}
}

func TestWeeklyWalletSettlementUsageScope(t *testing.T) {
	f := newWalletFixture(t, false)
	ctx := context.Background()
	a := passiveManaged(t, f.s, f.token, f.c, 8)
	b := passiveManaged(t, f.s, f.token, f.c, 9)
	pool := savePool(t, f.s, f.token, PoolUpdate{PoolInput: poolInput(f.c, []ManagedAccount{a, b}, []Participant{f.p}, []string{"100"})})
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
	start, cutoff := day.Add(2*time.Hour), day.Add(26*time.Hour)
	f.p.Binding.StartedAt = day.Add(3 * time.Hour)
	poolStart := day.Add(4 * time.Hour)
	exec(t, f.db, "UPDATE participant_bindings SET started_at=$2 WHERE id=$1", f.p.Binding.ID, f.p.Binding.StartedAt)
	exec(t, f.db, "UPDATE pool_contracts SET effective_at=$2 WHERE id=$1", pool.ID, poolStart)

	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	c, err := f.s.config(ctx, tx, false)
	if err != nil {
		t.Fatal(err)
	}
	account, err := readManaged(ctx, tx, a.ID, c, false)
	if err != nil {
		t.Fatal(err)
	}
	fact := func(id, user string, at time.Time, billing string, cost *string) UsageFact {
		return UsageFact{ID: id, CreatedAt: at, UserID: &user, Model: "gpt-5",
			BillingCandidate: billing, Metrics: map[string]*string{"actual_cost": cost}}
	}
	five, seven := "5", "7"
	member, stranger := f.p.Binding.UpstreamUserID, "22"
	first := fact("4", member, poolStart, "wallet", &five)
	seed := func(day time.Time, facts ...UsageFact) {
		t.Helper()
		job := usageDayJob{day: day}
		checkpoint := usageDayCheckpoint{Version: 1, Coverage: []usageDayRange{usageCalendarDay(day)}, Stored: int64(len(facts))}
		batch := usageDayBatch{checkpoint: checkpoint, facts: facts, state: "complete"}
		if err := saveUsageDayCapture(ctx, tx, &job, account, c, batch, cutoff, cutoff); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO usage_day_jobs(source_id,account_id,day,connection_revision,fingerprint,scheduled,state,published_capture_id,checkpoint) VALUES($1,$2,$3,$4,$5,true,'complete',$6,$7)",
			account.SourceID, account.ID, day, c.Revision, account.fingerprint, job.workCapture, checkpoint); err != nil {
			t.Fatal(err)
		}
	}
	seed(day,
		fact("1", member, start.Add(-time.Nanosecond), "wallet", nil),
		fact("2", member, start, "wallet", nil),
		fact("3", member, poolStart.Add(-time.Second), "wallet", nil),
		first,
		fact("5", stranger, poolStart.Add(time.Hour), "wallet", nil),
		fact("6", member, poolStart.Add(2*time.Hour), "subscription", nil))
	seed(day.AddDate(0, 0, 1), first,
		fact("7", member, cutoff.Add(-time.Hour), "wallet", &seven),
		fact("8", member, cutoff, "wallet", nil))

	env := weeklyWalletGroupEnvironment{config: c, member: f.p}
	key := weeklyWalletAccountKey{pool.PoolID, account.ID}
	read := func(account storedAccount, from, until time.Time) weeklyWalletUsageResult {
		t.Helper()
		key.AccountID = account.ID
		result, err := readWeeklyWalletSettlementUsage(ctx, tx, env, weeklyWalletUsageRequest{weeklyWalletUsageKey{key, usageDayRange{from, until}}, account})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	result := read(account, start, cutoff)
	if !result.Ready || len(result.Proofs) != 2 || len(result.Uses) != 2 || result.Uses[0].Cost != five || result.Uses[1].Cost != seven {
		t.Fatalf("wrong same-cycle wallet use: %+v", result)
	}
	if empty := read(account, cutoff.Add(-time.Minute), cutoff); !empty.Ready || len(empty.Uses) != 0 {
		t.Fatalf("verified empty interval: %+v", empty)
	}
	if read(account, start, cutoff.Add(time.Minute)).Ready || read(account, day.Add(-time.Hour), cutoff).Ready {
		t.Fatal("missing cost or coverage was accepted as complete")
	}
	other, err := readManaged(ctx, tx, b.ID, c, false)
	if err != nil {
		t.Fatal(err)
	}
	if read(other, start, cutoff).Ready {
		t.Fatal("coverage from another account was reused")
	}
	key.PoolID = "other"
	if read(account, start, cutoff).Ready {
		t.Fatal("coverage from another pool was reused")
	}
}

func TestWeeklyWalletCarriesOnlyProvenAdvanceOverspend(t *testing.T) {
	f := newWalletFixture(t, false)
	ctx := context.Background()
	a := passiveManaged(t, f.s, f.token, f.c, 8)
	pool := savePool(t, f.s, f.token, PoolUpdate{PoolInput: poolInput(f.c, []ManagedAccount{a}, []Participant{f.p}, []string{"100"})})
	end := time.Now().UTC().Truncate(24 * time.Hour)
	day := end.AddDate(0, 0, -1)
	start, posted := end.Add(-nativeWeek), day.Add(time.Hour)
	confirmed := posted.Add(time.Minute)
	f.p.Binding.StartedAt = start
	exec(t, f.db, "UPDATE participant_bindings SET started_at=$2 WHERE id=$1", f.p.Binding.ID, start)
	exec(t, f.db, "UPDATE pool_contracts SET effective_at=$2 WHERE id=$1", pool.ID, start)
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	c, err := f.s.config(ctx, tx, false)
	if err != nil {
		t.Fatal(err)
	}
	account, err := readManaged(ctx, tx, a.ID, c, false)
	if err != nil {
		t.Fatal(err)
	}
	env := weeklyWalletGroupEnvironment{config: c, member: f.p}
	key := weeklyWalletAccountKey{pool.PoolID, a.ID}
	previous := weeklyWalletCycle{weeklyWalletAccountKey: key, Start: start, End: end}
	next := weeklyWalletCycle{weeklyWalletAccountKey: key, Start: end, End: end.Add(nativeWeek)}
	for _, tc := range []struct {
		name, spent, recovered, wanted                string
		differentPool, differentBinding, missingProof bool
	}{
		{"60 spent", "60", "20", "0", false, false, false},
		{"100 spent", "100", "20", "0", false, false, false},
		{"all 120 spent", "120", "0", "20", false, false, false},
		{"115 spent and five recovered", "115", "5", "15", false, false, false},
		{"external spending cannot enlarge the offset", "135", "5", "15", false, false, false},
		{"unused surplus does not carry", "80", "5", "0", false, false, false},
		{"no successor pool membership", "115", "5", "0", true, false, false},
		{"different wallet binding", "115", "5", "0", false, true, false},
		{"period end still unverified", "115", "5", "0", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trial, err := tx.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer trial.Rollback(ctx)
			until := end
			if tc.missingProof {
				until = end.Add(-time.Minute)
			}
			fact := UsageFact{ID: "1", CreatedAt: posted.Add(time.Hour), UserID: &f.p.Binding.UpstreamUserID, Model: "gpt-5",
				BillingCandidate: "wallet", Metrics: map[string]*string{"actual_cost": &tc.spent}}
			job := usageDayJob{day: day}
			checkpoint := usageDayCheckpoint{Version: 1, Coverage: []usageDayRange{{Start: day, End: until}}, Stored: 1}
			if err := saveUsageDayCapture(ctx, trial, &job, account, c,
				usageDayBatch{checkpoint: checkpoint, facts: []UsageFact{fact}, state: "complete"}, end, end); err != nil {
				t.Fatal(err)
			}
			exec(t, trial, `INSERT INTO usage_day_jobs(source_id,account_id,day,connection_revision,fingerprint,scheduled,state,published_capture_id,checkpoint)
				VALUES($1,$2,$3,$4,$5,true,'complete',$6,$7)`, account.SourceID, account.ID, day, c.Revision, account.fingerprint, job.workCapture, checkpoint)
			book := weeklyIssuanceBook{
				{weeklyIssuanceContribution: weeklyIssuanceContribution{weeklyWalletCycle: previous, bindingID: f.p.Binding.ID, Phase: "advance", Amount: "120"},
					origin: "issuance:1:0", ledgerID: "42", recordedAt: posted, confirmedAt: &confirmed, recovered: weeklyWalletAmount(tc.recovered)},
				{weeklyIssuanceContribution: weeklyIssuanceContribution{weeklyWalletCycle: previous, bindingID: f.p.Binding.ID, Phase: "settlement",
					Gross: "100", Amount: "0", Advance: "issuance:1:0", AdvanceSurplus: "20"}, origin: "issuance:2:0"},
			}
			item := weeklyIssuanceContribution{weeklyWalletCycle: next, bindingID: f.p.Binding.ID, Phase: "advance", Gross: "50"}
			if tc.differentPool {
				item.PoolID = "other"
			}
			if tc.differentBinding {
				item.bindingID = "other"
			}
			reason, demand, err := readWeeklyAdvanceDebt(ctx, trial, env, item, account, book)
			if tc.missingProof {
				if err != nil || reason != "usage_unavailable" || demand == nil || !demand.Key.Range.End.Equal(end) || book[1].advanceDebt != nil {
					t.Fatalf("incomplete period coverage did not wait: %+v %s %v", demand, reason, err)
				}
				return
			}
			if reason != "" || demand != nil || err != nil {
				t.Fatalf("closed-period decision blocked: %s %+v %v", reason, demand, err)
			}
			plan := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{item}}
			if issues := book.apply(&plan); len(issues) != 0 {
				t.Fatal(issues)
			}
			applied := plan.Contributions[0]
			if tc.wanted == "0" {
				if len(applied.Offsets) != 0 || plan.Amount != "50" {
					t.Fatalf("unauthorized carry: %+v", applied)
				}
				return
			}
			wantAdvance := weeklyWalletAmount("50")
			wantAdvance.Sub(wantAdvance, weeklyWalletAmount(tc.wanted))
			if len(applied.Offsets) != 1 || applied.Offsets[0].Amount != tc.wanted || plan.Amount != usageDecimal(wantAdvance) {
				t.Fatalf("wrong continuation amount: %+v", plan)
			}
			proof := applied.Offsets[0].AdvanceUsage
			if source := book[1].advanceDebt; source == nil || source.Origin != book[1].origin || source.Cycle != previous {
				t.Fatal("missing debt origin", source)
			}
			if proof == nil || proof.AdvanceOrigin != book[0].origin || proof.LedgerID != "42" || proof.Recovered != tc.recovered || len(proof.Captures) != 1 {
				t.Fatalf("offset did not retain its source: %+v", proof)
			}
			book = append(book, weeklyIssuancePosition{weeklyIssuanceContribution: applied, origin: "issuance:3:0"})
			item.Phase, item.Gross = "settlement", "100"
			final := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{item}}
			if issues := book.apply(&final); len(issues) != 0 || final.Amount != "50" || len(final.Contributions[0].Offsets) != 0 {
				t.Fatalf("prepaid carry was applied again: %+v %v", final, issues)
			}
		})
	}
}
