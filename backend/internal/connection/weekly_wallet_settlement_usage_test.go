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
