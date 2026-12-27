package connection

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/estimation"
	"sub-pool/backend/internal/identifier"
)

type correctionInput struct {
	Record string `json:"record"`
	Origin string `json:"origin"`
	Amount string `json:"amount"`
	Reason string `json:"reason"`
}

// Each supplementary payment has its own confirmation time and ledger. Never increase the original credit.
func readCorrectedCredits(ctx context.Context, tx pgx.Tx, member Participant, book weeklyIssuanceBook, recovered map[string][]weeklyRecoveryReceipt) (weeklyIssuanceBook, error) {
	rows, err := tx.Query(ctx, `SELECT c.id,c.kind,c.amount::text,c.recorded_at,x.recorded_at,x.snapshot#>>'{details,native_adjustment,ledger_id}',
		CASE WHEN c.snapshot#>>'{original,phase}'='reclaim' THEN c.snapshot#>>'{original,evidence,0}' ELSE c.origin END
		FROM wallet_corrections c JOIN participant_bindings b ON b.id=c.binding_id
		JOIN wallet_application_requests r ON r.id=c.application_id AND r.binding_id=b.id
		JOIN LATERAL(SELECT recorded_at,snapshot FROM wallet_application_results WHERE application_id=r.id ORDER BY id DESC LIMIT 1)x ON true
		WHERE b.source_id=$1 AND b.upstream_user_id=$2::text::bigint AND (`+walletApplicationResolvedSQL+`)
		AND x.snapshot->>'state'='applied' ORDER BY c.recorded_at,c.id`, member.Binding.SourceID, member.Binding.UpstreamUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, kind, amount, origin, ledger string
		var at, confirmed time.Time
		if err = rows.Scan(&id, &kind, &amount, &at, &confirmed, &ledger, &origin); err != nil {
			return nil, err
		}
		if kind == "recover" {
			recovered[origin] = append(recovered[origin], weeklyRecoveryReceipt{at, amount})
			continue
		}
		for i := range book {
			base := &book[i]
			if base.origin != origin {
				continue
			}
			if base.retry {
				base.retry, base.ambiguous = false, false
				base.ledgerID, base.confirmedAt, base.recordedAt = ledger, &confirmed, at
				base.Amount = amount
				break
			}
			part := weeklyIssuanceContribution{weeklyWalletCycle: base.weeklyWalletCycle, bindingID: base.bindingID, Amount: amount, Phase: "advance", ManualMode: "week_extra"}
			if base.gift() {
				part.ManualMode = "gift"
			} else if base.Phase == "advance" && !base.extra() {
				part.ManualMode = "advance"
			}
			book = append(book, weeklyIssuancePosition{weeklyIssuanceContribution: part, origin: "correction:" + id, ledgerID: ledger, recordedAt: at, confirmedAt: &confirmed})
			break
		}
	}
	return book, rows.Err()
}

type correctionConfirm struct {
	correctionInput
	ID    string `json:"id"`
	Basis string `json:"basis"`
	Debit bool   `json:"debit"`
}
type correctionPreview struct {
	correctionInput
	ID        string             `json:"id"`
	Basis     string             `json:"basis"`
	Kind      string             `json:"kind"`
	Limit     string             `json:"limit"`
	Original  reconciliationLine `json:"original"`
	Balance   string             `json:"balance,omitempty"`
	Frozen    string             `json:"frozen,omitempty"`
	Protected string             `json:"protected,omitempty"`
	Cutoff    *time.Time         `json:"usage_cutoff,omitempty"`
	Captures  []string           `json:"captures,omitempty"`
}
type correctionWork struct {
	preview correctionPreview
	row     reconciliationEntry
	env     weeklyWalletGroupEnvironment
	grant   string
}

func findCorrection(ctx context.Context, tx pgx.Tx, actor string, in correctionConfirm) (correctionReceipt, error) {
	var out correctionReceipt
	var saved correctionPreview
	err := tx.QueryRow(ctx, `SELECT c.snapshot,c.id,c.recorded_at,c.actor_id,c.kind,c.amount::text,coalesce(c.application_id::text,''),
 CASE WHEN c.kind='waive' THEN 'applied' WHEN `+walletApplicationSnapshotSQL+`->>'dispatch_state'='not_dispatched' THEN 'not_dispatched'
 ELSE `+walletApplicationSnapshotSQL+`->>'state' END,coalesce(`+walletApplicationSnapshotSQL+`#>>'{details,native_adjustment,ledger_id}','')
 FROM wallet_corrections c LEFT JOIN wallet_application_requests r ON r.id=c.application_id WHERE c.id=$1`, in.ID).
		Scan(&saved, &out.ID, &out.At, &out.Actor, &out.Kind, &out.Amount, &out.Application, &out.State, &out.Ledger)
	if err != nil {
		return out, err
	}
	if actor != out.Actor || saved.correctionInput != in.correctionInput || saved.Basis != in.Basis || out.Kind == "recover" && !in.Debit {
		return correctionReceipt{}, auth.ErrConflict
	}
	out.At, out.Reason = out.At.UTC(), saved.Reason
	return out, nil
}

func (s *Service) previewCorrection(ctx context.Context, token string, in correctionInput) (correctionPreview, error) {
	tx, actor, err := s.manualSession(ctx, token)
	if err != nil {
		return correctionPreview{}, err
	}
	defer tx.Rollback(ctx)
	id, err := identifier.New()
	if err != nil {
		return correctionPreview{}, err
	}
	work, err := s.readCorrection(ctx, tx, actor, in, id)
	if err != nil {
		return correctionPreview{}, err
	}
	return work.preview, s.finish(ctx, tx, token, true)
}

func (s *Service) readCorrection(ctx context.Context, tx pgx.Tx, actor auth.Identity, in correctionInput, id string) (correctionWork, error) {
	var work correctionWork
	if _, ok := manualCents(in.Amount); !ok || in.Record == "" || len(in.Record) > 160 || in.Origin == "" || len(in.Origin) > 160 ||
		strings.TrimSpace(in.Reason) == "" || strings.IndexFunc(in.Reason, unicode.IsControl) >= 0 || len(in.Reason) > 512 {
		return work, auth.ErrInput
	}
	page, err := readReconciliation(ctx, tx, reconciliationQuery{WalletApplicationQuery: WalletApplicationQuery{Limit: 1}}, in.Record, s.monitoringNow())
	if err != nil {
		return work, err
	}
	if len(page.Entries) != 1 {
		return work, auth.ErrNotFound
	}
	work.row = page.Entries[0]
	p := &work.preview
	for _, l := range work.row.Lines {
		if l.Origin == in.Origin {
			p.Original = l
			break
		}
	}
	if p.Original.Action == "" {
		return work, auth.ErrConflict
	}
	p.ID, p.correctionInput, p.Kind, p.Limit = id, in, p.Original.Action, p.Original.Remaining
	if p.Kind != "waive" {
		if err = s.correctionLimit(ctx, tx, &work, ""); err != nil {
			return work, err
		}
	}
	raw, err := json.Marshal([]any{actor.ID, actor.Revision, p, work.row.Binding, work.row.Source, work.row.Application, work.row.Ledger, work.row.Net,
		work.env.config.Revision, work.env.member.Revision, work.grant})
	if err != nil {
		return work, err
	}
	p.Basis = fmt.Sprintf("%x", sha256.Sum256(raw))
	return work, nil
}

func (s *Service) correctionLimit(ctx context.Context, tx pgx.Tx, w *correctionWork, own string) error {
	p, l := &w.preview, w.preview.Original
	env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, w.row.Participant, nil)
	if err != nil {
		return err
	}
	if !active || env.member.Binding.ID != w.row.Binding || env.member.Binding.SourceID != w.row.Source || env.member.Binding.Identity == nil {
		return auth.ErrConflict
	}
	c := env.config
	if pending, _, err := pendingWeeklyIssuance(ctx, tx, env.member); err != nil {
		return err
	} else if pending != "" && pending != own {
		return auth.ErrConflict
	}
	grant, reason, err := s.writeGrant(ctx, tx, c, writeWallet, false)
	if err != nil {
		return err
	}
	if reason != "" {
		return auth.ErrConflict
	}
	w.env, w.grant = env, grant
	kind, secret, err := s.decrypt(c)
	if err != nil {
		return err
	}
	network := allowUpstreamWait(ctx)
	if block := s.weeklyWalletWriteBlocker(network, c, kind, secret, p.Kind == "credit"); block != "" {
		return auth.ErrConflict
	}
	before, frozen, verified := s.boundWalletFields(network, c, kind, secret, env.member.Binding.UpstreamUserID, env.member.Binding.Identity)
	if !verified || before == nil || frozen == nil {
		return auth.ErrConflict
	}
	p.Balance, p.Frozen = *before, *frozen
	if p.Kind == "credit" {
		return nil
	}
	p.Limit = "0"
	if !env.policy.UsageEnabled {
		return nil
	}
	account, err := readManaged(ctx, tx, l.Account, c, false)
	if err != nil {
		return err
	}
	if !account.SourceCurrent || account.IdentityState != "verified" || account.ObservedConnectionRevision != c.Revision {
		return auth.ErrConflict
	}
	now := s.monitoringNow().UTC()
	evidence, err := allowanceEvidence(ctx, tx, env, account, l.Pool, l.End.Add(-nativeWeek), now, false)
	if _, blocked := errors.AsType[weeklyIssuanceBlock](err); blocked {
		return nil
	}
	if err != nil {
		return err
	}
	p.Captures = evidence.captures
	cutoff := evidence.cutoff.UTC()
	p.Cutoff = &cutoff
	origin := l.Origin
	if l.Phase == "reclaim" && len(l.Evidence) > 0 {
		origin = l.Evidence[0]
	}
	for _, credit := range evidence.credits {
		if credit.id != origin || credit.round != "" || credit.ledger == "" || credit.remaining.Sign() <= 0 || credit.confirmed.After(evidence.cutoff) {
			continue
		}
		protected := new(big.Rat).Add(&evidence.normal, &evidence.other)
		protected.Sub(protected, credit.remaining)
		p.Protected = usageDecimal(protected)
		proof := weeklyIssuanceReclaim{Protected: p.Protected, Credits: []weeklyReclaimCredit{{LedgerID: credit.ledger, Limit: usageDecimal(credit.remaining)}}}
		if err = s.verifyWeeklyReclaimLedger(ctx, tx, c, kind, secret, env.member, &proof); err != nil {
			return err
		}
		available := new(big.Rat).Sub(weeklyWalletAmount(*before), weeklyWalletAmount(*frozen))
		available.Sub(available, protected)
		safe := minWeeklyAmount(available, weeklyWalletAmount(proof.Credits[0].Limit))
		if safe.Sign() > 0 {
			p.Limit = usageDecimal(estimation.TruncateMoney(minWeeklyAmount(safe, weeklyWalletAmount(l.Remaining))))
		}
	}
	return nil
}

func (s *Service) applyCorrection(ctx context.Context, token string, in correctionConfirm) (correctionReceipt, error) {
	var result correctionReceipt
	if !managedID(in.ID) || len(in.Basis) != 64 {
		return result, auth.ErrInput
	}
	tx, actor, err := s.manualSession(ctx, token)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	if err = lockWallet(ctx, tx, "correction:"+in.ID); err != nil {
		return result, err
	}
	if saved, err := findCorrection(ctx, tx, actor.ID, in); !errors.Is(err, pgx.ErrNoRows) {
		return saved, err
	}
	// Serialize with weekly issuance, even for a local waiver that has no native request.
	page, err := readReconciliation(ctx, tx, reconciliationQuery{WalletApplicationQuery: WalletApplicationQuery{Limit: 1}}, in.Record, s.monitoringNow())
	if err != nil {
		return result, err
	}
	if len(page.Entries) != 1 {
		return result, auth.ErrConflict
	}
	orig := page.Entries[0]
	var user string
	if err = tx.QueryRow(ctx, `SELECT upstream_user_id::text FROM participant_bindings WHERE id=$1`, orig.Binding).Scan(&user); err != nil {
		return result, err
	}
	for _, key := range []string{orig.Participant, nativeWalletLockKey(orig.Source, user)} {
		if err = lockWallet(ctx, tx, key); err != nil {
			return result, err
		}
	}
	w, err := s.readCorrection(ctx, tx, actor, in.correctionInput, in.ID)
	if err != nil {
		return result, err
	}
	p := w.preview
	if p.Basis != in.Basis || weeklyWalletAmount(in.Amount).Cmp(weeklyWalletAmount(p.Limit)) > 0 || p.Kind == "recover" && !in.Debit {
		return result, auth.ErrConflict
	}
	now := s.monitoringNow().UTC().Truncate(time.Microsecond)
	result = correctionReceipt{ID: in.ID, Actor: actor.ID, Kind: p.Kind, Amount: in.Amount, Reason: in.Reason, At: now, State: "applied"}
	var out WalletApplication
	if p.Kind == "waive" {
		var pending bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet_application_requests r WHERE r.binding_id=$1 AND `+walletApplicationObligationSQL+`)`, w.row.Binding).Scan(&pending)
		if err != nil {
			return result, err
		}
		if pending {
			return result, auth.ErrConflict
		}
	} else {
		plan := &weeklyIssuancePlan{Amount: in.Amount, Balance: &p.Balance, Frozen: &p.Frozen}
		if p.Kind == "recover" {
			free := new(big.Rat).Sub(weeklyWalletAmount(p.Balance), weeklyWalletAmount(p.Frozen))
			plan.Amount, plan.Target = "0", usageDecimal(free.Sub(free, weeklyWalletAmount(p.Amount)))
			plan.Delta = "-" + p.Amount
			plan.Reclaim = &weeklyIssuanceReclaim{Amount: p.Amount}
		}
		entry := weeklyWalletEntry{RecordedAt: now, basis: in.Basis, Issuance: plan}
		entry.issuanceRecord.Manual = &manualProof{RequestID: in.ID}
		out, err = makeWeeklyIssuanceIntent(ctx, tx, actor.ID, w.env.config, w.env.member, entry)
		if err != nil {
			return result, err
		}
		result.Application, result.State = out.ID, "pending"
	}
	_, err = tx.Exec(ctx, `INSERT INTO wallet_corrections(id,origin,actor_id,binding_id,recorded_at,kind,amount,application_id,snapshot)
 VALUES($1,$2,$3,$4,$5,$6,$7,NULLIF($8,'')::bigint,$9)`, in.ID, in.Origin, actor.ID, w.row.Binding, now, p.Kind, in.Amount, result.Application, p)
	if err != nil {
		return result, err
	}
	outcome := "pending"
	if p.Kind == "waive" {
		outcome = "succeeded"
	}
	if _, err = audit.Record(ctx, tx, audit.Entry{OperationID: "correction:" + in.ID, ActorID: &actor.ID, Action: "wallet.correction." + p.Kind,
		TargetType: "wallet_correction", TargetID: in.ID, SourceID: &w.row.Source, Outcome: outcome}); err != nil {
		return result, err
	}
	if err = s.finish(ctx, tx, token, true); err != nil || p.Kind == "waive" {
		return result, err
	}
	return s.sendCorrection(ctx, token, w, out, result)
}

func (s *Service) sendCorrection(ctx context.Context, token string, w correctionWork, out WalletApplication, result correctionReceipt) (correctionReceipt, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	if err = lockWallet(ctx, tx, out.ParticipantID); err != nil {
		return result, err
	}
	c := w.env.config
	if err = checkWeeklyWalletReceiptScope(ctx, tx, c, out); err != nil {
		return result, err
	}
	out.State, out.DispatchState, out.Reason = "rejected", "not_dispatched", "NATIVE_WALLET_PRECONDITION_CHANGED"
	current := w
	err = s.correctionLimit(ctx, tx, &current, out.ID)
	if err != nil && !errors.Is(err, auth.ErrConflict) {
		return result, err
	}
	sent := false
	if err == nil && current.grant == w.grant && current.env.config.Revision == c.Revision && current.env.member.Revision == w.env.member.Revision &&
		current.preview.Limit == w.preview.Limit && current.preview.Balance == w.preview.Balance && current.preview.Frozen == w.preview.Frozen &&
		current.preview.Protected == w.preview.Protected && slices.Equal(current.preview.Captures, w.preview.Captures) &&
		(w.preview.Cutoff == nil || current.preview.Cutoff != nil && current.preview.Cutoff.Equal(*w.preview.Cutoff)) {
		kind, secret, err := s.decrypt(c)
		if err != nil {
			return result, err
		}
		sent, err = s.dispatchNativeWalletAdjustment(allowUpstreamWait(ctx), tx, c, kind, secret, w.grant, &out, func() (bool, error) {
			actor, err := s.auth.AuthorizeAdminSession(ctx, tx, token)
			if auth.BackgroundAuthorityLost(err) {
				return false, nil
			}
			return actor.ID == result.Actor, err
		})
		if err != nil {
			return result, err
		}
	}
	if sent {
		out.State, out.DispatchState, out.Reason = "unknown", "unknown", "NATIVE_WALLET_WRITE_UNCONFIRMED"
	}
	out.Details.Reasons = []string{out.Reason}
	if err = saveWalletApplicationResult(ctx, tx, &out, result.Actor, ""); err != nil {
		return result, err
	}
	if err = tx.Commit(ctx); err != nil {
		return result, err
	}
	result.State = "not_dispatched"
	if sent {
		result.State = "unknown"
		checked, err := s.observeWeeklyIssuance(ctx, c, out, result.Actor, "", token)
		if err != nil {
			return result, err
		}
		result.State = checked.State
		result.Ledger = checked.Details.NativeAdjustment.LedgerID
	}
	return result, nil
}
