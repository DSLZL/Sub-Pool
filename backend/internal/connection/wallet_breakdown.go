package connection

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
)

type breakdownQuery struct {
	ParticipantID string `json:"participant_id"`
	After         string `json:"after"`
	Limit         int    `json:"limit"`
}

type walletBreakdown struct {
	ParticipantID string         `json:"participant_id"`
	Binding       string         `json:"binding_id"`
	Revision      string         `json:"authority_revision"`
	Sources       []memberSource `json:"sources"`
	Changes       []memberChange `json:"changes"`
	Total         int            `json:"total"`
	Next          *string        `json:"next_after"`
}
type memberSource struct {
	Pool       string            `json:"pool_id"`
	Account    string            `json:"account_id"`
	PoolName   string            `json:"pool_name"`
	Name       string            `json:"name"`
	Reason     string            `json:"reason"`
	Reset      *time.Time        `json:"reset_at,omitempty"`
	Observed   *time.Time        `json:"observed_at,omitempty"`
	Covered    *time.Time        `json:"covered_at,omitempty"`
	Expected   string            `json:"expected,omitempty"`
	Issued     string            `json:"issued,omitempty"`
	Used       string            `json:"used,omitempty"`
	Remaining  string            `json:"remaining,omitempty"`
	Gift       string            `json:"gift,omitempty"`
	Temporary  []memberTemporary `json:"temporary"`
	Restricted bool              `json:"restricted"`
	units      int64
	current    bool
}
type memberTemporary struct {
	Issued    string     `json:"issued"`
	Used      string     `json:"used"`
	Remaining string     `json:"remaining"`
	End       *time.Time `json:"end_at,omitempty"`
	Cutoff    *time.Time `json:"cutoff,omitempty"`
	Active    bool       `json:"active"`
}
type memberChange struct {
	ID      string    `json:"id"`
	Pool    string    `json:"pool_id"`
	Account string    `json:"account_id"`
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"`
	Amount  string    `json:"amount,omitempty"`
}

func (s *Service) WalletBreakdown(ctx context.Context, token string, q breakdownQuery) (walletBreakdown, error) {
	var out walletBreakdown
	if auth.APIKeyActor(ctx) != nil {
		return out, auth.ErrForbidden
	}
	if !managedID(q.ParticipantID) || q.Limit < 1 || q.Limit > 100 || len(q.After) > 64 {
		return out, auth.ErrInput
	}
	tx, access, err := s.beginWalletRead(ctx, token, false)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	if err = access.CheckParticipant(q.ParticipantID); err != nil {
		return out, err
	}
	env := weeklyWalletGroupEnvironment{estimates: map[string]*weeklyWalletEstimate{}}
	if env.config, err = s.config(ctx, tx, false); err != nil {
		return out, err
	}
	if env.policy, err = readMonitoringConfig(ctx, tx, false); err != nil {
		return out, err
	}
	if env.member, err = readParticipant(ctx, tx, q.ParticipantID, env.config, false, false); err != nil {
		return out, err
	}
	member := env.member
	out = walletBreakdown{ParticipantID: member.ID, Binding: member.Binding.ID, Revision: access.User.Revision, Changes: []memberChange{}}
	if !access.CanRead("accounts") {
		access.AccountIDs = []string{}
	}
	scope, args, err := access.ScopeSQL(pgx.Identifier{"ca", "account_id"}, pgx.Identifier{"m", "participant_id"}, 3)
	if err != nil {
		return out, err
	}
	// A participant grant alone does not grant all contributions to the upstream wallet.
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (p.id,a.id) p.id,a.id,p.name,a.name,m.share_units,
 p.enabled AND pc.enabled AND pc.revision=p.revision AND ca.current AND a.source_id=pc.source_id AND a.resource_fingerprint=ca.resource_fingerprint
 FROM pool_contract_participants m JOIN pool_contracts pc ON pc.id=m.contract_id
 JOIN pool_contract_accounts ca ON ca.contract_id=pc.id AND ca.source_id=pc.source_id
 JOIN pools p ON p.id=pc.pool_id JOIN managed_accounts a ON a.id=ca.account_id
 WHERE m.binding_id=$1 AND m.participant_id=$2 AND `+scope+` ORDER BY p.id,a.id,pc.revision DESC`,
		append([]any{member.Binding.ID, member.ID}, args...)...)
	if err != nil {
		return out, err
	}
	out.Sources, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (memberSource, error) {
		v := memberSource{Reason: "account_unavailable", Temporary: []memberTemporary{}}
		err := r.Scan(&v.Pool, &v.Account, &v.PoolName, &v.Name, &v.units, &v.current)
		return v, err
	})
	if err != nil {
		return out, err
	}
	if len(out.Sources) > 0 {
		book, err := readWeeklyIssuanceBook(ctx, tx, member)
		if err != nil {
			return out, err
		}
		now := s.monitoringNow().UTC()
		for i := range out.Sources {
			row := &out.Sources[i]
			key := weeklyWalletAccountKey{row.Pool, row.Account}
			var visible weeklyIssuanceBook
			for _, v := range book {
				if v.bindingID != member.Binding.ID || v.weeklyWalletAccountKey != key || v.retry {
					continue
				}
				visible = append(visible, v)
				out.creditChanges(row, v)
			}
			if err = out.temporaryCredits(ctx, tx, row, member, now); err != nil {
				return out, err
			}
			if row.current && member.SourceCurrent && member.Enabled {
				if err = s.memberCycle(ctx, tx, env, row, visible, now); err != nil {
					return out, err
				}
			}
		}
	}
	slices.SortFunc(out.Changes, func(a, b memberChange) int {
		if c := b.At.Compare(a.At); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	out.Total = len(out.Changes)
	if q.After != "" {
		i := slices.IndexFunc(out.Changes, func(c memberChange) bool { return c.ID == q.After })
		if i < 0 {
			return walletBreakdown{}, auth.ErrConflict
		}
		out.Changes = out.Changes[i+1:]
	}
	if len(out.Changes) > q.Limit {
		out.Changes = out.Changes[:q.Limit]
		out.Next = &out.Changes[q.Limit-1].ID
	}
	if err = s.auth.RecheckReadAccess(ctx, tx, token, access); err != nil {
		return walletBreakdown{}, err
	}
	return out, tx.Commit(ctx)
}

func (out *walletBreakdown) change(r *memberSource, at time.Time, kind, amount, origin string) {
	// Cursor does not expose global receipt sequences, other contributors or a shared net amount.
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{out.Binding, r.Pool, r.Account, kind, origin}, "/"))))
	out.Changes = append(out.Changes, memberChange{id, r.Pool, r.Account, at.UTC(), kind, amount})
}
func (out *walletBreakdown) creditChanges(r *memberSource, v weeklyIssuancePosition) {
	if v.ambiguous || v.recoveryUnverified || weeklyWalletAmount(v.Amount) == nil {
		out.change(r, v.recordedAt, "restricted", "", v.origin)
		return
	}
	kind := v.Phase
	switch {
	case v.gift():
		kind = "gift"
	case v.extra() || strings.HasPrefix(v.origin, "correction:"):
		kind = "extra"
	case v.ManualMode == "fixed":
		kind = "fixed"
	}
	out.change(r, v.recordedAt, kind, v.Amount, v.origin)
	for i, offset := range v.Offsets {
		out.change(r, v.recordedAt, "offset", offset.Amount, fmt.Sprintf("%s:%d", v.origin, i))
	}
	for i, rec := range v.recoveries {
		out.change(r, rec.at, "reclaim", rec.amount, fmt.Sprintf("%s:%d", v.origin, i))
	}
}

func (out *walletBreakdown) temporaryCredits(ctx context.Context, tx pgx.Tx, row *memberSource, m Participant, now time.Time) error {
	rows, err := tx.Query(ctx, `SELECT snapshot FROM allowance_rounds WHERE source_id=$1 AND pool_id=$2
 AND EXISTS (SELECT FROM jsonb_array_elements(snapshot->'lines') l WHERE l->>'account_id'=$3 AND
 (l->>'binding'=$4 OR snapshot->>'donor_binding'=$4)) ORDER BY id`, m.Binding.SourceID, row.Pool, row.Account, m.Binding.ID)
	if err != nil {
		return err
	}
	rounds, err := pgx.CollectRows(rows, pgx.RowTo[allowanceRound])
	if err != nil {
		return err
	}
	for _, r := range rounds {
		for i := range r.Lines {
			l := &r.Lines[i]
			recipient := l.Binding == m.Binding.ID && l.Participant == m.ID
			donor := r.DonorBinding == m.Binding.ID && r.Input.Donor == m.ID
			if l.AccountID != row.Account || l.PoolID != row.Pool || !recipient && !donor {
				continue
			}
			if err = verifyAllowanceReceipts(ctx, tx, &r, i); err != nil {
				var block weeklyIssuanceBlock
				if !errors.As(err, &block) {
					return err
				}
				row.Restricted = true
				continue
			}
			for _, op := range l.Operations {
				if op.State != "applied" || donor != (op.Kind == "transfer" || op.Kind == "return") {
					continue
				}
				out.change(row, op.At, "temporary_"+op.Kind, op.Amount, op.ID)
			}
			if recipient && (l.State != "settled" || l.End.After(now)) {
				end := r.Input.Until
				if !r.Input.CrossPeriod && (end == nil || l.End.Before(*end)) {
					end = operationTime(l.End)
				}
				row.Temporary = append(row.Temporary, memberTemporary{l.Issued, l.Used, usageDecimal(l.unused()), end, l.Cutoff, l.State == "active" && !r.expires(l, now)})
			}
		}
	}
	return nil
}

func (s *Service) memberCycle(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, row *memberSource, book weeklyIssuanceBook, now time.Time) error {
	pool, err := s.readWeeklyWalletPool(ctx, tx, env.config, row.Pool)
	if err != nil || !slices.Contains(pool.ReadyAccounts, row.Account) {
		return err
	}
	a, err := readManaged(ctx, tx, row.Account, env.config, false)
	if err != nil {
		return err
	}
	evidence, err := env.weeklyEstimate(ctx, tx, a, now)
	if err != nil {
		return err
	}
	ref := weeklyWalletReferenceAccount{Reason: "waiting_estimate"}
	capacity, err := readWeeklyWalletReferenceAccount(ctx, tx, env.config, a, evidence, &ref)
	if err != nil {
		return err
	}
	row.Reason = ref.Reason
	if !evidence.view.activeCycle(now) {
		return nil
	}
	row.Observed = operationTime(evidence.view.Observation.At)
	cycle, conflict, err := resolveWeeklyWalletCycle(ctx, tx, env, a, pool, evidence.view, book)
	if err != nil {
		return err
	}
	row.Reset = operationTime(cycle.End)
	if conflict != nil {
		row.Reason = "cycle_conflict"
		row.Restricted = true
		return nil
	}
	if capacity != nil {
		row.Expected = usageDecimal(capacity.Mul(capacity, big.NewRat(row.units, shareTotal)))
		if !pool.Control.AutoAllocate || !env.policy.Enabled {
			row.Reason = "automatic_disabled"
		} else {
			row.Reason = "awaiting_settlement"
		}
	}
	var issued, gift, recovered big.Rat
	var credits weeklyIssuanceBook
	for _, v := range book {
		if !cycle.phaseEnd().Equal(v.phaseEnd()) {
			continue
		}
		amount := weeklyWalletAmount(v.Amount)
		if v.ambiguous || v.recoveryUnverified || amount == nil {
			row.Restricted = true
			continue
		}
		if v.gift() {
			gift.Add(&gift, amount)
			continue
		}
		if v.Phase == "settlement" && !v.extra() {
			if gross := book.formalGross(&v); gross != nil {
				row.Expected = usageDecimal(gross)
				row.Reason = "settled"
			}
		}
		issued.Add(&issued, amount)
		if v.recovered != nil {
			recovered.Add(&recovered, v.recovered)
		}
		if amount.Sign() > 0 {
			credits = append(credits, v)
		}
	}
	if !row.Restricted {
		row.Issued, row.Gift = usageDecimal(&issued), usageDecimal(&gift)
	}
	req := weeklyWalletUsageRequest{weeklyWalletUsageKey{cycle.weeklyWalletAccountKey, usageDayRange{cycle.Start, now}}, a}
	cutoff, err := weeklyWalletCoveredThrough(ctx, tx, env.config, req)
	if err != nil || !cutoff.After(cycle.Start) {
		return err
	}
	req.Key.Range.End = cutoff
	usage, err := readWeeklyWalletSettlementUsage(ctx, tx, env, req)
	if err != nil || !usage.Ready {
		return err
	}
	ok, err := excludeAllowanceDebits(ctx, tx, env.member.Binding.ID, cycle.weeklyWalletAccountKey, usage.Uses)
	if err != nil || !ok {
		return err
	}
	var used big.Rat
	for _, d := range usage.Uses {
		used.Add(&used, weeklyWalletAmount(d.Cost))
	}
	row.Used, row.Covered = usageDecimal(&used), operationTime(cutoff)
	spent, certain := allocateWeeklyCreditUses(credits, usage.Uses, map[string]*big.Rat{})
	issued.Sub(&issued, &recovered)
	for i := range spent {
		issued.Sub(&issued, &spent[i])
	}
	if !certain || issued.Sign() < 0 {
		row.Restricted = true
	}
	if !row.Restricted {
		row.Remaining = usageDecimal(&issued)
	}
	return nil
}
