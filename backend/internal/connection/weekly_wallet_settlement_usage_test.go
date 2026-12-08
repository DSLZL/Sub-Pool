package connection

import (
	"context"
	"testing"
	"time"
)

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
		name, spent, wanted                           string
		differentPool, differentBinding, missingProof bool
	}{
		{"115 spent and five recovered", "115", "15", false, false, false},
		{"external spending cannot enlarge the offset", "135", "15", false, false, false},
		{"unused surplus does not carry", "80", "0", false, false, false},
		{"no successor pool membership", "115", "0", true, false, false},
		{"different wallet binding", "115", "0", false, true, false},
		{"period end still unverified", "115", "0", false, false, true},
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
					origin: "issuance:1:0", ledgerID: "42", recordedAt: posted, confirmedAt: &confirmed, recovered: weeklyWalletAmount("5")},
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
			if len(applied.Offsets) != 1 || applied.Offsets[0].Amount != tc.wanted || plan.Amount != "35" {
				t.Fatalf("wrong continuation amount: %+v", plan)
			}
			proof := applied.Offsets[0].AdvanceUsage
			if proof == nil || proof.AdvanceOrigin != book[0].origin || proof.LedgerID != "42" || proof.Recovered != "5" || len(proof.Captures) != 1 {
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
