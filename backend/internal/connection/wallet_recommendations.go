package connection

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/allocation"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/estimation"
)

type walletContract struct {
	ID                 string  `json:"id"`
	SourceID           string  `json:"source_id"`
	ConnectionRevision string  `json:"connection_revision"`
	Enabled            bool    `json:"enabled"`
	BindingID          *string `json:"binding_id"`
	ShareUnits         *int64  `json:"share_units"`
}

type walletSource struct {
	UpstreamID          string            `json:"upstream_id"`
	MemberHead          string            `json:"member_head"`
	TemporaryHead       string            `json:"temporary_head"`
	CollectionAvailable bool              `json:"collection_available"`
	AccountID           string            `json:"account_id"`
	Revision            string            `json:"revision"`
	SourceID            string            `json:"source_id"`
	SourceMode          string            `json:"source_mode"`
	IdentityState       string            `json:"identity_state"`
	ObservedConnection  string            `json:"observed_connection"`
	ReadState           string            `json:"read_state"`
	ContractHead        string            `json:"contract_head"`
	Contract            *walletContract   `json:"contract"`
	ObservationHead     string            `json:"observation_head"`
	CaptureHead         string            `json:"capture_head"`
	ManagementRevision  string            `json:"management_revision"`
	EstimateRevision    string            `json:"estimate_revision"`
	EstimateID          *string           `json:"estimate_id"`
	Estimate            *EstimateSnapshot `json:"estimate"`
}

// Preserve the JSON layout used to hash historical recommendation inputs.
type walletBasis struct {
	ParticipantRevision string         `json:"participant_revision"`
	BindingID           string         `json:"binding_id"`
	SourceID            string         `json:"source_id"`
	Enabled             bool           `json:"enabled"`
	CurrentSource       *string        `json:"current_source"`
	ConnectionRevision  string         `json:"connection_revision"`
	PolicyRevision      string         `json:"policy_revision"`
	StaleAfterSeconds   int            `json:"stale_after_seconds"`
	WalletHead          string         `json:"wallet_head"`
	TemporaryHead       string         `json:"temporary_head"`
	Sources             []walletSource `json:"sources"`
}

const memberHeadLimit = "evidence_limit"

// Keep one database snapshot while reading one source at a time.
const walletBasisSQL = `WITH subject AS MATERIALIZED (SELECT p.id,b.source_id,b.upstream_user_id,jsonb_build_object(
 'participant_revision',p.revision::text,'binding_id',b.id::text,'source_id',b.source_id,'enabled',p.enabled,
 'current_source',cfg.source_id,'connection_revision',cfg.revision::text,
 'policy_revision',m.revision::text,'stale_after_seconds',m.stale_after_seconds,
 'wallet_head',COALESCE((SELECT max(id) FROM wallet_reads WHERE participant_id=p.id AND binding_id=b.id),0)::text,
 'temporary_head',jsonb_build_array(
   (SELECT COALESCE(jsonb_agg(jsonb_build_array(r.id,e.exited_at) ORDER BY r.started_at,r.id),'[]'::jsonb) FROM temporary_rounds r LEFT JOIN temporary_exits e ON e.round_id=r.id WHERE EXISTS(SELECT 1 FROM jsonb_array_elements(r.snapshot->'scope'->'wallets') w WHERE w->>'participant_id'=p.id)),
   (SELECT COALESCE(max(e.id),0)::text FROM temporary_events e JOIN temporary_rounds r ON r.id=e.round_id WHERE EXISTS(SELECT 1 FROM jsonb_array_elements(r.snapshot->'scope'->'wallets') w WHERE w->>'participant_id'=p.id)))::text) AS basis
 FROM participants p JOIN participant_bindings b ON b.participant_id=p.id AND b.ended_at IS NULL
 CROSS JOIN connection_config cfg CROSS JOIN monitoring_config m
 WHERE p.id=$1 AND p.deleted_at IS NULL AND cfg.singleton AND m.singleton)
 SELECT p.basis,v.body FROM subject p LEFT JOIN LATERAL (
 SELECT a.id AS account_id,jsonb_build_object('account_id',a.id,'upstream_id',a.upstream_id::text,'revision',a.revision::text,'source_id',a.source_id,
	'temporary_head',jsonb_build_array(
	 (SELECT COALESCE(jsonb_agg(jsonb_build_array(r.id,e.exited_at) ORDER BY r.started_at,r.id),'[]'::jsonb) FROM temporary_rounds r LEFT JOIN temporary_exits e ON e.round_id=r.id WHERE EXISTS(SELECT 1 FROM jsonb_array_elements(r.snapshot->'scope'->'accounts') x WHERE x->>'account_id'=a.id)),
	 (SELECT COALESCE(max(id),0)::text FROM temporary_events WHERE account_id=a.id))::text,
	'member_head',(SELECT CASE WHEN members>$3 THEN '` + memberHeadLimit + `'
	 WHEN members<=500 THEN head ELSE 'sha256:'||encode(sha256(convert_to(head,'UTF8')),'hex') END
	 FROM (SELECT count(*) AS members,COALESCE(jsonb_agg(jsonb_build_array(ref.participant_id,mp.revision::text,mp.enabled,mp.deleted_at,mb.id::text,mb.ended_at) ORDER BY ref.participant_id,ref.binding_id),'[]'::jsonb)::text AS head
	 FROM (SELECT DISTINCT cp.participant_id,cp.binding_id FROM pool_contract_accounts ca JOIN pool_contract_participants cp ON cp.contract_id=ca.contract_id WHERE ca.account_id=a.id ORDER BY cp.participant_id,cp.binding_id LIMIT ($3::integer+1)) ref
	 JOIN participants mp ON mp.id=ref.participant_id JOIN participant_bindings mb ON mb.id=ref.binding_id) h),
	'collection_available',COALESCE((SELECT state='succeeded' AND read_check->>'state'='available' FROM collection_jobs WHERE account_id=a.id AND started_at IS NOT NULL ORDER BY collection_jobs.id DESC LIMIT 1),false),
 'source_mode',a.source_mode,'identity_state',a.identity_state,'observed_connection',COALESCE(a.observed_connection_revision,0)::text,
 'read_state',COALESCE(a.read_check->>'state','unverified'),
 'contract_head',COALESCE((SELECT max(ca.contract_id) FROM pool_contract_accounts ca WHERE ca.account_id=a.id),0)::text,
 'contract',(SELECT jsonb_build_object('id',c.id::text,'source_id',c.source_id,'connection_revision',c.connection_revision::text,
     'enabled',c.enabled,'binding_id',cp.binding_id::text,'share_units',cp.share_units)
     FROM pool_contract_accounts ca JOIN pool_contracts c ON c.id=ca.contract_id
     LEFT JOIN pool_contract_participants cp ON cp.contract_id=c.id AND cp.participant_id=p.id
     WHERE ca.account_id=a.id AND ca.current),
 'observation_head',COALESCE((SELECT max(id) FROM quota_observations WHERE account_id=a.id),0)::text,
 'capture_head',COALESCE((SELECT max(id) FROM usage_captures WHERE account_id=a.id AND collection_day IS NULL),0)::text,
 'management_revision',COALESCE((SELECT revision FROM observation_management WHERE account_id=a.id),1)::text,
 'estimate_revision',COALESCE((SELECT revision FROM estimate_config WHERE account_id=a.id),1)::text,
	 'estimate_id',latest.id::text,'estimate',latest.snapshot) AS body
	 FROM managed_accounts a LEFT JOIN LATERAL (
	  SELECT id,snapshot FROM estimate_results WHERE account_id=a.id ORDER BY id DESC LIMIT 1
	 ) latest ON true
	 WHERE EXISTS(SELECT 1 FROM pool_contract_accounts ca JOIN pool_contract_participants cp ON cp.contract_id=ca.contract_id WHERE ca.account_id=a.id AND cp.participant_id=p.id)
 OR EXISTS(SELECT 1 FROM usage_attributions u JOIN usage_captures c ON c.id=u.capture_id WHERE u.participant_id=p.id AND c.account_id=a.id AND c.collection_day IS NULL)
 OR EXISTS(SELECT 1 FROM usage_captures c JOIN usage_capture_facts f ON f.capture_id=c.id
     WHERE c.account_id=a.id AND c.collection_day IS NULL AND c.snapshot->>'source_id'=p.source_id AND f.fact->>'user_id'=p.upstream_user_id::text)
 OR EXISTS(SELECT 1 FROM wallet_reads r, jsonb_array_elements(r.snapshot->'usage_sources'->'accounts') u
     WHERE r.source_id=p.source_id AND a.source_id=p.source_id AND r.snapshot->>'upstream_user_id'=p.upstream_user_id::text
     AND u->>'upstream_account_id'=a.upstream_id::text)
 OR EXISTS(SELECT 1 FROM wallet_reads r, jsonb_array_elements_text(r.snapshot->'simulation_scope'->'source_account_ids') u
     WHERE r.source_id=p.source_id AND a.source_id=p.source_id AND r.snapshot->>'upstream_user_id'=p.upstream_user_id::text AND u=a.upstream_id::text)
 ORDER BY a.id LIMIT $2) v ON true ORDER BY v.account_id`

type WalletTemporaryEffect struct {
	State      string     `json:"state"`
	Mode       string     `json:"mode,omitempty"`
	Cap        string     `json:"cap,omitempty"`
	Deadline   *time.Time `json:"deadline,omitempty"`
	Adjustment string     `json:"adjustment,omitempty"`
}

type WalletContribution struct {
	AccountID              string                       `json:"account_id"`
	AccountRevision        string                       `json:"account_revision"`
	CurrentContractID      *string                      `json:"current_contract_id"`
	HistoricalContractHead string                       `json:"historical_contract_head"`
	SharePercent           *string                      `json:"share_percent"`
	EstimateID             *string                      `json:"estimate_id"`
	EstimateState          string                       `json:"estimate_state"`
	ObservationHead        string                       `json:"observation_head"`
	CaptureHead            string                       `json:"capture_head"`
	State                  string                       `json:"state"`
	Amount                 *estimation.Amount           `json:"amount"`
	Simulation             *SimulationProvenance        `json:"simulation,omitempty"`
	SimulationProof        *simulationWalletSourceProof `json:"simulation_proof,omitempty"`
	TemporaryEffect        *WalletTemporaryEffect       `json:"temporary_effect,omitempty"`
}

type WalletGlobal struct {
	State       string   `json:"state"`
	SourceCount int      `json:"source_count"`
	Limitations []string `json:"limitations"`
}

type WalletRecommendationSnapshot struct {
	RulesVersion        string                `json:"rules_version"`
	Trigger             string                `json:"trigger"`
	ParticipantRevision string                `json:"participant_revision"`
	BasisHash           string                `json:"basis_hash"`
	ExpiresAt           *time.Time            `json:"expires_at"`
	Global              WalletGlobal          `json:"global"`
	Contributions       []WalletContribution  `json:"contributions"`
	Target              *estimation.Amount    `json:"target"`
	Complete            bool                  `json:"complete"`
	Applicable          bool                  `json:"applicable"`
	Simulation          *SimulationProvenance `json:"simulation,omitempty"`
}

type WalletRecommendation struct {
	ID            string    `json:"id"`
	ParticipantID string    `json:"participant_id"`
	BindingID     string    `json:"binding_id"`
	GeneratedAt   time.Time `json:"generated_at"`
	WalletRecommendationSnapshot
}

func (s *Service) walletBasis(ctx context.Context, tx pgx.Tx, id string) (walletBasis, error) {
	// Correlated snapshot subplans can trigger costly JIT compilation on small, unanalyzed databases.
	if _, err := tx.Exec(ctx, "SET LOCAL jit = off"); err != nil {
		return walletBasis{}, err
	}
	var basis walletBasis
	rows, err := tx.Query(ctx, walletBasisSQL, id, allocation.SourceLimit+1, allocation.MemberLimit)
	if err != nil {
		return basis, err
	}
	defer rows.Close()
	for rows.Next() {
		var header, source []byte
		if err := rows.Scan(&header, &source); err != nil {
			return basis, err
		}
		if basis.BindingID == "" {
			if err := json.Unmarshal(header, &basis); err != nil {
				return basis, err
			}
			basis.Sources = []walletSource{}
		}
		if source != nil {
			var item walletSource
			if err := json.Unmarshal(source, &item); err != nil {
				return basis, err
			}
			basis.Sources = append(basis.Sources, item)
		}
	}
	if err := rows.Err(); err != nil {
		return basis, err
	}
	if basis.BindingID == "" {
		return basis, auth.ErrNotFound
	}
	return basis, temporaryWalletBasisHead(ctx, tx, &basis)
}

const walletRecommendationColumns = `id::text,participant_id,binding_id::text,generated_at,snapshot`

func scanWalletRecommendation(row pgx.Row) (WalletRecommendation, error) {
	var out WalletRecommendation
	var body []byte
	err := row.Scan(&out.ID, &out.ParticipantID, &out.BindingID, &out.GeneratedAt, &body)
	if err == nil {
		err = json.Unmarshal(body, &out.WalletRecommendationSnapshot)
	}
	out.GeneratedAt = out.GeneratedAt.UTC()
	return out, err
}

func latestWalletRecommendation(ctx context.Context, tx pgx.Tx, id, binding string) (*WalletRecommendation, error) {
	out, err := scanWalletRecommendation(tx.QueryRow(ctx, `SELECT `+walletRecommendationColumns+` FROM wallet_recommendations WHERE participant_id=$1 AND binding_id=$2 ORDER BY wallet_recommendations.id DESC LIMIT 1`, id, binding))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &out, err
}
