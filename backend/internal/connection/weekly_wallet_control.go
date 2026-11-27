package connection

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
)

type weeklyWalletControl struct {
	Revision           string            `json:"revision"`
	Enabled            bool              `json:"enabled"`
	AutoAllocate       bool              `json:"auto_allocate"`
	AccountID          string            `json:"account_id"`
	SourceID           string            `json:"source_id"`
	ConnectionRevision string            `json:"connection_revision"`
	SourceContinuity   bool              `json:"source_continuity,omitempty"`
	ActorID            string            `json:"actor_id"`
	ActorRevision      string            `json:"actor_revision"`
	FirstWeekCapacity  map[string]string `json:"first_week_capacity,omitempty"`
}

type weeklyWalletPool struct {
	ID, Revision, ContractID, AccountID string
	AccountIDs                          []string
	ReadyAccounts                       []string
	Control                             weeklyWalletControl
	Eligible                            bool
	legacyContractCurrent               bool
	actorID                             string
}

type WeeklyWalletStatus struct {
	PoolID            string              `json:"pool_id"`
	PoolRevision      string              `json:"pool_revision"`
	Revision          string              `json:"revision"`
	Enabled           bool                `json:"enabled"`
	AutoAllocate      bool                `json:"auto_allocate"`
	State             string              `json:"state"`
	Entries           []weeklyWalletEntry `json:"entries"`
	Groups            []weeklyWalletEntry `json:"groups,omitempty"`
	Issuances         []weeklyWalletEntry `json:"issuances,omitempty"`
	FirstWeekCapacity map[string]string   `json:"first_week_capacity,omitempty"`
}

type WeeklyWalletInput struct {
	ID                string             `json:"id"`
	PoolRevision      string             `json:"pool_revision"`
	Revision          string             `json:"revision"`
	Enabled           bool               `json:"enabled"`
	AutoAllocate      bool               `json:"auto_allocate"`
	FirstWeekCapacity *map[string]string `json:"first_week_capacity,omitempty"`
}

type weeklyWalletRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type weeklyWalletProposal struct {
	Basis     *string                `json:"basis"`
	PeriodEnd time.Time              `json:"period_end"`
	Plan      *weeklyWalletPlan      `json:"plan,omitempty"`
	Delta     string                 `json:"delta"`
	Group     *weeklyWalletGroupPlan `json:"group,omitempty"`
	Issuance  *weeklyIssuancePlan    `json:"issuance,omitempty"`
}

type WeeklyWalletRecommendation struct {
	ParticipantID string                 `json:"participant_id"`
	Pool          *weeklyWalletRef       `json:"pool"`
	State         string                 `json:"state"`
	Proposal      *weeklyWalletProposal  `json:"proposal"`
	Issues        []weeklyIssuanceIssue  `json:"issues,omitempty"`
	Reference     *weeklyWalletReference `json:"reference,omitempty"`
}

type WeeklyWalletApplyInput struct {
	PoolID        string     `json:"pool_id"`
	ParticipantID string     `json:"participant_id"`
	Basis         string     `json:"basis"`
	Cutoff        *time.Time `json:"cutoff,omitempty"`
}

func (s *Service) GetWeeklyWalletRecommendation(ctx context.Context, token, participant string) (WeeklyWalletRecommendation, error) {
	out, env, err := s.readWeeklyIssuanceRecommendation(ctx, token, participant)
	if err != nil || out.Proposal == nil {
		return out, err
	}
	kind, secret, err := s.decrypt(env.config)
	if err != nil {
		return WeeklyWalletRecommendation{}, err
	}
	balance, frozen := s.nativeWalletFields(allowUpstreamWait(ctx), env.config, kind, secret, env.member.Binding.UpstreamUserID)
	current, live, err := s.readWeeklyIssuanceRecommendation(ctx, token, participant)
	if err != nil {
		return WeeklyWalletRecommendation{}, err
	}
	if live.config.Revision != env.config.Revision || live.member.Revision != env.member.Revision ||
		live.member.Binding.ID != env.member.Binding.ID || !reflect.DeepEqual(out, current) {
		return WeeklyWalletRecommendation{}, auth.ErrConflict
	}
	current.Proposal.Issuance.Balance, current.Proposal.Issuance.Frozen = balance, frozen
	return current, nil
}

func (s *Service) readWeeklyIssuanceRecommendation(ctx context.Context, token, participant string) (WeeklyWalletRecommendation, weeklyWalletGroupEnvironment, error) {
	out := WeeklyWalletRecommendation{ParticipantID: participant, State: "unavailable"}
	if !managedID(participant) {
		return out, weeklyWalletGroupEnvironment{}, auth.ErrInput
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, weeklyWalletGroupEnvironment{}, err
	}
	defer tx.Rollback(ctx)
	out, env, err := s.weeklyIssuanceRecommendation(ctx, tx, token, out)
	if err == nil {
		_, err = s.auth.AuthorizeAdminSession(ctx, tx, token)
	}
	if err != nil {
		return out, env, err
	}
	return out, env, tx.Commit(ctx)
}

func (s *Service) ApplyWeeklyWallet(ctx context.Context, token string, input WeeklyWalletApplyInput) (weeklyWalletEntry, error) {
	if !managedID(input.PoolID) || !managedID(input.ParticipantID) || len(input.Basis) != sha256.Size*2 {
		return weeklyWalletEntry{}, auth.ErrInput
	}
	if _, err := hex.DecodeString(input.Basis); err != nil {
		return weeklyWalletEntry{}, auth.ErrInput
	}
	return s.applyWeeklyWallet(ctx, input.PoolID, input.ParticipantID, &weeklyWalletManual{token: token, basis: input.Basis, cutoff: input.Cutoff})
}

func (s *Service) readWeeklyWalletPool(ctx context.Context, tx pgx.Tx, c storedConfig, id string) (weeklyWalletPool, error) {
	out := weeklyWalletPool{ID: id, Control: weeklyWalletControl{Revision: "1"}}
	var raw []byte
	var active bool
	err := tx.QueryRow(ctx, `SELECT p.revision::text,pc.id::text,p.weekly_wallet,
	 COALESCE(p.enabled AND pc.enabled AND pc.source_id=$2,false), COALESCE(pc.connection_revision=$3,false),
	 candidates.ids,candidates.ready
	 FROM pools p JOIN pool_contracts pc ON pc.pool_id=p.id AND pc.revision=p.revision
	 CROSS JOIN LATERAL (
	  SELECT COALESCE(array_agg(ca.account_id ORDER BY ca.account_id),'{}') AS ids,
	   COALESCE(array_agg(ca.account_id ORDER BY ca.account_id) FILTER(WHERE ca.current AND ca.source_id=$2 AND a.source_id=ca.source_id
	    AND a.resource_fingerprint=ca.resource_fingerprint AND a.identity_state='verified' AND a.monitoring
	    AND a.source_mode='passive' AND a.snapshot #>> '{account,platform}'='openai' AND a.snapshot #>> '{account,type}'='oauth'),'{}') AS ready
	  FROM pool_contract_accounts ca JOIN managed_accounts a ON a.id=ca.account_id WHERE ca.contract_id=pc.id
	 ) candidates
	 WHERE p.id=$1 FOR SHARE OF p`, id, c.SourceID, c.Revision).Scan(&out.Revision, &out.ContractID, &raw, &active, &out.legacyContractCurrent, &out.AccountIDs, &out.ReadyAccounts)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, auth.ErrNotFound
	}
	if err != nil {
		return out, err
	}
	if raw != nil {
		if err = json.Unmarshal(raw, &out.Control); err != nil {
			return out, err
		}
	}
	if !active || !c.CredentialSet || !c.SecretStorageAvailable || c.reverificationRequired {
		out.ReadyAccounts = nil
		return out, nil
	}
	if len(out.AccountIDs) == 1 {
		out.AccountID = out.AccountIDs[0]
	}
	out.Eligible = len(out.ReadyAccounts) > 0
	return out, nil
}

func (p weeklyWalletPool) current(c storedConfig) bool {
	return p.Eligible && (p.Control.Enabled || p.Control.AutoAllocate) && p.Control.AccountID == strings.Join(p.AccountIDs, ",") && c.SourceID != nil &&
		p.Control.SourceID == *c.SourceID && (p.Control.SourceContinuity || p.legacyContractCurrent && p.Control.ConnectionRevision == c.Revision)
}

func retainWeeklyWalletControls(ctx context.Context, tx pgx.Tx, c storedConfig) error {
	// Only settings that pass the old connection checks may cross the revision automatically.
	_, err := tx.Exec(ctx, `UPDATE pools p SET weekly_wallet=jsonb_set(p.weekly_wallet,'{source_continuity}','true')
	 FROM pool_contracts pc
	 WHERE pc.pool_id=p.id AND pc.revision=p.revision AND p.enabled AND pc.enabled
	  AND pc.source_id=$1 AND pc.connection_revision=$2::text::bigint
	  AND p.weekly_wallet->>'source_id'=$1 AND p.weekly_wallet->>'connection_revision'=$2
	  AND NOT (p.weekly_wallet @> '{"source_continuity":true}')
	  AND (p.weekly_wallet @> '{"enabled":true}' OR p.weekly_wallet @> '{"auto_allocate":true}')`, c.SourceID, c.Revision)
	return err
}

func (s *Service) weeklyWalletStatus(ctx context.Context, tx pgx.Tx, c storedConfig, p weeklyWalletPool) (WeeklyWalletStatus, error) {
	out := WeeklyWalletStatus{
		PoolID: p.ID, PoolRevision: p.Revision, Revision: p.Control.Revision, Enabled: p.Control.Enabled,
		AutoAllocate: p.Control.AutoAllocate, State: "unavailable", Entries: []weeklyWalletEntry{},
		FirstWeekCapacity: p.Control.FirstWeekCapacity,
	}
	if p.Eligible {
		out.State = "disabled"
	}
	if p.Control.Enabled || p.Control.AutoAllocate {
		out.State = "paused"
		if p.current(c) {
			_, err := s.auth.AuthorizeBackgroundAdmin(ctx, tx, p.Control.ActorID, p.Control.ActorRevision)
			if err == nil {
				out.State = "enabled"
			} else if !auth.BackgroundAuthorityLost(err) {
				return out, err
			}
		}
	}
	var err error
	out.Entries, err = listWeeklyWalletEntries(ctx, tx, p.ID)
	if err == nil {
		out.Groups, err = listWeeklyWalletGroups(ctx, tx, p.ID)
	}
	if err == nil {
		out.Issuances, err = listWeeklyIssuances(ctx, tx, p.ID)
	}
	return out, err
}

func (s *Service) GetWeeklyWallet(ctx context.Context, token, id string) (WeeklyWalletStatus, error) {
	return s.weeklyWalletControl(ctx, token, WeeklyWalletInput{ID: id}, false)
}

func (s *Service) ConfigureWeeklyWallet(ctx context.Context, token string, input WeeklyWalletInput) (WeeklyWalletStatus, error) {
	return s.weeklyWalletControl(ctx, token, input, true)
}

func (s *Service) weeklyWalletControl(ctx context.Context, token string, input WeeklyWalletInput, save bool) (WeeklyWalletStatus, error) {
	if !managedID(input.ID) || save && (!validRevision(input.Revision) || !validRevision(input.PoolRevision)) {
		return WeeklyWalletStatus{}, auth.ErrInput
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return WeeklyWalletStatus{}, err
	}
	defer tx.Rollback(ctx)
	actor, err := s.auth.AuthorizeAdminSession(ctx, tx, token)
	if err != nil {
		return WeeklyWalletStatus{}, err
	}
	c, err := s.config(ctx, tx, save)
	if err != nil {
		return WeeklyWalletStatus{}, err
	}
	p, err := s.readWeeklyWalletPool(ctx, tx, c, input.ID)
	if err != nil {
		return WeeklyWalletStatus{}, err
	}
	if save {
		active := input.Enabled || input.AutoAllocate
		if input.PoolRevision != p.Revision || input.Revision != p.Control.Revision || active && !p.Eligible {
			return WeeklyWalletStatus{}, auth.ErrConflict
		}
		next := p.Control
		next.Enabled, next.AutoAllocate = input.Enabled, input.AutoAllocate
		if input.FirstWeekCapacity != nil {
			next.FirstWeekCapacity = make(map[string]string, len(*input.FirstWeekCapacity))
			for account, capacity := range *input.FirstWeekCapacity {
				if !slices.Contains(p.AccountIDs, account) || !nativeDeltaPattern.MatchString(capacity) {
					return WeeklyWalletStatus{}, auth.ErrInput
				}
				n := weeklyWalletAmount(capacity)
				if n == nil || n.Sign() <= 0 {
					return WeeklyWalletStatus{}, auth.ErrInput
				}
				next.FirstWeekCapacity[account] = usageDecimal(n)
			}
		}
		if active {
			next.AccountID, next.SourceID, next.ConnectionRevision = strings.Join(p.AccountIDs, ","), *c.SourceID, c.Revision
			next.SourceContinuity = true
			next.ActorID, next.ActorRevision = actor.ID, actor.Revision
		}
		if err = tx.QueryRow(ctx, `SELECT ($1::bigint+1)::text`, next.Revision).Scan(&next.Revision); err != nil {
			return WeeklyWalletStatus{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE pools SET weekly_wallet=$2 WHERE id=$1`, p.ID, next); err != nil {
			return WeeklyWalletStatus{}, err
		}
		if _, err = audit.Record(ctx, tx, audit.Entry{
			ActorID: &actor.ID, Action: "pool.weekly_wallet.configure", Outcome: "succeeded",
			TargetType: "pool", TargetID: p.ID, Revision: &next.Revision, SourceID: c.SourceID,
		}); err != nil {
			return WeeklyWalletStatus{}, err
		}
		p.Control = next
	}
	out, err := s.weeklyWalletStatus(ctx, tx, c, p)
	if err == nil {
		_, err = s.auth.AuthorizeAdminSession(ctx, tx, token)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	return out, err
}

func listWeeklyWalletEntries(ctx context.Context, tx pgx.Tx, pool string) ([]weeklyWalletEntry, error) {
	rows, err := tx.Query(ctx, `SELECT w.id::text,w.participant_id,p.name,w.phase,w.period_end,w.recorded_at,w.snapshot,
	 w.application_id::text,`+walletApplicationSnapshotSQL+`->>'state' FROM weekly_wallet_allocations w
	 JOIN participants p ON p.id=w.participant_id LEFT JOIN wallet_application_requests r ON r.id=w.application_id
	 WHERE w.pool_id=$1 ORDER BY w.id DESC LIMIT 100`, pool)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []weeklyWalletEntry{}
	for rows.Next() {
		var entry weeklyWalletEntry
		var state *string
		if err = rows.Scan(&entry.ID, &entry.ParticipantID, &entry.Name, &entry.Phase, &entry.PeriodEnd, &entry.RecordedAt, &entry.Plan, &entry.ApplicationID, &state); err != nil {
			return nil, err
		}
		entry.PeriodEnd, entry.RecordedAt = entry.PeriodEnd.UTC(), entry.RecordedAt.UTC()
		entry.State = "applied"
		if state != nil {
			entry.State = *state
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

type weeklyWalletEntry struct {
	ID             string                 `json:"id"`
	ParticipantID  string                 `json:"participant_id"`
	Name           string                 `json:"name"`
	Phase          string                 `json:"phase"`
	PeriodEnd      time.Time              `json:"period_end"`
	RecordedAt     time.Time              `json:"recorded_at"`
	Plan           weeklyWalletPlan       `json:"plan"`
	ApplicationID  *string                `json:"application_id"`
	State          string                 `json:"state"`
	Group          *weeklyWalletGroupPlan `json:"group,omitempty"`
	Issuance       *weeklyIssuancePlan    `json:"issuance,omitempty"`
	basis          string
	issuanceRecord weeklyIssuanceRecord
}

func (entry weeklyWalletEntry) MarshalJSON() ([]byte, error) {
	type output weeklyWalletEntry
	value := struct {
		output
		Plan *weeklyWalletPlan `json:"plan,omitempty"`
	}{output: output(entry)}
	if entry.Group == nil && entry.Issuance == nil {
		value.Plan = &entry.Plan
	}
	return json.Marshal(value)
}
