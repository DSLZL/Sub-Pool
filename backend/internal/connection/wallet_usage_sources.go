package connection

import (
	"context"
	"time"
)

type WalletUsageSource struct {
	UpstreamAccountID string  `json:"upstream_account_id"`
	ManagedAccountID  *string `json:"managed_account_id"`
}

type WalletUsageSources struct {
	StartedAt     time.Time           `json:"started_at"`
	CapturedAt    time.Time           `json:"captured_at"`
	State         string              `json:"state"`
	Read          Check               `json:"read"`
	PagesRead     int                 `json:"pages_read"`
	UpstreamTotal *string             `json:"upstream_total"`
	ScannedCount  string              `json:"scanned_count"`
	Accounts      []WalletUsageSource `json:"accounts"`
	Complete      bool                `json:"complete"`
	Limitations   []string            `json:"limitations"`
}

type WalletLocalUsageSources struct {
	State                string              `json:"state"`
	Accounts             []WalletUsageSource `json:"accounts"`
	PublishedAccountDays string              `json:"published_account_days"`
	PendingAccountDays   string              `json:"pending_account_days"`
	FirstDay             *string             `json:"first_day"`
	LastDay              *string             `json:"last_day"`
	Limitations          []string            `json:"limitations"`
}

const walletLocalUsageSQL = `WITH days AS MATERIALIZED (
	SELECT j.day,a.id AS account_id,a.upstream_id,u.id AS capture_id
	FROM usage_day_jobs j
	JOIN managed_accounts a ON a.id=j.account_id AND a.source_id=j.source_id
	LEFT JOIN usage_captures u ON u.id=j.published_capture_id AND NOT u.staging
		AND u.account_id=j.account_id AND u.collection_day=j.day
		AND u.snapshot->>'state'='exhausted'
		AND u.snapshot->>'source_id'=j.source_id
		AND u.snapshot->>'connection_revision'=j.connection_revision::text
		AND u.snapshot->>'upstream_account_id'=a.upstream_id::text
		AND j.connection_revision=$2 AND j.fingerprint=a.resource_fingerprint AND octet_length(j.fingerprint)>0
		AND a.identity_state='verified'
	WHERE j.source_id=$1 AND j.day >= ($3::timestamptz AT TIME ZONE 'UTC')::date
)
SELECT count(capture_id)::text,(count(*)-count(capture_id))::text,
	to_char(min(day) FILTER (WHERE capture_id IS NOT NULL),'YYYY-MM-DD'),
	to_char(max(day) FILTER (WHERE capture_id IS NOT NULL),'YYYY-MM-DD'),
	COALESCE((
		SELECT jsonb_agg(jsonb_build_object('managed_account_id',account_id,'upstream_account_id',upstream_id::text) ORDER BY upstream_id)
		FROM (
			SELECT DISTINCT d.account_id,d.upstream_id FROM days d WHERE EXISTS (
				SELECT 1 FROM usage_attributions t WHERE t.capture_id=d.capture_id
					AND t.participant_id=$4 AND t.binding_id=$5 AND t.basis='local_binding_at_log_time'
			)
		) accounts
	),'[]'::jsonb)
FROM days`

func (s *Service) walletLocalUsageSources(ctx context.Context, c storedConfig, p Participant) *WalletLocalUsageSources {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	out := WalletLocalUsageSources{
		State: "insufficient", Accounts: []WalletUsageSource{},
		Limitations: []string{"PUBLISHED_DAYS_ONLY", "BEFORE_BINDING_UNCOVERED", "UNCOLLECTED_DAYS_UNKNOWN", "WALLET_DEDUCTION_UNVERIFIED"},
	}
	err := s.pool.QueryRow(ctx, walletLocalUsageSQL, p.Binding.SourceID, c.Revision, p.Binding.StartedAt, p.ID, p.Binding.ID).
		Scan(&out.PublishedAccountDays, &out.PendingAccountDays, &out.FirstDay, &out.LastDay, &out.Accounts)
	if err != nil {
		return &WalletLocalUsageSources{
			State: "unavailable", Accounts: []WalletUsageSource{}, PublishedAccountDays: "0", PendingAccountDays: "0",
			Limitations: append(out.Limitations, "LOCAL_LOOKUP_UNAVAILABLE"),
		}
	}
	if len(out.Accounts) != 0 {
		out.State = "recorded"
	}
	return &out
}
