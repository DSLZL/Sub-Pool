package connection

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/estimation"
)

type weeklyWalletRecommendationRequest struct {
	ParticipantID string    `json:"participant_id"`
	RequestedAt   time.Time `json:"requested_at"`
}

type weeklyWalletRecommendationSnapshot struct {
	LastIssuance string                     `json:"last_issuance"`
	Result       WeeklyWalletRecommendation `json:"result"`
	Basis        weeklyIssuanceRecord       `json:"basis"`
	MoneyScale   int                        `json:"money_scale"`
}

func (s *Service) QueueWeeklyWalletRecommendation(ctx context.Context, token, participant string) (weeklyWalletRecommendationRequest, error) {
	out := weeklyWalletRecommendationRequest{ParticipantID: participant}
	if !managedID(participant) {
		return out, auth.ErrInput
	}
	tx, actor, err := s.begin(ctx, token, true)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	env, eligible, err := s.weeklyWalletGroupEnvironment(ctx, tx, participant, nil)
	if err != nil {
		return out, err
	}
	blocker := weeklyWalletRecalculationBlocker(env.policy, env.config)
	if blocker == "" && !eligible {
		blocker = "PARTICIPANT_OR_POOL_UNAVAILABLE"
	}
	if blocker != "" {
		return out, &auth.Failure{Status: http.StatusConflict, Code: "RECALCULATION_UNAVAILABLE", Reason: string(blocker)}
	}
	err = tx.QueryRow(ctx, `INSERT INTO weekly_wallet_recommendation_queue AS q
		(binding_id,actor_id,actor_revision,participant_revision,connection_revision,policy_revision,requested_at)
		VALUES($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT(binding_id) DO UPDATE SET actor_id=excluded.actor_id,actor_revision=excluded.actor_revision,
			participant_revision=excluded.participant_revision,connection_revision=excluded.connection_revision,policy_revision=excluded.policy_revision,
			requested_at=CASE WHEN (q.actor_id,q.actor_revision,q.participant_revision,q.connection_revision,q.policy_revision) =
				(excluded.actor_id,excluded.actor_revision,excluded.participant_revision,excluded.connection_revision,excluded.policy_revision)
				THEN q.requested_at ELSE GREATEST(excluded.requested_at,q.requested_at+interval '1 microsecond') END
		RETURNING requested_at`, env.member.Binding.ID, actor.ID, actor.Revision, env.member.Revision, env.config.Revision,
		env.policy.Revision, s.monitoringNow()).Scan(&out.RequestedAt)
	if err != nil {
		return out, err
	}
	out.RequestedAt = out.RequestedAt.UTC()
	_, err = audit.Record(ctx, tx, audit.Entry{ActorID: &actor.ID, Action: "wallet.weekly.recalculate", Outcome: "pending",
		TargetType: "participant", TargetID: participant, Revision: &env.member.Revision, SourceID: env.config.SourceID})
	if err != nil {
		return out, err
	}
	return out, s.finish(ctx, tx, token, true)
}

func weeklyWalletRecalculationBlocker(policy MonitoringConfig, c storedConfig) weeklyIssuanceBlock {
	if !policy.Enabled {
		return "MONITORING_DISABLED"
	}
	return walletSourceBlocker(c)
}

func (s *Service) processWeeklyWalletRecommendation(ctx context.Context) (bool, error) {
	release, err := s.Runtime.Enter(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorGeneration(ctx, tx); err != nil {
		return false, err
	}
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil || !policy.Enabled {
		return false, err
	}
	c, err := s.config(ctx, tx, false)
	if err != nil || weeklyWalletRecalculationBlocker(policy, c) != "" {
		return false, err
	}
	var participant, binding, participantRevision string
	var actor, revision *string
	var requested *time.Time
	err = tx.QueryRow(ctx, `SELECT p.id,b.id::text,p.revision::text,q.actor_id,q.actor_revision::text,q.requested_at
		FROM participants p JOIN participant_bindings b ON b.participant_id=p.id AND b.ended_at IS NULL AND b.source_id=$1
		LEFT JOIN weekly_wallet_recommendation_queue q ON q.binding_id=b.id AND q.participant_revision=p.revision
			AND q.connection_revision=$2 AND q.policy_revision=$3
		LEFT JOIN LATERAL (
 SELECT generated_at, snapshot #> '{result,issues}' AS issues FROM weekly_wallet_recommendations
			WHERE binding_id=b.id AND participant_revision=p.revision AND connection_revision=$2 AND policy_revision=$3
			ORDER BY generated_at DESC LIMIT 1
		) r ON true
WHERE p.enabled AND (q.requested_at IS NOT NULL OR r.generated_at IS NULL OR r.generated_at<=$4
 OR EXISTS (
  SELECT 1 FROM jsonb_array_elements(r.issues) issue
  JOIN usage_day_jobs j ON j.account_id=issue->>'account_id' AND j.source_id=$1 AND j.connection_revision=$2
  WHERE issue->>'reason'='usage_unavailable' AND j.state IN ('partial','complete') AND j.updated_at>r.generated_at))
			AND EXISTS (SELECT 1 FROM pool_contract_participants m JOIN pool_contracts pc ON pc.id=m.contract_id
				JOIN pools pool ON pool.id=pc.pool_id AND pool.revision=pc.revision
				WHERE m.participant_id=p.id AND m.binding_id=b.id AND pool.enabled AND pc.enabled)
		ORDER BY (q.requested_at IS NOT NULL) DESC,q.requested_at,r.generated_at NULLS FIRST,p.id LIMIT 1`,
		c.SourceID, c.Revision, policy.Revision, s.monitoringNow().Add(-time.Duration(policy.IntervalSeconds)*time.Second)).
		Scan(&participant, &binding, &participantRevision, &actor, &revision, &requested)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if actor != nil {
		_, err = s.auth.AuthorizeBackgroundAdmin(ctx, tx, *actor, *revision)
		if auth.BackgroundAuthorityLost(err) {
			_, err = tx.Exec(ctx, `DELETE FROM weekly_wallet_recommendation_queue WHERE binding_id=$1 AND requested_at=$2`, binding, requested)
			if err == nil {
				err = tx.Commit(ctx)
			}
			return true, err
		}
		if err != nil {
			return true, err
		}
	}
	env, eligible, err := s.weeklyWalletGroupEnvironment(ctx, tx, participant, nil)
	if err != nil || !eligible || weeklyWalletRecalculationBlocker(env.policy, env.config) != "" ||
		env.member.Binding.ID != binding || env.member.Revision != participantRevision {
		return false, err
	}
	claim, err := claimCollectorWork(ctx, tx, "weekly_wallet_recommendation", binding)
	if err != nil {
		return false, err
	}
	defer s.releaseCollectorClaim(ctx, claim)
	snapshot, err := s.computeWeeklyWalletRecommendation(ctx, tx, env)
	if err != nil {
		return true, err
	}
	period := ""
	if snapshot.Result.Proposal != nil {
		period = snapshot.Result.Proposal.PeriodEnd.UTC().Format(time.RFC3339Nano)
	}
	body, err := json.Marshal(snapshot)
	if err != nil {
		return true, err
	}
	if err = lockCollectorWork(withCollectorClaim(ctx, claim), tx); err != nil {
		return true, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO weekly_wallet_recommendations
		(binding_id,period_key,participant_revision,connection_revision,policy_revision,generated_at,snapshot)
		VALUES($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT(binding_id,period_key) DO UPDATE SET participant_revision=excluded.participant_revision,
		connection_revision=excluded.connection_revision,policy_revision=excluded.policy_revision,
		generated_at=excluded.generated_at,snapshot=excluded.snapshot`, binding, period, env.member.Revision,
		c.Revision, policy.Revision, s.monitoringNow(), body); err != nil {
		return true, err
	}
	if requested != nil {
		if _, err = tx.Exec(ctx, `DELETE FROM weekly_wallet_recommendation_queue WHERE binding_id=$1 AND requested_at=$2`, binding, requested); err != nil {
			return true, err
		}
	}
	return true, tx.Commit(ctx)
}

func (s *Service) computeWeeklyWalletRecommendation(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment) (weeklyWalletRecommendationSnapshot, error) {
	out := weeklyWalletRecommendationSnapshot{MoneyScale: estimation.MoneyScale, Result: WeeklyWalletRecommendation{
		ParticipantID: env.member.ID, Pool: &env.pools[0], State: "unavailable",
	}}
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(id),0)::text FROM weekly_wallet_issuances WHERE binding_id=$1`,
		env.member.Binding.ID).Scan(&out.LastIssuance); err != nil {
		return out, err
	}
	id, _, err := pendingWeeklyIssuance(ctx, tx, env.member)
	if err != nil {
		return out, err
	}
	if id != "" {
		out.Result.State = "pending"
		return out, nil
	}
	env.estimates = make(map[string]*weeklyWalletEstimate)
	candidate, err := s.weeklyIssuanceCandidate(ctx, tx, env, out.Result.Pool.ID, &weeklyWalletManual{preview: true})
	if err != nil {
		return out, err
	}
	entry, issues := candidate.entry, candidate.issues
	if err := queueWeeklySettlementDemands(ctx, tx, env.config, entry); err != nil {
		return out, err
	}
	out.Result.State, out.Result.Issues = entry.State, issues
	if entry.Issuance == nil {
		if entry.State == "waiting_estimate" || entry.State == "waiting_actual_cost" || entry.State == "cycle_conflict" {
			out.Result.Reference, err = s.readWeeklyWalletReference(ctx, tx, env)
		}
		return out, err
	}
	proposal, err := s.weeklyIssuanceProposal(ctx, tx, env, entry)
	if err != nil {
		return out, err
	}
	if entry.State == "reclaim_ready" && (proposal.Issuance.Reclaim == nil || proposal.Issuance.Reclaim.Amount == "0") {
		out.Result.State = "not_due"
		if proposal.Issuance.Reclaim == nil {
			out.Result.State = "balance_unavailable"
		}
		if len(issues) != 0 {
			out.Result.State = weeklyIssuanceWaitingState(issues)
			out.Result.Reference, err = s.readWeeklyWalletReference(ctx, tx, env)
		}
		if proposal.Issuance.Reclaim != nil && proposal.Issuance.Reclaim.Unverified {
			out.Result.State = "legacy_credit_unverified"
		}
		return out, err
	}
	out.Result.Proposal, out.Basis = proposal, entry.issuanceRecord
	if slices.ContainsFunc(issues, func(issue weeklyIssuanceIssue) bool { return issue.CycleConflict != nil }) {
		out.Result.Reference, err = s.readWeeklyWalletReference(ctx, tx, env)
	}
	return out, err
}

func (s *Service) weeklyIssuanceProposal(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, entry weeklyWalletEntry) (*weeklyWalletProposal, error) {
	read, err := latestWalletRead(ctx, tx, env.member.ID, env.member.Binding.ID, false)
	if err != nil {
		return nil, err
	}
	if read != nil && currentWalletSample(*read, env.config, env.member) && read.ReadAt != nil &&
		!entry.RecordedAt.Before(*read.ReadAt) && entry.RecordedAt.Sub(*read.ReadAt) <= time.Duration(env.policy.StaleAfterSeconds)*time.Second {
		entry.Issuance.Balance, entry.Issuance.Frozen = read.Balance.Value, read.FrozenBalance.Value
		if entry.calibration != nil && entry.Issuance.Balance != nil && entry.Issuance.Frozen != nil {
			proof, err := entry.calibration.readProtection(ctx, tx, env, *read.ReadAt)
			if err != nil {
				return nil, err
			}
			entry.Issuance.applyReclaim(entry.calibration, proof, nil)
		}
	}
	return &weeklyWalletProposal{PeriodEnd: entry.PeriodEnd, Delta: entry.Issuance.nativeDelta(), Issuance: entry.Issuance}, nil
}
