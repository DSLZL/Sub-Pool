package connection

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/estimation"
)

func (s *Service) GetWeeklyWalletRecommendation(ctx context.Context, token, participant string) (WeeklyWalletRecommendation, error) {
	out := WeeklyWalletRecommendation{ParticipantID: participant, State: "unavailable"}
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
	if eligible {
		out, err = s.readSavedWeeklyWalletRecommendation(ctx, tx, env, actor)
		if err != nil {
			return out, err
		}
	}
	return out, s.finish(ctx, tx, token, true)
}

func (s *Service) readSavedWeeklyWalletRecommendation(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, actor auth.Identity) (WeeklyWalletRecommendation, error) {
	out := WeeklyWalletRecommendation{ParticipantID: env.member.ID, Pool: &env.pools[0], State: "unavailable"}
	args := []any{env.member.Binding.ID, env.member.Revision, env.config.Revision, env.policy.Revision}
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM weekly_wallet_recommendation_queue
		WHERE binding_id=$1 AND participant_revision=$2 AND connection_revision=$3 AND policy_revision=$4)`, args...).Scan(&out.Queued)
	if err != nil {
		return out, err
	}
	pending, _, err := pendingWeeklyIssuance(ctx, tx, env.member)
	if err != nil || pending != "" {
		if pending != "" {
			out.State = "pending"
		}
		return out, err
	}
	var body []byte
	var generated time.Time
	var lastIssuance, connectionRevision string
	err = tx.QueryRow(ctx, `SELECT snapshot,generated_at,connection_revision::text,
		(SELECT COALESCE(MAX(id),0)::text FROM weekly_wallet_issuances WHERE binding_id=$1)
		FROM weekly_wallet_recommendations
		WHERE binding_id=$1 AND participant_revision=$2 AND policy_revision=$4
		ORDER BY (connection_revision=$3) DESC,generated_at DESC LIMIT 1`, args...).
		Scan(&body, &generated, &connectionRevision, &lastIssuance)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var saved weeklyWalletRecommendationSnapshot
	if err = json.Unmarshal(body, &saved); err != nil {
		return out, err
	}
	generated = generated.UTC()
	out.GeneratedAt = &generated
	now := s.monitoringNow()
	if saved.Result.ParticipantID != env.member.ID || saved.Result.Pool == nil || saved.Result.Pool.ID != out.Pool.ID ||
		saved.LastIssuance != lastIssuance || saved.Result.State == "pending" ||
		now.Sub(generated) > time.Duration(env.policy.StaleAfterSeconds)*time.Second {
		out.State = "stale"
		return out, nil
	}
	if proposal := saved.Result.Proposal; proposal != nil {
		if saved.MoneyScale != estimation.MoneyScale || saved.Basis.SettlementVersion != weeklySettlementVersion {
			out.State = "stale"
			return out, nil
		}
		current, err := weeklyWalletProposalCurrent(ctx, tx, now, proposal, saved.Basis.Authority)
		if err != nil {
			return out, err
		}
		if !current {
			out.State = "stale"
			return out, nil
		}
		proposal.Basis, proposal.BlockedReason = nil, ""
		funded := proposal.Issuance.Amount != "0" || saved.Basis.Calibration != nil
		if funded {
			credit := weeklyWalletAmount(proposal.Issuance.nativeDelta()).Sign() > 0
			proposal.BlockedReason, err = s.weeklyWalletFundedBlocker(ctx, tx, env, saved.Basis.WalletGrant, now, credit)
			if err != nil {
				return out, err
			}
		}
		if proposal.BlockedReason == "" && (connectionRevision != env.config.Revision ||
			!funded && saved.Basis.WalletGrant != "") {
			proposal.BlockedReason = "BASIS_CHANGED"
		}
		if proposal.BlockedReason == "" && len(saved.Basis.Authority) == 0 {
			proposal.BlockedReason = "ISSUANCE_PLAN_UNAVAILABLE"
		}
		if proposal.BlockedReason == "" {
			for i := range saved.Basis.Authority {
				saved.Basis.Authority[i].ActorID = actor.ID
				saved.Basis.Authority[i].ActorRevision = actor.Revision
			}
			basis, err := weeklyIssuanceBasis(env, out.Pool.ID, saved.Basis, proposal.Issuance, true)
			if err != nil {
				return out, err
			}
			proposal.Basis = &basis
			if reclaim := proposal.Issuance.Reclaim; reclaim != nil && reclaim.Amount != "0" {
				expires := generated.Add(time.Duration(env.policy.StaleAfterSeconds) * time.Second)
				proposal.ReclaimConfirmation, err = s.sealWeeklyReclaim(env.member.Binding.SourceID, basis, proposal.Issuance, saved.LastIssuance, expires)
				if err != nil {
					return out, err
				}
			}
		}
	}
	saved.Result.GeneratedAt, saved.Result.Queued = out.GeneratedAt, out.Queued
	saved.Result.Pool = out.Pool
	return saved.Result, nil
}

func weeklyWalletCreditOnlyBlock(reason weeklyIssuanceBlock) bool {
	switch reason {
	case "AFFILIATE_REBATE_ACTIVE", "AFFILIATE_SETTINGS_UNVERIFIED", "SETTINGS_UNREADABLE":
		return true
	default:
		return false
	}
}

func (s *Service) weeklyWalletFundedBlocker(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, savedGrant string, now time.Time, credit bool) (weeklyIssuanceBlock, error) {
	grant, reason, err := s.writeGrant(ctx, tx, env.config, writeWallet, false)
	if err != nil || reason != "" {
		return weeklyIssuanceBlock(reason), err
	}
	preflight, err := s.weeklyWalletPreflightView(ctx, tx, env.config, env.policy)
	if err != nil {
		return "", err
	}
	if preflight.BlockedReason != nil && (credit || !weeklyWalletCreditOnlyBlock(*preflight.BlockedReason)) {
		return *preflight.BlockedReason, nil
	}
	if grant != savedGrant {
		return "BASIS_CHANGED", nil
	}
	read, err := latestWalletRead(ctx, tx, env.member.ID, env.member.Binding.ID, false)
	if err != nil {
		return "", err
	}
	if read == nil || !currentWalletSample(*read, env.config, env.member) || read.ReadAt == nil ||
		now.Before(*read.ReadAt) || now.Sub(*read.ReadAt) > time.Duration(env.policy.StaleAfterSeconds)*time.Second ||
		read.Read.State != "available" || read.FieldAuthority.State != "available" ||
		read.Balance.Value == nil || read.FrozenBalance.Value == nil {
		return "WALLET_FIELDS_UNVERIFIED", nil
	}
	return "", nil
}

func weeklyWalletProposalCurrent(ctx context.Context, tx pgx.Tx, now time.Time, proposal *weeklyWalletProposal, proof []weeklyIssuanceAuthority) (bool, error) {
	if proposal.Issuance == nil || len(proposal.Issuance.Contributions) != 0 && now.After(proposal.PeriodEnd) {
		return false, nil
	}
	for _, item := range proposal.Issuance.Contributions {
		if now.Before(item.Start) || !now.Before(item.End) {
			return false, nil
		}
	}
	if proposal.Issuance.Reclaim != nil {
		for _, cycle := range proposal.Issuance.Reclaim.Cycles {
			if now.Before(cycle.Start) || !now.Before(cycle.End) {
				return false, nil
			}
		}
	}
	// A proposal can be shown without the write grant. The caller only binds a
	// submission basis when the persisted proof and the current grant agree.
	if len(proof) == 0 {
		return true, nil
	}
	body, err := json.Marshal(proof)
	if err != nil {
		return false, err
	}
	var current bool
	err = tx.QueryRow(ctx, `SELECT NOT EXISTS (
		SELECT 1 FROM jsonb_to_recordset($1::jsonb) AS evidence(pool_id text,pool_revision bigint,contract_id bigint,
			control_revision bigint,account_id text,account_revision bigint)
		LEFT JOIN pools p ON p.id=evidence.pool_id AND p.revision=evidence.pool_revision AND p.enabled
			AND COALESCE((p.weekly_wallet->>'revision')::bigint,1)=evidence.control_revision
		LEFT JOIN pool_contracts pc ON pc.id=evidence.contract_id AND pc.pool_id=p.id AND pc.revision=p.revision AND pc.enabled
		LEFT JOIN managed_accounts a ON a.id=evidence.account_id AND a.revision=evidence.account_revision
			AND a.monitoring AND a.identity_state='verified' AND a.source_mode='passive'
		WHERE pc.id IS NULL OR a.id IS NULL
	)`, body).Scan(&current)
	return current, err
}
