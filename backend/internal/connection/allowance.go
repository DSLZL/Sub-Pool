package connection

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/allocation"
	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/identifier"
)

type allowanceInput struct {
	Pool        PoolMemberInput   `json:"pool"`
	Source      string            `json:"source"`
	Donor       string            `json:"donor"`
	Strategy    string            `json:"strategy"`
	Mode        string            `json:"mode"`
	Until       *time.Time        `json:"until"`
	CrossPeriod bool              `json:"cross_period"`
	Members     []allowanceDemand `json:"members"`
}
type allowanceConfirm struct {
	Input    allowanceInput `json:"input"`
	ID       string         `json:"id"`
	Basis    string         `json:"basis"`
	Accept   bool           `json:"accept"`
	Transfer bool           `json:"transfer"`
	Risk     bool           `json:"risk"`
}
type allowanceDebit struct {
	ID        string    `json:"id"`
	At        time.Time `json:"at"`
	Amount    string    `json:"amount"`
	Operation string    `json:"operation"`
}
type allowanceMovement struct {
	Frozen      string     `json:"frozen"`
	ID          string     `json:"id"`
	Kind        string     `json:"kind"`
	Amount      string     `json:"amount"`
	Application string     `json:"application"`
	At          time.Time  `json:"at"`
	PeriodEnd   time.Time  `json:"period_end"`
	State       string     `json:"state"`
	Ledger      string     `json:"ledger,omitempty"`
	Confirmed   *time.Time `json:"confirmed,omitempty"`
}
type allowanceLine struct {
	weeklyWalletCycle
	Participant string              `json:"participant_id"`
	Binding     string              `json:"binding"`
	Name        string              `json:"name"`
	Limit       string              `json:"limit"`
	Committed   string              `json:"committed"`
	Issued      string              `json:"issued"`
	Used        string              `json:"used"`
	Recovered   string              `json:"recovered"`
	Unused      string              `json:"unused"`
	ToReturn    string              `json:"to_return"`
	Transferred string              `json:"transferred"`
	Returned    string              `json:"returned"`
	Debt        string              `json:"debt"`
	State       string              `json:"state"`
	Closing     bool                `json:"closing"`
	CheckAfter  *time.Time          `json:"check_after,omitempty"`
	Reason      string              `json:"reason,omitempty"`
	Cutoff      *time.Time          `json:"cutoff,omitempty"`
	Captures    []string            `json:"captures,omitempty"`
	Debits      []allowanceDebit    `json:"debits,omitempty"`
	Operations  []allowanceMovement `json:"operations,omitempty"`
}
type allowanceRound struct {
	ID                 string              `json:"id"`
	Input              allowanceInput      `json:"input"`
	Revision           string              `json:"revision"`
	Basis              string              `json:"basis"`
	Actor              string              `json:"actor"`
	ActorRevision      string              `json:"actor_revision"`
	SourceID           string              `json:"source_id"`
	Grant              string              `json:"grant"`
	ConnectionRevision string              `json:"connection_revision"`
	Contract           string              `json:"contract"`
	DonorBinding       string              `json:"donor_binding,omitempty"`
	DonorName          string              `json:"donor_name,omitempty"`
	Reserve            allowanceReserve    `json:"reserve"`
	Capacity           []allowanceCapacity `json:"capacity"`
	Lines              []allowanceLine     `json:"lines"`
	State              string              `json:"state"`
	CreatedAt          time.Time           `json:"created_at"`
	Stopped            bool                `json:"stopped"`
	Cursor             int                 `json:"cursor"`
	RiskAccepted       bool                `json:"risk_accepted"`
}
type allowanceAction struct {
	PoolMemberInput
	Until *time.Time `json:"until"`
}

func (r *allowanceRound) expires(l *allowanceLine, now time.Time) bool {
	return r.Stopped || l.Closing || !r.Input.CrossPeriod && !now.Before(l.End) || r.Input.Until != nil && !now.Before(*r.Input.Until)
}
func (r *allowanceRound) save(ctx context.Context, tx pgx.Tx, now time.Time) error {
	r.State = "settled"
	var next *time.Time
	for i := range r.Lines {
		l := &r.Lines[i]
		l.Unused = usageDecimal(l.unused())
		if r.Input.Source == "transfer" && l.Closing {
			l.ToReturn = usageDecimal(l.dueReturn())
		}
		if l.State == "settled" {
			continue
		}
		due := now.Add(10 * time.Second)
		if l.State == "pending" || l.State == "settling" {
			due = now.Add(2 * time.Second)
		}
		if next == nil || due.Before(*next) {
			next = &due
		}
		if r.State == "settled" || l.State == "review" || r.State != "review" && l.State == "settling" {
			r.State = l.State
		}
	}
	if next != nil && r.Cursor != 0 {
		next = &now
	}
	_, err := tx.Exec(ctx, `UPDATE allowance_rounds SET snapshot=$2,next_check=$3 WHERE id=$1`, r.ID, r, next)
	return err
}

func allowanceMember(ctx context.Context, tx pgx.Tx, c storedConfig, contract, id string) (Participant, error) {
	member, err := readParticipant(ctx, tx, id, c, false, true)
	if err != nil {
		return member, err
	}
	var current bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pool_contract_participants WHERE contract_id=$1 AND participant_id=$2 AND binding_id=$3)`, contract, id, member.Binding.ID).Scan(&current)
	if err != nil {
		return member, err
	}
	if !current || !member.Enabled || !member.SourceCurrent || member.Binding.EndedAt != nil || member.Binding.Identity == nil {
		return member, auth.ErrConflict
	}
	return member, nil
}

func (s *Service) allowanceQuote(ctx context.Context, tx pgx.Tx, actor auth.Identity, in allowanceInput, id string, now time.Time) (allowanceRound, error) {
	r := allowanceRound{ID: id, Input: in, Actor: actor.ID, ActorRevision: actor.Revision, Revision: "1", State: "pending", Lines: []allowanceLine{}}
	if len(in.Members) == 0 || len(in.Members) > allocation.MemberLimit || !managedID(in.Pool.ID) || !validRevision(in.Pool.Revision) ||
		!slices.Contains([]string{"amount", "timed", "both"}, in.Mode) || (in.Until == nil) != (in.Mode == "amount") || in.Until != nil && !in.Until.After(now) ||
		!slices.Contains([]string{"shared", "unassigned", "transfer", "overdraft"}, in.Source) || (in.Source == "transfer") != (in.Donor != "") {
		return r, auth.ErrInput
	}
	if err := lockPool(ctx, tx, in.Pool.ID, in.Pool.Revision); err != nil {
		return r, err
	}
	env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, in.Members[0].ID, nil)
	if err != nil {
		return r, err
	}
	if !active {
		return r, weeklyIssuanceEnvironmentBlocker(env)
	}
	if !env.policy.UsageEnabled {
		return r, weeklyIssuanceBlock("USAGE_UNAVAILABLE")
	}
	r.SourceID, r.ConnectionRevision = *env.config.SourceID, env.config.Revision
	grant, reason, err := s.writeGrant(ctx, tx, env.config, writeWallet, false)
	if err != nil {
		return r, err
	}
	if reason != "" {
		return r, weeklyIssuanceBlock(reason)
	}
	r.Grant = grant
	env.estimates = map[string]*weeklyWalletEstimate{}
	pool, err := s.readWeeklyWalletPool(ctx, tx, env.config, in.Pool.ID)
	if err != nil {
		return r, err
	}
	if !pool.Eligible || len(pool.ReadyAccounts) != len(pool.AccountIDs) {
		return r, weeklyIssuanceBlock("ACCOUNT_UNAVAILABLE")
	}
	r.Contract = pool.ContractID
	r.Reserve, err = readAllowanceReserve(ctx, tx, pool.ID)
	if err != nil {
		return r, err
	}
	shares, unassigned, err := readWeeklyWalletShares(ctx, tx, pool.ContractID)
	if err != nil {
		return r, err
	}
	if unassigned < 0 {
		return r, auth.ErrConflict
	}
	var donor Participant
	if in.Source == "transfer" {
		donor, err = allowanceMember(ctx, tx, env.config, pool.ContractID, in.Donor)
		if err != nil {
			return r, err
		}
		r.DonorBinding, r.DonorName = donor.Binding.ID, donor.Name
		if pending, _, err := pendingWeeklyIssuance(ctx, tx, donor); err != nil {
			return r, err
		} else if pending != "" {
			return r, weeklyIssuanceBlock("PENDING_ADJUSTMENT")
		}
	}
	var budget int64
	available := map[string]int64{}
	for _, aid := range pool.AccountIDs {
		a, err := readManaged(ctx, tx, aid, env.config, false)
		if err != nil {
			return r, err
		}
		cap, n, err := allowanceBudget(ctx, tx, env, pool, a, r.Reserve.Percent, in.Source, unassigned, now)
		if err != nil {
			return r, err
		}
		if in.Source == "transfer" {
			other := env
			other.member = donor
			proof, err := allowanceEvidence(ctx, tx, other, a, pool.ID, cap.Start, now, false)
			if err != nil {
				return r, err
			}
			n = min(n, allowanceCents(&proof.normal))
			cap.Available = allowanceMoney(n)
		}
		available[aid] = n
		budget += n
		r.Capacity = append(r.Capacity, cap)
	}
	split, err := allowanceSplit(in.Strategy, budget, in.Members, shares)
	if err != nil {
		return r, err
	}
	for _, m := range in.Members {
		if m.ID == in.Donor || !managedID(m.ID) {
			return r, auth.ErrInput
		}
		p, err := allowanceMember(ctx, tx, env.config, pool.ContractID, m.ID)
		if err != nil {
			return r, err
		}
		if pending, _, err := pendingWeeklyIssuance(ctx, tx, p); err != nil {
			return r, err
		} else if pending != "" {
			return r, weeklyIssuanceBlock("PENDING_ADJUSTMENT")
		}
		book, err := readWeeklyIssuanceBook(ctx, tx, p)
		if err != nil {
			return r, err
		}
		for _, cap := range r.Capacity {
			n := min(available[cap.AccountID], split[m.ID])
			if n == 0 {
				continue
			}
			key := weeklyWalletAccountKey{pool.ID, cap.AccountID}
			a, err := readManaged(ctx, tx, cap.AccountID, env.config, false)
			if err != nil {
				return r, err
			}
			env.member = p
			est, err := env.weeklyEstimate(ctx, tx, a, now)
			if err != nil {
				return r, err
			}
			cycle, conflict, err := resolveWeeklyWalletCycle(ctx, tx, env, a, pool, est.view, book)
			if err != nil {
				return r, err
			}
			if conflict != nil || cycle.weeklyWalletAccountKey != key {
				return r, weeklyIssuanceBlock("CYCLE_UNAVAILABLE")
			}
			amount := allowanceMoney(n)
			r.Lines = append(r.Lines, allowanceLine{weeklyWalletCycle: cycle, Participant: p.ID, Binding: p.Binding.ID,
				Name: p.Name, State: "pending", Limit: amount, Committed: amount, Issued: "0", Used: "0", Recovered: "0",
				Transferred: "0", Returned: "0", Debt: "0", Unused: "0", ToReturn: "0"})
			available[cap.AccountID] -= n
			split[m.ID] -= n
		}
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return r, err
	}
	r.Basis = fmt.Sprintf("%x", sha256.Sum256(raw))
	return r, nil
}

func (s *Service) planAllowance(ctx context.Context, token string, in allowanceConfirm, confirm bool) (allowanceRound, error) {
	var r allowanceRound
	tx, actor, err := s.manualSession(ctx, token)
	if err != nil {
		return r, err
	}
	defer tx.Rollback(ctx)
	if !confirm {
		in.ID, err = identifier.New()
		if err != nil {
			return r, err
		}
	} else {
		if !managedID(in.ID) || !in.Accept || in.Input.Source == "transfer" && !in.Transfer {
			return r, auth.ErrInput
		}
		err = tx.QueryRow(ctx, `SELECT snapshot FROM allowance_rounds WHERE id=$1 AND actor_id=$2`, in.ID, actor.ID).Scan(&r)
		if err == nil && r.Basis == in.Basis {
			return r, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return r, auth.ErrConflict
		}
	}
	now := s.monitoringNow().UTC().Truncate(time.Microsecond)
	r, err = s.allowanceQuote(ctx, tx, actor, in.Input, in.ID, now)
	if err != nil {
		return r, err
	}
	r.CreatedAt = now
	if confirm {
		if in.Basis != r.Basis || len(r.Lines) == 0 {
			return r, auth.ErrConflict
		}
		for _, c := range r.Capacity {
			if c.Risk != "" && !in.Risk {
				return r, auth.ErrConflict
			}
		}
		r.RiskAccepted = in.Risk
		ids := []string{}
		if r.Input.Donor != "" {
			ids = append(ids, r.Input.Donor)
		}
		for _, m := range r.Input.Members {
			ids = append(ids, m.ID)
		}
		slices.Sort(ids)
		for _, p := range ids {
			if err = lockWallet(ctx, tx, p); err != nil {
				return r, err
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO allowance_rounds(id,pool_id,source_id,actor_id,participants,created_at,next_check,snapshot)
   VALUES($1,$2,$3,$4,$5,$6,$6,$7) ON CONFLICT DO NOTHING`, r.ID, r.Input.Pool.ID, r.SourceID, actor.ID, ids, now, r)
		if err != nil {
			return r, err
		}
		if tag.RowsAffected() != 1 {
			return r, auth.ErrConflict
		}
		if err = r.record(ctx, tx, actor.ID, "create"); err != nil {
			return r, err
		}
	}
	return r, s.finish(ctx, tx, token, true)
}

func (r allowanceRound) record(ctx context.Context, tx pgx.Tx, actor, action string) error {
	_, err := audit.Record(ctx, tx, audit.Entry{ActorID: &actor, Action: "allowance." + action,
		TargetType: "allowance", TargetID: r.ID, Revision: &r.Revision, SourceID: &r.SourceID, Outcome: "succeeded"})
	return err
}

func (s *Service) changeAllowance(ctx context.Context, token string, in allowanceAction, stop bool) (allowanceRound, error) {
	var r allowanceRound
	tx, actor, err := s.manualSession(ctx, token)
	if err != nil {
		return r, err
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx, `SELECT snapshot FROM allowance_rounds WHERE id=$1 AND next_check IS NOT NULL FOR UPDATE`, in.ID).Scan(&r)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, auth.ErrConflict
	}
	if err != nil {
		return r, err
	}
	now := s.monitoringNow().UTC()
	if r.Revision != in.Revision || r.Stopped {
		return r, auth.ErrConflict
	}
	if stop {
		r.Stopped = true
	} else {
		if r.Input.Until == nil || in.Until == nil || !in.Until.After(*r.Input.Until) || !now.Before(*r.Input.Until) {
			return r, auth.ErrConflict
		}
		env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, r.Lines[0].Participant, nil)
		if err != nil {
			return r, err
		}
		if !active || *env.config.SourceID != r.SourceID || !env.policy.UsageEnabled {
			return r, auth.ErrConflict
		}
		grant, reason, err := s.writeGrant(ctx, tx, env.config, writeWallet, false)
		if err != nil {
			return r, err
		}
		if reason != "" {
			return r, weeklyIssuanceBlock(reason)
		}
		for i := range r.Lines {
			l := &r.Lines[i]
			if l.State == "settled" {
				continue
			}
			if r.expires(l, now) || l.State == "review" || l.State == "settling" {
				return r, auth.ErrConflict
			}
			if _, err = allowanceMember(ctx, tx, env.config, r.Contract, l.Participant); err != nil {
				return r, err
			}
		}
		r.Input.Until = in.Until
		r.Actor, r.ActorRevision, r.Grant = actor.ID, actor.Revision, grant
	}
	v, _ := strconv.Atoi(r.Revision)
	r.Revision = strconv.Itoa(v + 1)
	if _, err = tx.Exec(ctx, `UPDATE allowance_rounds SET snapshot=$2,next_check=$3 WHERE id=$1`, r.ID, r, now); err != nil {
		return r, err
	}
	action := "renew"
	if stop {
		action = "end"
	}
	if err = r.record(ctx, tx, actor.ID, action); err != nil {
		return r, err
	}
	return r, s.finish(ctx, tx, token, true)
}
