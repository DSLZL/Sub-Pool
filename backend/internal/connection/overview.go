package connection

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/timeutil"
)

type ConsoleOverview struct {
	AuthorityRevision  string              `json:"authority_revision"`
	ConnectionRevision *string             `json:"connection_revision"`
	CheckedAt          time.Time           `json:"checked_at"`
	Accounts           []OverviewAccount   `json:"accounts"`
	Wallets            *OverviewWalletPage `json:"wallets"`
	Admin              *OverviewAdmin      `json:"admin"`
	Dispatch           *OverviewDispatch   `json:"dispatch"`
	PricingReview      *int                `json:"pricing_review"`
	WalletReview       *int                `json:"wallet_review"`
	Operations         *operationPage      `json:"operations,omitempty"`
}

type OverviewAccount struct {
	Account     ManagedAccount     `json:"account"`
	Observation AccountObservation `json:"observation"`
}

type OverviewAdmin struct {
	Connection       Configuration    `json:"connection"`
	Policy           MonitoringConfig `json:"policy"`
	LatestRun        *CollectionRun   `json:"latest_run"`
	WorkerSeenAt     *time.Time       `json:"worker_seen_at"`
	WorkerRecent     bool             `json:"worker_recent"`
	ParticipantReady *bool            `json:"participant_ready"`
	PoolReady        *bool            `json:"pool_ready"`
}

type OverviewWalletPage struct {
	Rows      []OverviewWallet `json:"rows"`
	NextAfter *string          `json:"next_after"`
}

type OverviewWallet struct {
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	Enabled           bool       `json:"enabled"`
	Balance           *string    `json:"balance"`
	Frozen            *string    `json:"frozen"`
	ReadAt            *time.Time `json:"read_at"`
	LatestID          *string    `json:"latest_id"`
	AttemptedAt       *time.Time `json:"attempted_at"`
	LatestAvailable   bool       `json:"latest_available"`
	ConfirmedID       *string    `json:"confirmed_id"`
	ReferencesCurrent bool       `json:"references_current"`
	ApplicationState  *string    `json:"application_state"`
}

type OverviewDispatch struct {
	Control DispatchControl `json:"control"`
	Pending int             `json:"pending"`
	Review  int             `json:"review"`
}

type OverviewHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func (h *OverviewHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1/console/operations" {
		h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: []string{"state", "after", "limit"}}, auth.DecodeJSON(h.Service.Operations))
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: []string{"wallet_after"}, Optional: []string{"include_operations"}}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		var after string
		if json.Unmarshal(fields.Field("wallet_after"), &after) != nil {
			return nil, auth.ErrInput
		}
		var include bool
		if v := fields.Field("include_operations"); len(v) > 0 && json.Unmarshal(v, &include) != nil {
			return nil, auth.ErrInput
		}
		return h.Service.getOverview(ctx, token, after, include)
	})
}

func (s *Service) GetOverview(ctx context.Context, token, walletAfter string) (ConsoleOverview, error) {
	return s.getOverview(ctx, token, walletAfter, false)
}

func (s *Service) getOverview(ctx context.Context, token, walletAfter string, includeOperations bool) (ConsoleOverview, error) {
	var out ConsoleOverview
	if walletAfter != "" && !managedID(walletAfter) {
		return out, auth.ErrInput
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	access, err := s.auth.AuthorizeRead(ctx, tx, token, "overview")
	if err != nil {
		return out, err
	}
	// Follow the collector's policy-before-connection lock order.
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil {
		return out, err
	}
	config, err := s.config(ctx, tx, false)
	if err != nil {
		return out, err
	}
	now := time.Now().UTC()
	out = ConsoleOverview{AuthorityRevision: access.User.Revision, CheckedAt: now}
	if access.CanRead("accounts") || access.CanRead("dispatch") {
		out.ConnectionRevision = &config.Revision
	}
	if access.CanRead("accounts") {
		if section := overviewSection(ctx, tx, func(tx pgx.Tx) ([]OverviewAccount, error) {
			return s.readOverviewAccounts(ctx, tx, access, config, policy, now)
		}); section != nil {
			out.Accounts = *section
		}
	}
	if access.CanRead("balances") {
		out.Wallets = overviewSection(ctx, tx, func(tx pgx.Tx) (OverviewWalletPage, error) {
			return readOverviewWallets(ctx, tx, access, config, walletAfter)
		})
	}
	if access.CanRead("dispatch") {
		out.Dispatch = overviewSection(ctx, tx, func(tx pgx.Tx) (OverviewDispatch, error) {
			return s.readOverviewDispatch(ctx, tx, access, config)
		})
	}
	if access.AllData {
		if includeOperations && auth.APIKeyActor(ctx) == nil {
			out.Operations = overviewSection(ctx, tx, func(tx pgx.Tx) (operationPage, error) {
				if _, err := s.auth.AuthorizeAdminSession(ctx, tx, token); err != nil {
					return operationPage{}, err
				}
				return s.readOperationPage(ctx, tx, operationsQuery{State: "open", Limit: 15})
			})
		}
		out.WalletReview = overviewSection(ctx, tx, func(tx pgx.Tx) (int, error) {
			if _, err := s.auth.AuthorizeAdminSession(ctx, tx, token); err != nil {
				return 0, err
			}
			var count int
			err := tx.QueryRow(ctx, `SELECT count(*) FROM wallet_application_requests r WHERE `+walletApplicationObligationSQL).Scan(&count)
			return count, err
		})
		out.Admin = overviewSection(ctx, tx, func(tx pgx.Tx) (OverviewAdmin, error) {
			return s.readOverviewAdmin(ctx, tx, config, policy, now)
		})
		out.PricingReview = overviewSection(ctx, tx, func(tx pgx.Tx) (int, error) {
			if _, err := s.auth.AuthorizeAdminSession(ctx, tx, token); err != nil {
				return 0, err
			}
			var count int
			err := tx.QueryRow(ctx, `SELECT count(*) FROM pricing_changes WHERE state='needs_review'`).Scan(&count)
			return count, err
		})
	}
	if err = s.auth.RecheckReadAccess(ctx, tx, token, access); err != nil {
		return ConsoleOverview{}, err
	}
	return out, tx.Commit(ctx)
}

// A failed section leaves its card unknown while the other reads keep their snapshot.
func overviewSection[T any](ctx context.Context, tx pgx.Tx, read func(pgx.Tx) (T, error)) *T {
	section, err := tx.Begin(ctx)
	if err != nil {
		return nil
	}
	defer section.Rollback(ctx)
	value, err := read(section)
	if err != nil || section.Commit(ctx) != nil {
		return nil
	}
	return &value
}

func (s *Service) readOverviewAccounts(ctx context.Context, tx pgx.Tx, access auth.Access, c storedConfig, policy MonitoringConfig, now time.Time) ([]OverviewAccount, error) {
	scope, args, err := access.ScopeSQL(pgx.Identifier{"id"}, nil, 1)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+managedColumns+` FROM managed_accounts WHERE `+scope+` ORDER BY id LIMIT 10001`, args...)
	if err != nil {
		return nil, err
	}
	accounts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (storedAccount, error) { return scanManaged(row, c) })
	if err != nil || len(accounts) > 10000 {
		return nil, auth.ErrConflict
	}
	history, err := readCollectionHistories(ctx, tx, collectionAccountIDs(accounts))
	if err != nil {
		return nil, err
	}
	out := make([]OverviewAccount, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, OverviewAccount{Account: account.ManagedAccount, Observation: s.accountObservation(now, policy, account, c, history[account.ID])})
	}
	return out, nil
}

func readOverviewWallets(ctx context.Context, tx pgx.Tx, access auth.Access, c storedConfig, after string) (OverviewWalletPage, error) {
	out := OverviewWalletPage{Rows: []OverviewWallet{}}
	scope, args, err := access.ScopeSQL(nil, pgx.Identifier{"p", "id"}, 4)
	if err != nil {
		return out, err
	}
	rows, err := tx.Query(ctx, `SELECT p.id,p.name,p.enabled,
		CASE WHEN receipt.snapshot->'balance'->>'state'='reported' THEN receipt.snapshot->'balance'->>'value' END,
		CASE WHEN receipt.snapshot->'frozen_balance'->>'state'='reported' THEN receipt.snapshot->'frozen_balance'->>'value' END,
		(receipt.snapshot->>'read_at')::timestamptz,latest.id::text,latest.attempted_at,
		COALESCE(latest.snapshot->'read'->>'state'='available',false),confirmed.id::text,
		COALESCE(b.source_id=$2 AND latest.connection_revision=$3::bigint,false),application.state`+participantJoin+`
		LEFT JOIN LATERAL (SELECT id,attempted_at,connection_revision,snapshot FROM wallet_reads
			WHERE participant_id=p.id AND binding_id=b.id AND snapshot->>'unit'='native_wallet' ORDER BY id DESC LIMIT 1) latest ON true
		LEFT JOIN LATERAL (SELECT id,snapshot FROM wallet_reads
			WHERE participant_id=p.id AND binding_id=b.id AND snapshot->>'unit'='native_wallet'
			AND snapshot->'balance'->>'state'='reported' AND snapshot->'frozen_balance'->>'state'='reported' ORDER BY id DESC LIMIT 1) confirmed ON true
		CROSS JOIN LATERAL (SELECT COALESCE(confirmed.snapshot,latest.snapshot) AS snapshot) receipt
		LEFT JOIN LATERAL (SELECT (`+walletApplicationSnapshotSQL+`)->>'state' AS state
			FROM wallet_application_requests r WHERE r.participant_id=p.id ORDER BY r.id DESC LIMIT 1) application ON true
		WHERE p.deleted_at IS NULL AND p.id>$1 AND `+scope+` ORDER BY p.id LIMIT 101`, append([]any{after, c.SourceID, c.Revision}, args...)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var wallet OverviewWallet
		if err := rows.Scan(&wallet.ID, &wallet.Name, &wallet.Enabled, &wallet.Balance, &wallet.Frozen, &wallet.ReadAt,
			&wallet.LatestID, &wallet.AttemptedAt, &wallet.LatestAvailable, &wallet.ConfirmedID, &wallet.ReferencesCurrent, &wallet.ApplicationState); err != nil {
			return out, err
		}
		wallet.ReadAt, wallet.AttemptedAt = timeutil.UTC(wallet.ReadAt), timeutil.UTC(wallet.AttemptedAt)
		out.Rows = append(out.Rows, wallet)
	}
	if len(out.Rows) > 100 {
		out.Rows = out.Rows[:100]
		out.NextAfter = &out.Rows[99].ID
	}
	return out, rows.Err()
}

func (s *Service) readOverviewAdmin(ctx context.Context, tx pgx.Tx, c storedConfig, policy MonitoringConfig, now time.Time) (OverviewAdmin, error) {
	out := OverviewAdmin{Connection: c.Configuration, Policy: policy}
	var latestRun *string
	err := tx.QueryRow(ctx, `SELECT heartbeat_at,
		(SELECT id::text FROM collection_runs ORDER BY collection_runs.id DESC LIMIT 1)
		FROM monitoring_worker WHERE singleton`).Scan(&out.WorkerSeenAt, &latestRun)
	if err != nil {
		return out, err
	}
	out.WorkerSeenAt = timeutil.UTC(out.WorkerSeenAt)
	if out.WorkerSeenAt != nil {
		age := now.Sub(*out.WorkerSeenAt)
		out.WorkerRecent = age >= 0 && age < 15*time.Second
	}
	if latestRun != nil {
		run, err := readRun(ctx, tx, *latestRun)
		if err != nil {
			return out, err
		}
		out.LatestRun = &run
	}
	if c.SourceID != nil && c.CredentialSet {
		var participant, pool bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1`+participantJoin+` WHERE p.deleted_at IS NULL AND p.enabled AND b.source_id=$1),
			EXISTS(SELECT 1`+poolSummaryJoin+` WHERE c.revision=p.revision AND c.enabled AND c.source_id=$1)`, *c.SourceID).Scan(&participant, &pool)
		if err != nil {
			return out, err
		}
		out.ParticipantReady = &participant
		if participant {
			out.PoolReady = &pool
		}
	}
	return out, nil
}

func (s *Service) readOverviewDispatch(ctx context.Context, tx pgx.Tx, access auth.Access, c storedConfig) (OverviewDispatch, error) {
	var out OverviewDispatch
	var err error
	out.Control, err = s.readDispatchControl(ctx, tx, access, c)
	if err != nil {
		return out, err
	}
	scope, args, err := access.ScopeSQL(pgx.Identifier{"account_id"}, nil, 1)
	if err != nil {
		return out, err
	}
	err = tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE state IN ('pausing','paused','restoring')), count(*) FILTER (WHERE state='needs_review')
		FROM (SELECT DISTINCT ON (snapshot->>'id') snapshot->>'state' AS state FROM dispatch_events
		WHERE `+scope+` ORDER BY snapshot->>'id',id DESC) latest`, args...).Scan(&out.Pending, &out.Review)
	return out, err
}
