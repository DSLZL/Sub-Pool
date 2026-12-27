package connection

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/identifier"
)

type weeklyWalletPlan struct {
	Gross         string  `json:"gross"`
	Spent         string  `json:"spent"`
	OpeningDebt   string  `json:"opening_debt"`
	Debt          string  `json:"debt"`
	BalanceBefore string  `json:"balance_before"`
	Target        string  `json:"target"`
	ContractID    string  `json:"contract_id"`
	EstimateID    *string `json:"estimate_id"`
	SharePercent  string  `json:"share_percent,omitempty"`
}

type weeklyWalletManual struct {
	forced              *manualWork
	selected            map[weeklyWalletAccountKey]bool
	token, basis        string
	cutoff              *time.Time
	preview             bool
	reclaimConfirmation string
	reclaimExpires      time.Time
	recoveries          []weeklyIssuanceOffset
	previewPool         string
	previewShares       map[weeklyWalletShareKey]weeklyWalletShare
}

func weeklyWalletAmount(value string) *big.Rat {
	v, _ := new(big.Rat).SetString(value)
	return v
}

func previousWeeklyWallet(ctx context.Context, tx pgx.Tx, p weeklyWalletPool, member Participant, finalized bool) (*weeklyWalletEntry, error) {
	var out weeklyWalletEntry
	err := tx.QueryRow(ctx, `SELECT w.id::text,w.phase,w.period_end,w.snapshot FROM weekly_wallet_allocations w
	 LEFT JOIN wallet_application_requests r ON r.id=w.application_id
	 WHERE w.pool_id=$1 AND w.account_id=$2 AND w.binding_id=$3 AND (NOT $4 OR w.phase='settlement')
	  AND (w.application_id IS NULL OR `+walletApplicationSnapshotSQL+`->>'state'='applied')
	 ORDER BY w.id DESC LIMIT 1`, p.ID, p.AccountID, member.Binding.ID, finalized).Scan(&out.ID, &out.Phase, &out.PeriodEnd, &out.Plan)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &out, err
}

const weeklyWalletWorkerPools = `p.enabled AND (p.weekly_wallet->>'enabled'='true' OR p.weekly_wallet->>'auto_allocate'='true' OR p.weekly_wallet->>'calibrate_balance'='true')`

// Each candidate covers all of the member's currently authorized pools.
func (s *Service) processWeeklyWallet(ctx context.Context, after string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := s.Runtime.Enter(ctx)
	if err != nil {
		return after, err
	}
	defer release()
	var member string
	err = s.pool.QueryRow(ctx, `SELECT DISTINCT m.participant_id FROM pools p
	 JOIN pool_contracts c ON c.pool_id=p.id AND c.revision=p.revision
	 JOIN pool_contract_participants m ON m.contract_id=c.id
	 JOIN participants x ON x.id=m.participant_id AND x.enabled AND x.deleted_at IS NULL
 JOIN participant_bindings b ON b.id=m.binding_id AND b.ended_at IS NULL AND b.source_id=c.source_id
 JOIN connection_config cfg ON cfg.singleton AND cfg.source_id=c.source_id
 WHERE `+weeklyWalletWorkerPools+` AND c.enabled AND m.participant_id>$1
 AND EXISTS(SELECT 1 FROM monitoring_config WHERE singleton AND enabled)
 ORDER BY m.participant_id LIMIT 1`, after).Scan(&member)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return after, err
	}
	_, err = s.applyWeeklyIssuance(ctx, "", member, nil)
	return member, err
}

func makeWeeklyIssuanceIntent(ctx context.Context, tx pgx.Tx, actor string, c storedConfig, member Participant, entry weeklyWalletEntry) (WalletApplication, error) {
	key, err := identifier.New()
	if err != nil {
		return WalletApplication{}, err
	}
	if m := entry.issuanceRecord.Manual; m != nil {
		key = m.RequestID
	}
	input := WalletApplicationInput{
		WalletExpected: WalletExpected{ParticipantID: member.ID, ParticipantRevision: member.Revision,
			BindingID: member.Binding.ID, SourceID: *c.SourceID, ConnectionRevision: c.Revision, LatestID: "0"},
		RequestID: key, RecommendationID: "0", NativeDelta: entry.Issuance.nativeDelta(),
	}
	adjustment := &nativeWalletAdjustment{BalanceBefore: entry.Issuance.Balance, WeeklyIssuance: true}
	if entry.Issuance.Reclaim != nil {
		adjustment.WeeklyTarget, adjustment.WeeklyReclaim = entry.Issuance.Target, entry.Issuance.Reclaim.Amount
	}
	out := WalletApplication{ParticipantID: member.ID, AttemptedAt: entry.RecordedAt, Visibility: "administrator", WalletApplicationSnapshot: WalletApplicationSnapshot{
		ParticipantName: member.Name, State: "pending", DispatchState: "pending", Reason: "NATIVE_WALLET_ADJUST_PENDING",
		Unit: "native_wallet", UpdatedAt: &entry.RecordedAt,
		Details: &WalletApplicationDetails{ActorID: actor, Input: walletApplicationReceiptInput{WalletApplicationInput: input}, UpstreamUserID: member.Binding.UpstreamUserID,
			EvaluatedBasisHash: entry.basis, Reasons: []string{"NATIVE_WALLET_ADJUST_PENDING"},
			NativeAdjustment: adjustment},
	}}
	err = tx.QueryRow(ctx, `INSERT INTO wallet_application_requests(actor_id,request_id,request_digest,participant_id,binding_id,attempted_at,snapshot)
	 VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id::text`, actor, key, entry.basis, member.ID, member.Binding.ID,
		entry.RecordedAt, out.WalletApplicationSnapshot).Scan(&out.ID)
	return out, err
}

func (s *Service) weeklyWalletWriteBlocker(ctx context.Context, c storedConfig, kind, secret string, credit bool) weeklyIssuanceBlock {
	mode, check := s.upstream.readRunMode(ctx, c.BaseURL, kind, secret)
	return s.weeklyWalletSettingsBlocker(ctx, c, kind, secret, credit, mode, check)
}

func (s *Service) weeklyWalletSettingsBlocker(ctx context.Context, c storedConfig, kind, secret string, credit bool, mode *string, check Check) weeklyIssuanceBlock {
	if mode == nil {
		if check.Reason == "MODE_PROBE_EMPTY" {
			return "MODE_PROBE_EMPTY"
		}
		return "WRITE_MODE_UNVERIFIED"
	}
	if *mode != "standard" {
		return "WRITE_MODE_SIMPLE"
	}
	if !credit {
		return ""
	}
	body, check := s.upstream.get(ctx, c.BaseURL, "/api/v1/admin/settings", kind, secret, "settings.read", true)
	var fields struct {
		Affiliate *bool `json:"affiliate_enabled"`
		Rebate    *bool `json:"affiliate_admin_recharge_enabled"`
	}
	if check.State != "available" || decode(body, &fields) != nil {
		return "SETTINGS_UNREADABLE"
	}
	if fields.Affiliate != nil && !*fields.Affiliate || fields.Rebate != nil && !*fields.Rebate {
		return ""
	}
	if fields.Affiliate != nil && fields.Rebate != nil {
		return "AFFILIATE_REBATE_ACTIVE"
	}
	return "AFFILIATE_SETTINGS_UNVERIFIED"
}
