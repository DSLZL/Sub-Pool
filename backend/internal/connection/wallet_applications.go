package connection

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/estimation"
)

type WalletApplicationInput struct {
	WalletExpected
	RequestID        string `json:"request_id"`
	RecommendationID string `json:"recommendation_id"`
	NativeDelta      string `json:"native_delta,omitempty"`
}

type walletApplicationReceiptInput struct {
	WalletApplicationInput
	Simulation *SimulationProvenance `json:"simulation,omitempty"`
}

type WalletAutomationTag struct {
	ControlRevision string `json:"control_revision"`
}

type WalletApplicationDetails struct {
	ActorID                 string                        `json:"actor_id"`
	ActorAPIKeyID           *string                       `json:"actor_api_key_id,omitempty"`
	Input                   walletApplicationReceiptInput `json:"input"`
	UpstreamUserID          string                        `json:"upstream_user_id"`
	EvaluatedBasisHash      string                        `json:"evaluated_basis_hash"`
	RecommendationBasisHash *string                       `json:"recommendation_basis_hash"`
	Reasons                 []string                      `json:"reasons"`
	SimulationWrite         *simulationWalletWriteIntent  `json:"simulation_write,omitempty"`
	SimulationProof         *simulationWalletWriteProof   `json:"simulation_proof,omitempty"`
	Automation              *WalletAutomationTag          `json:"automation,omitempty"`
	NativeAdjustment        *nativeWalletAdjustment       `json:"native_adjustment,omitempty"`
}

type WalletApplicationSnapshot struct {
	ParticipantName string                    `json:"participant_name"`
	State           string                    `json:"state"`
	DispatchState   string                    `json:"dispatch_state"`
	Reason          string                    `json:"reason"`
	Target          *estimation.Amount        `json:"target"`
	Unit            string                    `json:"unit"`
	Details         *WalletApplicationDetails `json:"details"`
	Simulation      *SimulationProvenance     `json:"simulation,omitempty"`
	UpdatedAt       *time.Time                `json:"updated_at,omitempty"`
}

type WalletApplication struct {
	ID            string    `json:"id"`
	ParticipantID string    `json:"participant_id"`
	AttemptedAt   time.Time `json:"attempted_at"`
	Visibility    string    `json:"visibility"`
	WalletApplicationSnapshot
}

const walletApplicationSnapshotSQL = `COALESCE((SELECT x.snapshot FROM wallet_application_results x WHERE x.application_id=r.id ORDER BY x.id DESC LIMIT 1),r.snapshot)`
const walletApplicationColumns = `r.id::text,r.participant_id,r.attempted_at,` + walletApplicationSnapshotSQL

const walletApplicationResolvedSQL = `COALESCE((SELECT x.resolved AND (
	(r.snapshot->>'unit'='simulated_wallet_usd' AND r.snapshot->'simulation'=x.snapshot->'simulation')
	OR (r.snapshot->>'unit'='native_wallet' AND x.snapshot->>'unit'='native_wallet'
		AND r.snapshot #>> '{details,input,native_delta}' IS NOT NULL
		AND r.snapshot #> '{details,input}'=x.snapshot #> '{details,input}'
		AND (r.snapshot #> '{details,native_adjustment,weekly_issuance}') IS NOT DISTINCT FROM
		 (x.snapshot #> '{details,native_adjustment,weekly_issuance}'))
) FROM wallet_application_results x WHERE x.application_id=r.id ORDER BY x.id DESC LIMIT 1),r.snapshot->>'state'='rejected' AND r.snapshot->>'dispatch_state'='not_dispatched') IS TRUE`

// A retired simulation can leave the runtime without becoming a settled application.
const retiredWalletSimulationSQL = `(
	r.snapshot->>'unit'='simulated_wallet_usd'
	AND r.snapshot #>> '{simulation,protocol}'='` + simulationProtocol + `'
	AND r.snapshot #>> '{simulation,environment}'='simulated'
	AND r.snapshot #>> '{simulation,epoch}' ~ '^[A-Za-z0-9_-]{21}[AQgw]$'
	AND COALESCE(NULLIF(r.snapshot #> '{details,input,simulation}', 'null'::jsonb), r.snapshot->'simulation')=r.snapshot->'simulation'
	AND r.snapshot #>> '{details,input,native_delta}' IS NULL
	AND r.snapshot #>> '{details,native_adjustment}' IS NULL
	AND NOT EXISTS (
		SELECT 1 FROM wallet_application_results x WHERE x.application_id=r.id AND (
			x.snapshot->>'unit' IS DISTINCT FROM 'simulated_wallet_usd'
			OR x.snapshot->'simulation' IS DISTINCT FROM r.snapshot->'simulation'
			OR x.snapshot #>> '{details,input,native_delta}' IS NOT NULL
			OR x.snapshot #>> '{details,native_adjustment}' IS NOT NULL
		)
	)
) IS TRUE`

const walletApplicationObligationSQL = `NOT (` + walletApplicationResolvedSQL + `) AND NOT (` + retiredWalletSimulationSQL + `)`

func scanWalletApplication(row pgx.Row) (WalletApplication, error) {
	var out WalletApplication
	var body []byte
	err := row.Scan(&out.ID, &out.ParticipantID, &out.AttemptedAt, &body)
	if err == nil {
		err = json.Unmarshal(body, &out.WalletApplicationSnapshot)
	}
	out.AttemptedAt = out.AttemptedAt.UTC()
	out.Visibility = "administrator"
	return out, err
}

func existingWalletApplication(ctx context.Context, tx pgx.Tx, actor, key, digest string) (*WalletApplication, error) {
	var id, previous string
	err := tx.QueryRow(ctx, `SELECT id::text,request_digest FROM wallet_application_requests WHERE actor_id=$1 AND request_id=$2`, actor, key).Scan(&id, &previous)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if digest != previous {
		return nil, auth.ErrConflict
	}
	out, err := scanWalletApplication(tx.QueryRow(ctx, `SELECT `+walletApplicationColumns+` FROM wallet_application_requests r WHERE r.id=$1`, id))
	return &out, err
}

func unlockWalletSession(conn *pgxpool.Conn, participant string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var unlocked bool
	if err := conn.QueryRow(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 1380991564))`, participant).Scan(&unlocked); err != nil || !unlocked {
		_ = conn.Conn().Close(ctx)
	}
}

func saveWalletApplicationResult(ctx context.Context, tx pgx.Tx, out *WalletApplication, actor, task string) error {
	now := time.Now().UTC().Truncate(time.Microsecond)
	out.UpdatedAt = &now
	resolved, outcome := false, "unknown"
	switch out.State {
	case "applied":
		resolved, outcome = true, "succeeded"
	case "failed":
		resolved, outcome = true, "failed"
	case "rejected":
		resolved, outcome = true, "denied"
	case "unknown":
	default:
		return auth.ErrConflict
	}
	body, err := json.Marshal(out.WalletApplicationSnapshot)
	if err == nil {
		_, err = tx.Exec(ctx, `INSERT INTO wallet_application_results(application_id,recorded_at,resolved,snapshot) VALUES($1,$2,$3,$4)`, out.ID, now, resolved, body)
	}
	entry := audit.Entry{OperationID: "wallet-application:" + out.ID, Action: "wallet.application." + out.State, Outcome: outcome, TargetType: "participant", TargetID: out.ParticipantID, SourceID: &out.Details.Input.SourceID, Revision: &out.Details.Input.ParticipantRevision}
	if actor == "" {
		entry.TaskID = &task
	} else {
		entry.ActorID = &actor
	}
	if err == nil {
		_, err = audit.Record(ctx, tx, entry)
	}
	if key := auth.APIKeyActor(ctx); err == nil && actor != "" && key != nil {
		_, err = audit.Record(ctx, tx, audit.Entry{OperationID: entry.OperationID, ActorID: &actor, Action: "api_key.wallet.application", Outcome: outcome, TargetType: "api_key", TargetID: *key})
	}
	return err
}

// Reconciliation reads a unique operation proof; it never repeats the financial request.
func (s *Service) ReconcileWalletApplication(ctx context.Context, token, id string) (WalletApplication, error) {
	if !validRevision(id) {
		return WalletApplication{}, auth.ErrInput
	}
	tx, actor, err := s.begin(ctx, token, true)
	if err != nil {
		return WalletApplication{}, err
	}
	defer tx.Rollback(ctx)
	out, err := scanWalletApplication(tx.QueryRow(ctx, `SELECT `+walletApplicationColumns+` FROM wallet_application_requests r WHERE r.id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		err = auth.ErrNotFound
	}
	if err != nil {
		return WalletApplication{}, err
	}
	if err = lockWallet(ctx, tx, out.ParticipantID); err != nil {
		return WalletApplication{}, err
	}
	out, err = scanWalletApplication(tx.QueryRow(ctx, `SELECT `+walletApplicationColumns+` FROM wallet_application_requests r WHERE r.id=$1`, id))
	if err != nil {
		return WalletApplication{}, err
	}
	if out.Unit != "native_wallet" {
		if out.Simulation == nil || out.Details == nil || out.Details.SimulationWrite == nil {
			return WalletApplication{}, auth.ErrConflict
		}
		return out, s.finish(ctx, tx, token, true)
	}
	if out.Simulation != nil || out.Details == nil || out.Details.NativeAdjustment == nil {
		return WalletApplication{}, auth.ErrConflict
	}
	if auth.APIKeyActor(ctx) != nil {
		return WalletApplication{}, auth.ErrForbidden
	}
	if out.State != "pending" && out.State != "unknown" {
		return out, s.finish(ctx, tx, token, true)
	}
	c, err := s.config(ctx, tx, false)
	if err != nil {
		return WalletApplication{}, err
	}
	if c.SourceID == nil || *c.SourceID != out.Details.Input.SourceID {
		return WalletApplication{}, auth.ErrConflict
	}
	var weekly bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM weekly_wallet_issuances WHERE application_id=$1)
	 OR EXISTS(SELECT 1 FROM weekly_wallet_allocations WHERE application_id=$1)
		OR EXISTS(SELECT 1 FROM allowance_operations WHERE application_id=$1)
		OR EXISTS(SELECT 1 FROM wallet_corrections WHERE application_id=$1)
	 OR EXISTS(SELECT 1 FROM weekly_wallet_groups WHERE application_id=$1)`, out.ID).Scan(&weekly)
	if err != nil {
		return WalletApplication{}, err
	}
	if weekly {
		if err = checkWeeklyWalletReceiptScope(ctx, tx, c, out); err != nil {
			return WalletApplication{}, err
		}
		if err = s.finish(ctx, tx, token, true); err != nil {
			return WalletApplication{}, err
		}
		return s.observeWeeklyIssuance(ctx, c, out, actor.ID, "", token)
	} else {
		p, err := readParticipant(ctx, tx, out.ParticipantID, c, false, false)
		if err != nil {
			return WalletApplication{}, err
		}
		if !p.SourceCurrent || p.Binding.ID != out.Details.Input.BindingID || p.Binding.UpstreamUserID != out.Details.UpstreamUserID {
			return WalletApplication{}, auth.ErrConflict
		}
	}
	s.observeNativeWalletApplication(ctx, c, &out)
	err = saveNativeWalletResult(ctx, tx, &out, actor.ID)
	if err == nil {
		err = s.finish(ctx, tx, token, true)
	}
	if err != nil {
		return WalletApplication{}, err
	}
	return out, nil
}

func (s *Service) RequestWalletApplication(ctx context.Context, token string, in WalletApplicationInput) (WalletApplication, error) {
	if !validWalletExpected(in.WalletExpected) || !managedID(in.RequestID) || !validUsageAfter(in.RecommendationID) {
		return WalletApplication{}, auth.ErrInput
	}
	native := in.NativeDelta != ""
	if native && !validNativeDelta(in.NativeDelta) {
		return WalletApplication{}, auth.ErrInput
	}
	if native && auth.APIKeyActor(ctx) != nil {
		return WalletApplication{}, auth.ErrForbidden
	}
	digest, err := requestDigest(in)
	if err != nil {
		return WalletApplication{}, err
	}
	var tx pgx.Tx
	var actor auth.Identity
	var conn *pgxpool.Conn
	sessionLocked := false
	if native {
		conn, err = s.pool.Acquire(ctx)
		if err != nil {
			return WalletApplication{}, err
		}
		defer conn.Release()
		defer func() {
			if sessionLocked {
				unlockWalletSession(conn, in.ParticipantID)
			}
		}()
		tx, err = conn.Begin(ctx)
		if err == nil {
			actor, err = s.auth.AuthorizeAdmin(ctx, tx, token)
		}
	} else {
		tx, actor, err = s.begin(ctx, token, true)
	}
	if err != nil {
		if tx != nil {
			_ = tx.Rollback(ctx)
		}
		return WalletApplication{}, err
	}
	defer tx.Rollback(ctx)
	if err = lockWallet(ctx, tx, in.ParticipantID); err != nil {
		return WalletApplication{}, err
	}
	if conn != nil {
		sessionLocked = true
		_, err = tx.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 1380991564))`, in.ParticipantID)
		if err != nil {
			return WalletApplication{}, err
		}
	}
	if _, err = s.authorize(ctx, tx, token, true); err != nil {
		return WalletApplication{}, err
	}
	previous, err := existingWalletApplication(ctx, tx, actor.ID, in.RequestID, digest)
	if err != nil {
		return WalletApplication{}, err
	}
	if previous != nil {
		if err = s.finish(ctx, tx, token, true); err != nil {
			return WalletApplication{}, err
		}
		return *previous, nil
	}
	if native && !estimation.HasCentPrecision(in.NativeDelta) {
		return WalletApplication{}, auth.ErrInput
	}
	c, p, err := s.walletReferences(ctx, tx, in.WalletExpected)
	if err != nil {
		return WalletApplication{}, err
	}
	read, err := latestWalletRead(ctx, tx, p.ID, p.Binding.ID, false)
	if err != nil {
		return WalletApplication{}, err
	}
	recommendation, err := latestWalletRecommendation(ctx, tx, p.ID, p.Binding.ID)
	if err != nil {
		return WalletApplication{}, err
	}
	head := "0"
	if recommendation != nil {
		head = recommendation.ID
	}
	if walletReadID(read) != in.LatestID || head != in.RecommendationID {
		return WalletApplication{}, auth.ErrConflict
	}
	details := &WalletApplicationDetails{ActorID: actor.ID, ActorAPIKeyID: auth.APIKeyActor(ctx), Input: walletApplicationReceiptInput{WalletApplicationInput: in},
		UpstreamUserID: p.Binding.UpstreamUserID}
	if recommendation != nil {
		details.RecommendationBasisHash = &recommendation.BasisHash
	}
	out := WalletApplication{ParticipantID: p.ID, Visibility: "administrator",
		WalletApplicationSnapshot: WalletApplicationSnapshot{ParticipantName: p.Name, Unit: "native_wallet", Details: details}}
	var grantID string
	if native {
		out.AttemptedAt = time.Now().UTC().Truncate(time.Microsecond)
		if err = s.prepareNativeWalletApplication(ctx, tx, c, p, read, &out); err != nil {
			return WalletApplication{}, err
		}
		var reason string
		grantID, reason, err = s.writeGrant(ctx, tx, c, writeWallet, false)
		if err != nil {
			return WalletApplication{}, err
		}
		if reason != "" {
			out.State, out.DispatchState, out.Reason = "rejected", "not_dispatched", reason
			out.Details.Reasons = []string{reason}
		}
	} else {
		basis, err := s.walletBasis(ctx, tx, p.ID)
		if err != nil {
			return WalletApplication{}, err
		}
		out.AttemptedAt = time.Now().UTC().Truncate(time.Microsecond)
		details.EvaluatedBasisHash, err = requestDigest(basis)
		if err != nil {
			return WalletApplication{}, err
		}
		details.Reasons = []string{
			"WALLET_DEDUCTION_UNVERIFIED", "FULL_USAGE_COVERAGE_UNVERIFIED", "FULL_WALLET_OWNERSHIP_UNVERIFIED",
			"FREEZE_CONCURRENCY_UNVERIFIED", "NATIVE_PRECISION_UNVERIFIED", "FINANCIAL_APPLICATION_NOT_IMPLEMENTED",
			"WALLET_WRITE_CAPABILITY_UNVERIFIED", "TARGET_UNAVAILABLE",
		}
		if recommendation == nil {
			details.Reasons = append(details.Reasons, "RECOMMENDATION_NOT_GENERATED")
		} else if recommendation.BasisHash != details.EvaluatedBasisHash || recommendation.ExpiresAt != nil && !out.AttemptedAt.Before(*recommendation.ExpiresAt) {
			details.Reasons = append(details.Reasons, "RECOMMENDATION_STALE")
		}
		// A recommendation alone does not authorize an adjustment to a native wallet.
		out.State, out.DispatchState, out.Reason = "rejected", "not_dispatched", "FINANCIAL_APPLICATION_UNAVAILABLE"
	}
	body, err := json.Marshal(out.WalletApplicationSnapshot)
	if err == nil {
		err = tx.QueryRow(ctx, `INSERT INTO wallet_application_requests(actor_id,request_id,request_digest,participant_id,binding_id,attempted_at,snapshot) VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(actor_id,request_id) DO NOTHING RETURNING id::text`, actor.ID, in.RequestID, digest, p.ID, p.Binding.ID, out.AttemptedAt, body).Scan(&out.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			err = auth.ErrConflict
		}
	}
	if err == nil {
		outcome := "denied"
		if out.State == "pending" {
			outcome = "pending"
		}
		entry := audit.Entry{OperationID: "wallet-application:" + out.ID, ActorID: &actor.ID, Action: "wallet.application.request", Outcome: outcome, TargetType: "participant", TargetID: p.ID, Revision: &p.Revision, SourceID: &p.Binding.SourceID}
		_, err = audit.Record(ctx, tx, entry)
	}
	if err == nil && details.ActorAPIKeyID != nil {
		outcome := "denied"
		if out.State == "pending" {
			outcome = "pending"
		}
		_, err = audit.Record(ctx, tx, audit.Entry{OperationID: "wallet-application:" + out.ID, ActorID: &actor.ID, Action: "api_key.wallet.application", Outcome: outcome, TargetType: "api_key", TargetID: *details.ActorAPIKeyID})
	}
	if err == nil {
		err = s.finish(ctx, tx, token, true)
	}
	if err != nil {
		return WalletApplication{}, err
	}
	if out.State == "pending" {
		return s.executeNativeWalletApplication(ctx, conn, token, grantID, out)
	}
	return out, nil
}
