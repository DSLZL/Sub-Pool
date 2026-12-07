package connection

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
)

func TestTemporaryObligationsReleaseExpiredRoundAndKeepConfirmedCarry(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	upstream, _ := poolUpstream(t)
	config := save(t, s, token, upstream.URL)
	account := adoptManaged(t, s, token, config, 1, "Root")
	member := createParticipant(t, s, token, config, 21, "Leaving")
	other := createParticipant(t, s, token, config, 22, "Staying")
	contract := savePool(t, s, token, PoolUpdate{PoolInput: poolInput(config, []ManagedAccount{account}, []Participant{member, other}, []string{"40", "30"})})
	now := time.Now().UTC().Truncate(time.Microsecond)
	start := now.Add(-4 * time.Hour)
	closed := now.Add(-time.Hour)
	original := ObservationPeriod{Kind: "short", StartAt: start, EndAt: closed, DurationSeconds: "10800", Basis: "native_reset_and_duration"}
	scope := TemporaryScope{Simulation: archivedSimulation, SourceID: account.SourceID, ConnectionRevision: config.Revision,
		Accounts: []TemporaryAccount{{AccountID: account.ID, AccountRevision: account.Revision, Periods: []ObservationPeriod{original}, SettlementPeriod: original}}}
	for _, p := range []Participant{member, other} {
		scope.Accounts[0].Members = append(scope.Accounts[0].Members, TemporaryMember{ParticipantID: p.ID, BindingID: p.Binding.ID, UserID: p.Binding.UpstreamUserID})
		scope.Wallets = append(scope.Wallets, TemporaryWallet{WalletExpected: WalletExpected{ParticipantID: p.ID, BindingID: p.Binding.ID}})
	}
	marshal := func(value any) []byte {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	const round = "AAAAAAAAAAAAAAAAAAAAAA"
	exec(t, db, `INSERT INTO temporary_rounds(id,actor_id,actor_revision,request_id,request_digest,started_at,deadline,snapshot)
		SELECT $1,id,revision,$1,$2,$3,$4,$5 FROM auth_users WHERE role='admin'`,
		round, strings.Repeat("a", 64), start, now.Add(time.Hour), marshal(temporarySaved{Mode: "carry", Scope: scope}))
	saveConnection := func() (SaveResult, error) {
		return s.Save(ctx, token, SaveInput{Revision: config.Revision, BaseURL: config.BaseURL, CredentialAction: "keep"})
	}
	assertBlocked := func() {
		t.Helper()
		if _, err := s.SaveParticipant(ctx, token, participantEdit(member, config)); !errors.Is(err, errParticipantExitBlocked) {
			t.Fatal("participant edit should be blocked", err)
		}
		if _, err := s.ExitParticipant(ctx, token, member.ID, member.Revision, member.Name); !errors.Is(err, errParticipantExitBlocked) {
			t.Fatal("participant exit should be blocked", err)
		}
		if err := s.DeleteParticipant(ctx, token, member.ID, member.Revision, member.Name); !errors.Is(err, errParticipantExitBlocked) {
			t.Fatal("participant deletion should be blocked by temporary rights", err)
		}
		if _, err := saveConnection(); !errors.Is(err, auth.ErrConflict) {
			t.Fatal("connection save should be blocked", err)
		}
	}
	assertBlocked()

	// Move the fixture past its deadline without an exit or settlement receipt.
	exec(t, db, `UPDATE temporary_rounds SET deadline=$2 WHERE id=$1`, round, closed)
	edit := participantEdit(member, config)
	edit.Name = "Renamed"
	edited, err := s.SaveParticipant(ctx, token, edit)
	if err != nil || edited.Participant == nil || edited.Participant.Name != edit.Name {
		t.Fatal("expired round held participant edit", edited, err)
	}
	member = *edited.Participant
	saved, err := saveConnection()
	if err != nil || saved.SourceChanged {
		t.Fatal("expired round held same-address save", saved, err)
	}
	config = saved.Configuration

	next := original
	next.StartAt, next.EndAt = closed, closed.Add(3*time.Hour)
	settlement := TemporarySettlement{RoundID: round, AccountID: account.ID, State: "settled", Reason: "confirmed",
		OriginalPeriod: original, NextPeriod: &next, ClosedThrough: &closed, LedgerRevision: "1",
		Adjustments: map[string]string{member.ID: "-20", other.ID: "20"}}
	exec(t, db, `INSERT INTO temporary_events(round_id,account_id,kind,request_key,recorded_at,snapshot)
		VALUES($1,$2,'settlement','confirmed-carry',$3,$4)`, round, account.ID, closed, marshal(settlement))
	assertBlocked()

	// The carry period now ended as well, but its receipt stays readable.
	next.EndAt, next.DurationSeconds = closed.Add(30*time.Minute), "1800"
	exec(t, db, `UPDATE temporary_events SET snapshot=$1 WHERE request_key='confirmed-carry'`, marshal(settlement))
	rights, err := s.GetTemporaryRights(ctx, token, round, account.ID)
	if err != nil || rights.Period == nil || rights.Adjustments[member.ID] != "-20" {
		t.Fatal("missing archived carry receipt", rights, err)
	}
	exec(t, db, `INSERT INTO wallet_application_requests(actor_id,request_id,request_digest,participant_id,binding_id,attempted_at,snapshot)
		SELECT id,$1,$2,$3,$4,now(),'{"unit":"native_wallet","state":"unknown","dispatch_state":"unknown"}'::jsonb
		FROM auth_users WHERE role='admin'`, round, strings.Repeat("b", 64), member.ID, member.Binding.ID)
	if _, err = s.ExitParticipant(ctx, token, member.ID, member.Revision, member.Name); !errors.Is(err, errParticipantExitBlocked) {
		t.Fatal("unverified native write should hold exit", err)
	}
	switchSource := SaveInput{Revision: config.Revision, BaseURL: "https://next.example", CredentialAction: "clear", Confirmation: "更换地址"}
	if _, err = s.Save(ctx, token, switchSource); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("unverified native write should hold source change", err)
	}
	exec(t, db, `UPDATE wallet_application_requests
		SET snapshot='{"unit":"native_wallet","state":"rejected","dispatch_state":"not_dispatched"}'`)

	out, err := s.ExitParticipant(ctx, token, member.ID, member.Revision, member.Name)
	if err != nil || len(out.PoolContractIDs) != 1 {
		t.Fatal("expired carry held exit", out, err)
	}
	pool, err := s.GetPool(ctx, token, contract.PoolID)
	if err != nil || pool.UnallocatedPercent == nil || *pool.UnallocatedPercent != "70" ||
		len(pool.Participants) != 1 || pool.Participants[0].ID != other.ID || pool.Participants[0].SharePercent != "30" {
		t.Fatal("exit failed to release the share to unallocated", pool, err)
	}
	prior, err := s.GetPoolContract(ctx, token, contract.ID)
	if err != nil || prior.EndedAt == nil || !prior.EndedAt.Equal(out.EffectiveAt) || len(prior.Participants) != len(contract.Participants) {
		t.Fatal("exit changed prior contract membership", prior, err)
	}
	for i, p := range prior.Participants {
		old := contract.Participants[i]
		if p.ID != old.ID || p.BindingID != old.BindingID || p.SharePercent != old.SharePercent {
			t.Fatal("exit changed a prior contractual share", p, old)
		}
	}
	if receipt, err := s.GetParticipantExit(ctx, token, member.ID, member.Revision); err != nil || !reflect.DeepEqual(receipt, out) {
		t.Fatal("exit receipt changed", receipt, err)
	}
	if changed, err := s.Save(ctx, token, switchSource); err != nil || !changed.SourceChanged {
		t.Fatal("expired carry held source change", changed, err)
	}
	if receipt, err := s.GetTemporaryRights(ctx, token, round, account.ID); err != nil || !reflect.DeepEqual(receipt, rights) {
		t.Fatal("exit or source change rewrote the carry receipt", receipt, err)
	}
	var exits int
	if err = db.QueryRow(ctx, `SELECT count(*) FROM temporary_exits WHERE round_id=$1`, round).Scan(&exits); err != nil || exits != 0 {
		t.Fatal("a write fabricated a historical exit receipt", exits, err)
	}
}
