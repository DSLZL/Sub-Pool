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

type TemporaryMember struct {
	ParticipantID string             `json:"participant_id"`
	BindingID     string             `json:"binding_id"`
	UserID        string             `json:"user_id"`
	Baseline      *estimation.Amount `json:"baseline"`
}
type TemporaryAccount struct {
	AccountID          string              `json:"account_id"`
	UpstreamID         string              `json:"upstream_id"`
	AccountRevision    string              `json:"account_revision"`
	ContractID         string              `json:"contract_id"`
	ContractHead       string              `json:"contract_head"`
	MemberHead         string              `json:"member_head"`
	EstimateRevision   string              `json:"estimate_revision"`
	ManagementRevision string              `json:"management_revision"`
	PriceVersion       string              `json:"price_version"`
	WalletMultiplier   string              `json:"wallet_multiplier"`
	Periods            []ObservationPeriod `json:"periods"`
	SettlementPeriod   ObservationPeriod   `json:"settlement_period"`
	Remaining          *estimation.Amount  `json:"remaining"`
	Reserve            *estimation.Amount  `json:"reserve"`
	Members            []TemporaryMember   `json:"members"`
}
type TemporaryWallet struct {
	WalletExpected
	UserID           string `json:"user_id"`
	RecommendationID string `json:"recommendation_id"`
	BasisHash        string `json:"basis_hash"`
}
type TemporaryScope struct {
	Simulation         SimulationProvenance `json:"simulation"`
	SourceID           string               `json:"source_id"`
	ConnectionRevision string               `json:"connection_revision"`
	PolicyRevision     string               `json:"policy_revision"`
	ExpiresAt          time.Time            `json:"expires_at"`
	LatestDeadline     time.Time            `json:"latest_deadline"`
	Accounts           []TemporaryAccount   `json:"accounts"`
	Wallets            []TemporaryWallet    `json:"wallets"`
}

type TemporaryCap struct {
	AccountID     string `json:"account_id"`
	ParticipantID string `json:"participant_id"`
	Amount        string `json:"amount"`
}

type TemporaryExit struct {
	ExitedAt   time.Time `json:"exited_at"`
	Reason     string    `json:"reason"`
	RecordedAt time.Time `json:"recorded_at"`
	ActorID    *string   `json:"actor_id"`
}
type TemporaryRound struct {
	ID                       string         `json:"id"`
	ActorID                  string         `json:"actor_id"`
	StartedAt                time.Time      `json:"started_at"`
	Deadline                 time.Time      `json:"deadline"`
	Mode                     string         `json:"mode"`
	Scope                    TemporaryScope `json:"scope"`
	Caps                     []TemporaryCap `json:"caps"`
	AcknowledgedParticipants []string       `json:"acknowledged_participants"`
	Informed                 bool           `json:"informed"`
	Exit                     *TemporaryExit `json:"exit"`
}
type temporarySaved struct {
	Mode                     string         `json:"mode"`
	Scope                    TemporaryScope `json:"scope"`
	Caps                     []TemporaryCap `json:"caps"`
	AcknowledgedParticipants []string       `json:"acknowledged_participants"`
	Informed                 bool           `json:"informed"`
}

type TemporarySettlement struct {
	RoundID        string                        `json:"round_id"`
	AccountID      string                        `json:"account_id"`
	State          string                        `json:"state"`
	Reason         string                        `json:"reason"`
	OriginalPeriod ObservationPeriod             `json:"original_period"`
	NextPeriod     *ObservationPeriod            `json:"next_period"`
	LedgerRevision string                        `json:"ledger_revision"`
	ClosedThrough  *time.Time                    `json:"closed_through"`
	RoundSpent     map[string]string             `json:"round_spent"`
	PeriodSpent    map[string]string             `json:"period_spent"`
	Adjustments    map[string]string             `json:"adjustments"`
	Residuals      map[string]*estimation.Amount `json:"residuals"`
}

type TemporaryReminders struct {
	Revision  string  `json:"revision"`
	Enabled   bool    `json:"enabled"`
	Threshold *string `json:"threshold"`
}

type TemporaryRightsChange struct {
	RequestID     string            `json:"request_id"`
	RoundID       string            `json:"round_id"`
	AccountID     string            `json:"account_id"`
	ParticipantID string            `json:"participant_id"`
	BindingID     string            `json:"binding_id"`
	Revision      string            `json:"revision"`
	Period        ObservationPeriod `json:"period"`
	After         string            `json:"after"`
	Reason        string            `json:"reason"`
}
type TemporaryRightsReceipt struct {
	TemporaryRightsChange
	Before     string    `json:"before"`
	Delta      string    `json:"delta"`
	RecordedAt time.Time `json:"recorded_at"`
}
type TemporaryRights struct {
	RoundID     string             `json:"round_id"`
	AccountID   string             `json:"account_id"`
	Revision    string             `json:"revision"`
	Period      *ObservationPeriod `json:"period"`
	Adjustments map[string]string  `json:"adjustments"`
}

type TemporaryRoundDetails struct {
	Round       TemporaryRound        `json:"round"`
	Settlements []TemporarySettlement `json:"settlements"`
	Reminders   TemporaryReminders    `json:"reminders"`
}
type TemporaryRoundSummary struct {
	ID          string               `json:"id"`
	SourceID    string               `json:"source_id"`
	Simulation  SimulationProvenance `json:"simulation"`
	StartedAt   time.Time            `json:"started_at"`
	Deadline    time.Time            `json:"deadline"`
	Mode        string               `json:"mode"`
	Exit        *TemporaryExit       `json:"exit"`
	Accounts    int                  `json:"accounts"`
	RightsState string               `json:"rights_state"`
}
type TemporaryHistory struct {
	Rounds    []TemporaryRoundSummary `json:"rounds"`
	NextAfter *string                 `json:"next_after"`
}

func (s *Service) GetTemporaryRound(ctx context.Context, token, id string) (TemporaryRoundDetails, error) {
	if !managedID(id) {
		return TemporaryRoundDetails{}, auth.ErrInput
	}
	tx, _, err := s.begin(ctx, token, true)
	if err != nil {
		return TemporaryRoundDetails{}, err
	}
	defer tx.Rollback(ctx)
	r, err := temporaryRound(ctx, tx, id)
	if err != nil {
		return TemporaryRoundDetails{}, err
	}
	r.Exit, err = temporaryEffectiveExit(ctx, tx, r, time.Now().UTC())
	if err != nil {
		return TemporaryRoundDetails{}, err
	}
	out, err := temporaryRoundDetails(ctx, tx, r)
	if err == nil {
		err = s.finish(ctx, tx, token, true)
	}
	if err != nil {
		return TemporaryRoundDetails{}, err
	}
	return out, nil
}

func (s *Service) ListTemporaryHistory(ctx context.Context, token, after string, limit int) (TemporaryHistory, error) {
	out := TemporaryHistory{Rounds: []TemporaryRoundSummary{}}
	if after != "" && !managedID(after) || limit < 1 || limit > 100 {
		return out, auth.ErrInput
	}
	tx, _, err := s.begin(ctx, token, true)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	if after != "" {
		var exists bool
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM temporary_rounds WHERE id=$1)", after).Scan(&exists); err != nil {
			return out, err
		}
		if !exists {
			return out, auth.ErrNotFound
		}
	}
	rows, err := tx.Query(ctx, `SELECT id FROM temporary_rounds WHERE $1='' OR (started_at,id)<(SELECT started_at,id FROM temporary_rounds WHERE id=$1) ORDER BY started_at DESC,id DESC LIMIT $2`, after, limit+1)
	if err != nil {
		return out, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return out, err
	}
	more := len(ids) > limit
	if more {
		ids = ids[:limit]
	}
	now := time.Now().UTC()
	for _, id := range ids {
		r, err := temporaryRound(ctx, tx, id)
		if err != nil {
			return out, err
		}
		r.Exit, err = temporaryEffectiveExit(ctx, tx, r, now)
		if err != nil {
			return out, err
		}
		state := "none"
		if r.Exit != nil {
			ready, err := temporarySettlementsFinished(ctx, tx, r)
			if err != nil {
				return out, err
			}
			state = "pending_evidence"
			if ready {
				state = "processed"
			}
		}
		out.Rounds = append(out.Rounds, TemporaryRoundSummary{ID: r.ID, SourceID: r.Scope.SourceID, Simulation: r.Scope.Simulation, StartedAt: r.StartedAt, Deadline: r.Deadline, Mode: r.Mode, Exit: r.Exit, Accounts: len(r.Scope.Accounts), RightsState: state})
	}
	if more {
		last := ids[len(ids)-1]
		out.NextAfter = &last
	}
	if err = s.finish(ctx, tx, token, true); err != nil {
		return TemporaryHistory{}, err
	}
	return out, nil
}

func (s *Service) GetTemporaryRights(ctx context.Context, token, round, account string) (TemporaryRights, error) {
	if !managedID(round) || !managedID(account) {
		return TemporaryRights{}, auth.ErrInput
	}
	tx, _, err := s.begin(ctx, token, true)
	if err != nil {
		return TemporaryRights{}, err
	}
	defer tx.Rollback(ctx)
	r, err := temporaryRound(ctx, tx, round)
	if err != nil {
		return TemporaryRights{}, err
	}
	found := false
	for _, archived := range r.Scope.Accounts {
		if archived.AccountID == account {
			found = len(archived.Members) != 0
			break
		}
	}
	if !found {
		return TemporaryRights{}, auth.ErrNotFound
	}
	out := TemporaryRights{RoundID: round, AccountID: account, Revision: "0", Adjustments: map[string]string{}}
	settlement, err := temporarySettlement(ctx, tx, round, account)
	if err != nil {
		return TemporaryRights{}, err
	}
	rows, err := tx.Query(ctx, `SELECT id::text,snapshot FROM temporary_events
	 WHERE round_id=$1 AND account_id=$2 AND kind='rights' ORDER BY id DESC`, round, account)
	if err != nil {
		return TemporaryRights{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var raw []byte
		var change TemporaryRightsReceipt
		if err = rows.Scan(&id, &raw); err != nil {
			return TemporaryRights{}, err
		}
		if err = json.Unmarshal(raw, &change); err != nil {
			return TemporaryRights{}, err
		}
		if out.Period == nil {
			out.Period, out.Revision = &change.Period, id
		}
		if _, exists := out.Adjustments[change.ParticipantID]; !exists && temporarySamePeriod(*out.Period, change.Period) {
			out.Adjustments[change.ParticipantID] = change.After
		}
	}
	if err = rows.Err(); err != nil {
		return TemporaryRights{}, err
	}
	if settlement != nil {
		if out.Period == nil {
			out.Period = settlement.NextPeriod
		}
		if out.Period != nil && settlement.NextPeriod != nil && temporarySamePeriod(*out.Period, *settlement.NextPeriod) {
			for member, amount := range settlement.Adjustments {
				if _, exists := out.Adjustments[member]; !exists {
					out.Adjustments[member] = amount
				}
			}
		}
	}
	if err = s.finish(ctx, tx, token, true); err != nil {
		return TemporaryRights{}, err
	}
	return out, nil
}

func temporaryRound(ctx context.Context, tx pgx.Tx, id string) (TemporaryRound, error) {
	out := TemporaryRound{}
	var raw, exit []byte
	err := tx.QueryRow(ctx, `SELECT r.id,r.actor_id,r.started_at,r.deadline,r.snapshot,
 (SELECT jsonb_build_object('exited_at',e.exited_at,'reason',e.reason,'recorded_at',e.recorded_at,'actor_id',e.actor_id) FROM temporary_exits e WHERE e.round_id=r.id)
 FROM temporary_rounds r WHERE r.id=$1`, id).Scan(&out.ID, &out.ActorID, &out.StartedAt, &out.Deadline, &raw, &exit)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, auth.ErrNotFound
	}
	if err != nil {
		return out, err
	}
	var saved temporarySaved
	if err = json.Unmarshal(raw, &saved); err != nil {
		return out, err
	}
	out.Mode, out.Scope, out.Caps, out.AcknowledgedParticipants, out.Informed = saved.Mode, saved.Scope, saved.Caps, saved.AcknowledgedParticipants, saved.Informed
	if exit != nil {
		out.Exit = &TemporaryExit{}
		err = json.Unmarshal(exit, out.Exit)
		out.Exit.ExitedAt, out.Exit.RecordedAt = out.Exit.ExitedAt.UTC(), out.Exit.RecordedAt.UTC()
	}
	out.StartedAt, out.Deadline = out.StartedAt.UTC(), out.Deadline.UTC()
	return out, err
}

func temporaryLatest(ctx context.Context, tx pgx.Tx) (*TemporaryRound, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id FROM temporary_rounds ORDER BY started_at DESC,id DESC LIMIT 1`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out, err := temporaryRound(ctx, tx, id)
	return &out, err
}

// The logical exit is independent of worker liveness and is never later than the frozen deadline.
func temporaryEffectiveExit(ctx context.Context, tx pgx.Tx, r TemporaryRound, now time.Time) (*TemporaryExit, error) {
	if r.Exit != nil {
		return r.Exit, nil
	}
	at, reason := r.Deadline, "deadline"
	for _, a := range r.Scope.Accounts {
		rows, err := tx.Query(ctx, `SELECT snapshot FROM quota_observations WHERE account_id=$1
		 AND (snapshot->>'source_at')::timestamptz >= $2
		 AND (snapshot->>'source_at')::timestamptz <= $3
		 AND (snapshot->>'source_at')::timestamptz < $4
		 ORDER BY (snapshot->>'source_at')::timestamptz,id`, a.AccountID, r.StartedAt, now, at)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var raw []byte
			var snapshot QuotaSnapshot
			if err = rows.Scan(&raw); err == nil {
				err = json.Unmarshal(raw, &snapshot)
			}
			if err != nil {
				break
			}
			if snapshot.Simulation == nil || *snapshot.Simulation != r.Scope.Simulation || snapshot.SourceID != r.Scope.SourceID || snapshot.AccountRevision != a.AccountRevision || snapshot.SourceAt == nil || snapshot.SourceAt.Before(r.StartedAt) || snapshot.SourceAt.After(now) {
				continue
			}
			for _, frozen := range a.Periods {
				period := nativeObservationPeriod(snapshot, frozen.Kind)
				if period != nil && (!period.StartAt.Equal(frozen.StartAt) || !period.EndAt.Equal(frozen.EndAt) || period.DurationSeconds != frozen.DurationSeconds) && snapshot.SourceAt.Before(at) {
					at, reason = *snapshot.SourceAt, "period_changed"
				}
			}
			if reason == "period_changed" && at.Equal(*snapshot.SourceAt) {
				break
			}
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	if now.Before(at) {
		return nil, nil
	}
	return &TemporaryExit{ExitedAt: at.UTC(), Reason: reason, RecordedAt: now.UTC()}, nil
}

func temporarySamePeriod(a, b ObservationPeriod) bool {
	return a.Kind == b.Kind && a.StartAt.Equal(b.StartAt) && a.EndAt.Equal(b.EndAt) && a.DurationSeconds == b.DurationSeconds && a.Basis == b.Basis
}

func temporaryWalletBasisHead(ctx context.Context, tx pgx.Tx, b *walletBasis) error {
	r, err := temporaryLatest(ctx, tx)
	if err != nil || r == nil {
		return err
	}
	relevant := false
	for _, w := range r.Scope.Wallets {
		if w.BindingID == b.BindingID {
			relevant = true
		}
	}
	if !relevant {
		return nil
	}
	exit, err := temporaryEffectiveExit(ctx, tx, *r, time.Now().UTC())
	if err != nil || exit == nil {
		return err
	}
	head := exit.ExitedAt.Format(time.RFC3339Nano) + ":" + exit.Reason
	b.TemporaryHead += ":" + head
	for i := range b.Sources {
		for _, a := range r.Scope.Accounts {
			if b.Sources[i].AccountID == a.AccountID {
				b.Sources[i].TemporaryHead += ":" + head
			}
		}
	}
	return nil
}

func temporaryRoundDetails(ctx context.Context, tx pgx.Tx, r TemporaryRound) (TemporaryRoundDetails, error) {
	out := TemporaryRoundDetails{Round: r, Settlements: []TemporarySettlement{}}
	var err error
	out.Reminders, err = temporaryReminders(ctx, tx, r.ID)
	if err != nil {
		return out, err
	}
	for _, account := range r.Scope.Accounts {
		settlement, err := temporarySettlement(ctx, tx, r.ID, account.AccountID)
		if err != nil {
			return out, err
		}
		if settlement != nil {
			out.Settlements = append(out.Settlements, *settlement)
		}
	}
	return out, nil
}

func temporarySettlement(ctx context.Context, tx pgx.Tx, round, account string) (*TemporarySettlement, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT snapshot FROM temporary_events WHERE round_id=$1 AND account_id=$2 AND kind='settlement' ORDER BY id DESC LIMIT 1`, round, account).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out TemporarySettlement
	err = json.Unmarshal(raw, &out)
	return &out, err
}
func temporarySettlementDone(state string) bool {
	return state == "settled" || state == "no_carry" || state == "no_borrowing" || state == "cancelled"
}
func temporarySettlementsFinished(ctx context.Context, tx pgx.Tx, r TemporaryRound) (bool, error) {
	for _, a := range r.Scope.Accounts {
		row, err := temporarySettlement(ctx, tx, r.ID, a.AccountID)
		if err != nil {
			return false, err
		}
		if row == nil || !temporarySettlementDone(row.State) {
			return false, nil
		}
	}
	return true, nil
}

func temporaryReminders(ctx context.Context, tx pgx.Tx, round string) (TemporaryReminders, error) {
	out := TemporaryReminders{Revision: "0"}
	var raw []byte
	var revision string
	err := tx.QueryRow(ctx, `SELECT id::text,snapshot FROM temporary_events WHERE round_id=$1 AND kind='reminders' ORDER BY temporary_events.id DESC LIMIT 1`, round).Scan(&revision, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	out.Revision = revision
	return out, err
}
