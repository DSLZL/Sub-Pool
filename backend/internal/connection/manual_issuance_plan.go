package connection

import (
	"context"
	"math/big"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/estimation"
)

type manualLine struct {
	weeklyWalletCycle
	Name           string     `json:"name"`
	PoolName       string     `json:"pool_name"`
	Share          string     `json:"share_percent"`
	Amount         string     `json:"amount"`
	Spent          *string    `json:"spent"`
	Reference      *string    `json:"reference"`
	ReferenceAt    *time.Time `json:"reference_at"`
	Confidence     string     `json:"confidence"`
	Samples        int        `json:"samples"`
	Previous       *string    `json:"previous"`
	PreviousAt     *time.Time `json:"previous_at"`
	PreviousReason string     `json:"previous_reason"`
}

type ManualIssuanceItem struct {
	manualTerms
	BatchID       string              `json:"batch_id"`
	RequestID     string              `json:"request_id"`
	ParticipantID string              `json:"participant_id"`
	Name          string              `json:"name"`
	CreatedAt     time.Time           `json:"created_at"`
	State         string              `json:"state"`
	Reason        string              `json:"reason"`
	Basis         string              `json:"basis,omitempty"`
	Replaces      string              `json:"replaces,omitempty"`
	ApplicationID string              `json:"application_id,omitempty"`
	IssuanceID    string              `json:"issuance_id,omitempty"`
	UsagePending  bool                `json:"usage_pending"`
	Lines         []manualLine        `json:"lines"`
	Issuance      *weeklyIssuancePlan `json:"issuance,omitempty"`
	Expected      string              `json:"expected_balance,omitempty"`
}

type manualWork struct {
	row       ManualIssuanceItem
	selection manualSelection
	proof     manualProof
}
type manualProof struct {
	RequestID string
	Terms     manualTerms
	Lines     []manualLine
	Origins   []string
	Usage     []weeklySettlementUsage
	Pending   bool
}

func (w *manualWork) manual(token string) *weeklyWalletManual {
	m := &weeklyWalletManual{token: token, basis: w.row.Basis, forced: w, selected: make(map[weeklyWalletAccountKey]bool)}
	for _, part := range w.selection.Targets {
		m.selected[part.weeklyWalletAccountKey] = true
	}
	if plan := w.row.Issuance; plan != nil && plan.Reclaim != nil {
		m.recoveries = plan.Reclaim.Recoveries
	}
	return m
}

func (w *manualWork) start(actor auth.Identity, env weeklyWalletGroupEnvironment, book weeklyIssuanceBook) error {
	v := w.selection
	if env.member.Binding.Identity == nil || v.ActorRevision != actor.Revision || v.SourceID != env.member.Binding.SourceID || v.BindingID != env.member.Binding.ID ||
		v.ParticipantRevision != env.member.Revision || v.ConnectionRevision != env.config.Revision {
		return weeklyIssuanceBlock("BASIS_CHANGED")
	}
	w.proof = manualProof{RequestID: w.row.RequestID, Terms: w.row.manualTerms, Lines: []manualLine{}}
	for _, p := range book {
		if !p.retry {
			w.proof.Origins = append(w.proof.Origins, p.origin)
		}
	}
	return nil
}

func (item weeklyIssuanceContribution) extra() bool {
	return item.ManualMode != "" && item.ManualMode != "advance" && item.ManualMode != "fixed"
}
func (item weeklyIssuanceContribution) gift() bool {
	return item.ManualMode == "gift" || item.ManualMode == "permanent"
}

func (book weeklyIssuanceBook) formalGross(base *weeklyIssuancePosition) *big.Rat {
	gross := weeklyWalletAmount(base.Gross)
	if gross == nil {
		return nil
	}
	for _, part := range book {
		if !part.retry && !part.ambiguous && part.ManualMode == "raise" && part.bindingID == base.bindingID &&
			part.weeklyWalletAccountKey == base.weeklyWalletAccountKey && part.phaseEnd().Equal(base.phaseEnd()) {
			gross.Add(gross, weeklyWalletAmount(part.Amount))
		}
	}
	return gross
}

func (w *manualWork) contribution(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, p weeklyWalletPool,
	poolName string, a storedAccount, units int64, book weeklyIssuanceBook, now time.Time) (*weeklyIssuanceContribution, error) {
	key := weeklyWalletAccountKey{p.ID, a.ID}
	idx := slices.IndexFunc(w.selection.Targets, func(t manualTarget) bool { return t.weeklyWalletAccountKey == key })
	if idx < 0 {
		return nil, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	target := w.selection.Targets[idx]
	line, settled, err := readManualLine(ctx, tx, env, p, poolName, a, units, target, book, now)
	if err != nil {
		return nil, err
	}
	mode := w.row.Mode
	cycle := line.weeklyWalletCycle
	evidence := env.estimates[a.ID]
	w.proof.Lines = append(w.proof.Lines, line)
	current := &w.proof.Lines[len(w.proof.Lines)-1]
	if settled != slices.Contains([]string{"week_extra", "raise", "permanent"}, mode) {
		if settled {
			return nil, weeklyIssuanceBlock("ALREADY_SETTLED")
		}
		return nil, weeklyIssuanceBlock("NOT_SETTLED")
	}
	switch w.row.Source {
	case "amount":
		current.Amount = usageDecimal(big.NewRat(target.Cents, 100))
	case "reference":
		if line.Reference == nil {
			return nil, weeklyIssuanceBlock("REFERENCE_UNAVAILABLE")
		}
		current.Amount = *line.Reference
	case "previous":
		if line.Previous == nil {
			return nil, weeklyIssuanceBlock("NO_PREVIOUS_FORMAL")
		}
		current.Amount = *line.Previous
	}
	if !validNativeDelta(current.Amount) {
		return nil, weeklyIssuanceBlock("AMOUNT_INVALID")
	}
	item := &weeklyIssuanceContribution{weeklyWalletCycle: cycle, Name: a.Name, Phase: "advance", ContractID: p.ContractID,
		Share: line.Share, Gross: current.Amount, ManualMode: mode, bindingID: env.member.Binding.ID}
	if mode == "fixed" {
		item.Phase = "settlement"
	}
	if mode == "advance" {
		item.additionalAdvance = len(book.advances(*item)) > 0
	}
	// A verified usage window is independent of whether an estimate qualified for formal settlement.
	if _, fixed := env.settlementCutoffs[key]; !fixed {
		req := weeklyWalletUsageRequest{weeklyWalletUsageKey{key, usageDayRange{cycle.Start, now}}, a}
		through, err := weeklyWalletCoveredThrough(ctx, tx, env.config, req)
		if err != nil {
			return nil, err
		}
		if through.After(cycle.Start) && !through.Before(now.Add(-time.Duration(env.policy.StaleAfterSeconds)*time.Second)) &&
			!through.Before(env.member.Binding.StartedAt) && !through.Before(evidence.view.Observation.At) {
			env.settlementCutoffs[key] = through
		}
	}
	usage, demand, err := readWeeklySettlementUsage(ctx, tx, env, cycle, a, p.ContractID, now)
	if err != nil {
		return nil, err
	}
	if usage == nil {
		w.proof.Pending = true
		if demand != nil && w.row.State == "draft" {
			if err := queueWeeklySettlementDemands(ctx, tx, env.config, weeklyWalletEntry{RecordedAt: now, settlementDemands: []weeklySettlementDemand{*demand}}); err != nil {
				return nil, err
			}
		}
		if mode != "advance" || w.row.Source != "amount" {
			return nil, weeklyIssuanceBlock("USAGE_UNAVAILABLE")
		}
	} else {
		current.Spent = &usage.Spent
		if mode == "fixed" {
			item.settlementUsage = usage
		}
		w.proof.Usage = append(w.proof.Usage, *usage)
	}
	return item, nil
}

func readManualLine(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, p weeklyWalletPool, poolName string, a storedAccount, units int64, target manualTarget, book weeklyIssuanceBook, now time.Time) (manualLine, bool, error) {
	key := target.weeklyWalletAccountKey
	if target.PoolRevision != p.Revision || target.ContractID != p.ContractID || target.Units != units ||
		!a.SourceCurrent || !a.ConnectionAvailable || a.IdentityState != "verified" || a.ObservedConnectionRevision != env.config.Revision || a.Read.State != "available" {
		return manualLine{}, false, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	evidence, err := env.weeklyEstimate(ctx, tx, a, now)
	if err != nil {
		return manualLine{}, false, err
	}
	if !evidence.view.activeCycle(now) {
		return manualLine{}, false, weeklyIssuanceBlock("CYCLE_UNAVAILABLE")
	}
	cycle, conflict, err := resolveWeeklyWalletCycle(ctx, tx, env, a, p, evidence.view, book)
	if err != nil {
		return manualLine{}, false, err
	}
	if conflict != nil || now.Before(cycle.Start) || !now.Before(cycle.End) {
		return manualLine{}, false, weeklyIssuanceBlock("CYCLE_UNAVAILABLE")
	}
	settled := false
	line := manualLine{weeklyWalletCycle: cycle, Name: a.Name, PoolName: poolName, Share: sharePercent(units), Amount: "0", PreviousReason: "NO_PREVIOUS_FORMAL"}
	for i := range book {
		part := &book[i]
		if part.retry || part.weeklyWalletAccountKey != key {
			continue
		}
		if part.phaseEnd().Equal(cycle.phaseEnd()) {
			if part.ambiguous || part.bindingID != env.member.Binding.ID || part.recoveryUnverified {
				return manualLine{}, false, weeklyIssuanceBlock("BASIS_CHANGED")
			}
			if part.Phase == "settlement" {
				settled = true
			}
		} else if part.Phase == "settlement" && !part.ambiguous && part.bindingID == env.member.Binding.ID && cycle.Start.Sub(part.End).Abs() <= nativeResetDrift {
			if gross := book.formalGross(part); gross != nil && gross.Sign() > 0 {
				value := usageDecimal(estimation.TruncateMoney(gross))
				at := part.recordedAt.UTC()
				line.Previous, line.PreviousAt, line.PreviousReason = &value, &at, ""
			}
		}
	}
	ref := weeklyWalletReferenceAccount{Reason: "waiting_estimate"}
	capacity, err := readWeeklyWalletReferenceAccount(ctx, tx, env.config, a, evidence, &ref)
	if err != nil {
		return manualLine{}, false, err
	}
	line.ReferenceAt, line.Confidence, line.Samples = ref.BasisAt, ref.Reason, ref.Samples
	if evidence.view.stale(env.policy, now) {
		line.Confidence = "source_stale"
	} else if capacity != nil {
		value := usageDecimal(estimation.TruncateMoney(capacity.Mul(capacity, big.NewRat(units, shareTotal))))
		if value != "0" {
			line.Reference = &value
		}
	}
	return line, settled, nil
}

func (s *Service) quoteManualWallet(ctx context.Context, tx pgx.Tx, token string, w *manualWork) error {
	row := &w.row
	manual := w.manual(token)
	env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, row.ParticipantID, manual)
	if err != nil {
		return err
	}
	if !active {
		return weeklyIssuanceEnvironmentBlocker(env)
	}
	if id, _, err := pendingWeeklyIssuance(ctx, tx, env.member); err != nil {
		return err
	} else if id != "" {
		row.ApplicationID = id
		return weeklyIssuanceBlock("PENDING_ADJUSTMENT")
	}
	candidate, err := s.weeklyIssuanceCandidate(ctx, tx, env, w.selection.Targets[0].PoolID, manual)
	if err != nil {
		return err
	}
	entry := candidate.entry
	if block := s.weeklyIssuanceCandidateBlocker(entry, ""); block != "" {
		return block
	}
	c := env.config
	kind, secret, err := s.decrypt(c)
	if err != nil {
		return err
	}
	plan := entry.Issuance
	before, frozen, verified := s.boundWalletFields(ctx, c, kind, secret, env.member.Binding.UpstreamUserID, env.member.Binding.Identity)
	if !verified || before == nil || frozen == nil {
		return weeklyIssuanceBlock("WALLET_FIELDS_UNVERIFIED")
	}
	plan.Balance, plan.Frozen = before, frozen
	if entry.calibration != nil {
		proof, err := entry.calibration.readProtection(ctx, tx, env, entry.RecordedAt)
		if err != nil {
			return err
		}
		if err = s.verifyWeeklyReclaimLedger(ctx, tx, c, kind, secret, env.member, proof); err != nil {
			return err
		}
		if !plan.applyReclaim(entry.calibration, proof, nil) {
			return weeklyIssuanceBlock("ISSUANCE_PLAN_UNAVAILABLE")
		}
	}
	delta := weeklyWalletAmount(plan.nativeDelta())
	if block := s.weeklyWalletWriteBlocker(ctx, c, kind, secret, delta.Sign() > 0); block != "" {
		return block
	}
	row.Expected = usageDecimal(new(big.Rat).Add(weeklyWalletAmount(*before), delta))
	row.Issuance, row.Basis, row.State = plan, entry.basis, "ready"
	return nil
}

func (w *manualWork) matchesBalance(balance, frozen *string) bool {
	plan := w.row.Issuance
	return balance != nil && frozen != nil && plan != nil && plan.Balance != nil && plan.Frozen != nil && *balance == *plan.Balance && *frozen == *plan.Frozen
}
