package connection

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/identifier"
)

type ManualIssuanceBatch struct {
	ID    string               `json:"id"`
	Items []ManualIssuanceItem `json:"items"`
}
type ManualPreviewInput struct {
	RequestID string `json:"request_id"`
	Retry     bool   `json:"retry"`
}
type ManualConfirmInput struct {
	RequestID    string `json:"request_id"`
	Basis        string `json:"basis"`
	ReclaimLimit string `json:"reclaim_limit,omitempty"`
}

func (s *Service) manualSession(ctx context.Context, token string) (pgx.Tx, auth.Identity, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, auth.Identity{}, err
	}
	actor, err := s.auth.AuthorizeAdminSession(ctx, tx, token)
	if err != nil {
		tx.Rollback(ctx)
		return nil, auth.Identity{}, err
	}
	return tx, actor, nil
}

func (s *Service) PlanManualIssuance(ctx context.Context, token string, in ManualIssuanceInput) (ManualIssuanceBatch, error) {
	var batch ManualIssuanceBatch
	if !in.valid() {
		return batch, auth.ErrInput
	}
	tx, actor, err := s.manualSession(ctx, token)
	if err != nil {
		return batch, err
	}
	defer tx.Rollback(ctx)
	selected, names, err := s.manualSelections(ctx, tx, actor, in)
	if err != nil {
		return batch, err
	}
	batch.ID, err = identifier.New()
	if err != nil {
		return batch, err
	}
	now := s.monitoringNow().UTC().Truncate(time.Microsecond)
	for _, m := range in.Members {
		id, err := identifier.New()
		if err != nil {
			return batch, err
		}
		row := ManualIssuanceItem{manualTerms: in.manualTerms, BatchID: batch.ID, RequestID: id, ParticipantID: m.ID, Name: names[m.ID], CreatedAt: now, State: "draft", Lines: []manualLine{}}
		batch.Items = append(batch.Items, row)
	}
	// Freeze the complete selection before individual wallet reads. Failed rows never redistribute their amount.
	_, err = tx.CopyFrom(ctx, pgx.Identifier{"manual_issuance_items"}, []string{"request_id", "batch_id", "actor_id", "participant_id", "created_at", "selection", "snapshot"},
		pgx.CopyFromSlice(len(batch.Items), func(i int) ([]any, error) {
			row := batch.Items[i]
			return []any{row.RequestID, batch.ID, actor.ID, row.ParticipantID, now, selected[row.ParticipantID], row}, nil
		}))
	if err != nil {
		return batch, err
	}
	return batch, s.finish(ctx, tx, token, true)
}

func (s *Service) manualSelections(ctx context.Context, tx pgx.Tx, actor auth.Identity, in ManualIssuanceInput) (map[string]*manualSelection, map[string]string, error) {
	c, err := s.config(ctx, tx, false)
	if err != nil {
		return nil, nil, err
	}
	if c.SourceID == nil || c.reverificationRequired {
		return nil, nil, auth.ErrConflict
	}
	selected := map[string]*manualSelection{}
	names := map[string]string{}
	ids := make([]string, 0, len(in.Members))
	for _, m := range in.Members {
		ids = append(ids, m.ID)
	}
	for _, pick := range in.Pools {
		pool, err := s.readWeeklyWalletPool(ctx, tx, c, pick.ID)
		if err != nil {
			return nil, nil, err
		}
		if pick.Revision != pool.Revision {
			return nil, nil, auth.ErrConflict
		}
		for _, id := range pick.Accounts {
			if !slices.Contains(pool.AccountIDs, id) {
				return nil, nil, auth.ErrConflict
			}
		}
		rows, err := tx.Query(ctx, `SELECT p.id,p.name,p.revision::text,m.binding_id::text,m.share_units
    FROM pool_contract_participants m JOIN participants p ON p.id=m.participant_id
    JOIN pool_contracts pc ON pc.id=m.contract_id
    WHERE m.contract_id=$1 AND p.id=ANY($2::text[]) AND pc.source_id=$3 AND pc.enabled`, pool.ContractID, ids, c.SourceID)
		if err != nil {
			return nil, nil, err
		}
		used := false
		for rows.Next() {
			var id, name, revision, binding string
			var units int64
			if err = rows.Scan(&id, &name, &revision, &binding, &units); err != nil {
				rows.Close()
				return nil, nil, err
			}
			used = true
			if selected[id] == nil {
				selected[id] = &manualSelection{SourceID: *c.SourceID, ConnectionRevision: c.Revision, ActorRevision: actor.Revision, BindingID: binding, ParticipantRevision: revision}
				names[id] = name
			}
			v := selected[id]
			if v.BindingID != binding || v.ParticipantRevision != revision || len(v.Targets)+len(pick.Accounts) > 500 {
				rows.Close()
				return nil, nil, auth.ErrConflict
			}
			for _, account := range pick.Accounts {
				v.Targets = append(v.Targets, manualTarget{weeklyWalletAccountKey: weeklyWalletAccountKey{pick.ID, account}, PoolRevision: pool.Revision, ContractID: pool.ContractID, Units: units})
			}
		}
		if err = rows.Err(); err != nil {
			return nil, nil, err
		}
		if !used {
			return nil, nil, auth.ErrConflict
		}
	}
	return selected, names, in.allocate(selected)
}

type manualSourcesInput struct {
	Pools   []manualPool `json:"pools"`
	Members []string     `json:"members"`
}

type manualSources struct {
	Reference bool `json:"reference"`
	Previous  bool `json:"previous"`
}

// Availability is read-only. A later preview binds the actual amounts and checks the complete wallet.
func (s *Service) manualIssuanceSources(ctx context.Context, token string, input manualSourcesInput) (manualSources, error) {
	var available manualSources
	in := ManualIssuanceInput{manualTerms: manualTerms{Mode: "advance", Source: "reference", Distribution: "basis", Split: "basis"}, Pools: input.Pools}
	for _, id := range input.Members {
		in.Members = append(in.Members, manualMember{manualAmount: manualAmount{ID: id}})
	}
	if !in.valid() {
		return available, auth.ErrInput
	}
	tx, actor, err := s.manualSession(ctx, token)
	if err != nil {
		return available, err
	}
	defer tx.Rollback(ctx)
	selections, _, err := s.manualSelections(ctx, tx, actor, in)
	if err != nil {
		return available, err
	}
	estimates := make(map[string]*weeklyWalletEstimate)
	now := s.monitoringNow()
	for _, id := range input.Members {
		env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, id, &weeklyWalletManual{token: token})
		if err != nil {
			return available, err
		}
		if !active || env.member.Binding.ID != selections[id].BindingID {
			continue
		}
		env.estimates = estimates
		book, err := readWeeklyIssuanceBook(ctx, tx, env.member)
		if err != nil {
			return available, err
		}
		ref, previous := true, true
		for _, target := range selections[id].Targets {
			p, err := s.readWeeklyWalletPool(ctx, tx, env.config, target.PoolID)
			if err != nil {
				return available, err
			}
			if !slices.Contains(p.ReadyAccounts, target.AccountID) {
				ref, previous = false, false
				break
			}
			a, err := readManaged(ctx, tx, target.AccountID, env.config, false)
			if err != nil {
				return available, err
			}
			line, _, err := readManualLine(ctx, tx, env, p, "", a, target.Units, target, book, now)
			if _, blocked := errors.AsType[weeklyIssuanceBlock](err); blocked {
				ref, previous = false, false
				break
			}
			if err != nil {
				return available, err
			}
			ref = ref && line.Reference != nil
			previous = previous && line.Previous != nil
		}
		available.Reference = available.Reference || ref
		available.Previous = available.Previous || previous
		if available.Reference && available.Previous {
			break
		}
	}
	return available, s.finish(ctx, tx, token, true)
}

const manualItemSQL = `SELECT m.snapshot,m.selection,COALESCE(m.proof,'{}'::jsonb),w.id::text,w.application_id::text,
 ` + walletApplicationSnapshotSQL + `->>'state',` + walletApplicationSnapshotSQL + `->>'dispatch_state',` + walletApplicationSnapshotSQL + `->>'reason'
 FROM manual_issuance_items m LEFT JOIN weekly_wallet_issuances w ON w.id=m.issuance_id
 LEFT JOIN wallet_application_requests r ON r.id=w.application_id WHERE m.actor_id=$1 `

func scanManualItem(row pgx.Row) (manualWork, error) {
	var w manualWork
	var issuance, application, state, dispatch, reason *string
	err := row.Scan(&w.row, &w.selection, &w.proof, &issuance, &application, &state, &dispatch, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return w, auth.ErrNotFound
	}
	if err != nil || issuance == nil {
		return w, err
	}
	w.row.IssuanceID, w.row.State = *issuance, "applied"
	if application != nil {
		w.row.ApplicationID, w.row.State = *application, "unknown"
		if reason != nil {
			w.row.Reason = *reason
		}
		if state != nil && dispatch != nil {
			switch {
			case *state == "applied" || *state == "pending":
				w.row.State = *state
			case *dispatch == "not_dispatched" && *state == "rejected":
				w.row.State = "not_dispatched"
			}
		}
	}
	return w, nil
}

func (s *Service) GetManualIssuance(ctx context.Context, token string, in idInput) (ManualIssuanceBatch, error) {
	out := ManualIssuanceBatch{ID: in.ID, Items: []ManualIssuanceItem{}}
	if in.ID != "" && !managedID(in.ID) {
		return out, auth.ErrInput
	}
	tx, actor, err := s.manualSession(ctx, token)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, manualItemSQL+`AND m.batch_id=COALESCE(NULLIF($2,''),(SELECT batch_id FROM manual_issuance_items WHERE actor_id=$1 ORDER BY created_at DESC LIMIT 1))
 ORDER BY m.created_at,m.participant_id,m.request_id`, actor.ID, in.ID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		w, err := scanManualItem(rows)
		if err != nil {
			return out, err
		}
		out.ID = w.row.BatchID
		out.Items = append(out.Items, w.row)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	if in.ID != "" && len(out.Items) == 0 {
		return out, auth.ErrNotFound
	}
	return out, s.finish(ctx, tx, token, true)
}

func (s *Service) readManualItem(ctx context.Context, token, id string) (manualWork, error) {
	if !managedID(id) {
		return manualWork{}, auth.ErrInput
	}
	tx, actor, err := s.manualSession(ctx, token)
	if err != nil {
		return manualWork{}, err
	}
	defer tx.Rollback(ctx)
	return scanManualItem(tx.QueryRow(ctx, manualItemSQL+`AND m.request_id=$2`, actor.ID, id))
}

func (s *Service) PreviewManualIssuance(ctx context.Context, token string, in ManualPreviewInput) (ManualIssuanceItem, error) {
	var empty ManualIssuanceItem
	if !managedID(in.RequestID) {
		return empty, auth.ErrInput
	}
	tx, actor, err := s.manualSession(ctx, token)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback(ctx)
	work, err := scanManualItem(tx.QueryRow(ctx, manualItemSQL+`AND m.request_id=$2 FOR UPDATE OF m`, actor.ID, in.RequestID))
	if err != nil {
		return empty, err
	}
	row := &work.row
	if in.Retry {
		if row.State != "not_dispatched" {
			return empty, auth.ErrConflict
		}
		id, err := identifier.New()
		if err != nil {
			return empty, err
		}
		*row = ManualIssuanceItem{manualTerms: row.manualTerms, BatchID: row.BatchID, ParticipantID: row.ParticipantID, Name: row.Name,
			RequestID: id, Replaces: row.RequestID, CreatedAt: s.monitoringNow().UTC().Truncate(time.Microsecond), State: "draft", Lines: []manualLine{}}
		tag, err := tx.Exec(ctx, `INSERT INTO manual_issuance_items(request_id,batch_id,actor_id,participant_id,created_at,selection,snapshot,replaces)
     VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(replaces) DO NOTHING`, id, row.BatchID, actor.ID, row.ParticipantID, row.CreatedAt, work.selection, row, row.Replaces)
		if err != nil {
			return empty, err
		}
		if tag.RowsAffected() != 1 {
			return empty, auth.ErrConflict
		}
	} else if row.State != "draft" {
		return *row, nil
	}
	work.proof = manualProof{Lines: []manualLine{}}
	err = s.quoteManualWallet(allowUpstreamWait(ctx), tx, token, &work)
	if err != nil {
		block, ok := errors.AsType[weeklyIssuanceBlock](err)
		if !ok {
			return empty, err
		}
		row.State, row.Reason = "blocked", string(block)
	}
	row.Lines, row.UsagePending = work.proof.Lines, work.proof.Pending
	if _, err = tx.Exec(ctx, `UPDATE manual_issuance_items SET snapshot=$2,proof=$3 WHERE request_id=$1`, row.RequestID, row, work.proof); err != nil {
		return empty, err
	}
	if err = s.finish(ctx, tx, token, true); err != nil {
		return empty, err
	}
	return *row, nil
}

func (s *Service) ApplyManualIssuance(ctx context.Context, token string, in ManualConfirmInput) (ManualIssuanceItem, error) {
	var empty ManualIssuanceItem
	work, err := s.readManualItem(ctx, token, in.RequestID)
	if err != nil {
		return empty, err
	}
	row := work.row
	if row.Basis == "" || row.Basis != in.Basis {
		return empty, auth.ErrConflict
	}
	if row.State != "ready" {
		return row, nil
	}
	limit := ""
	if r := row.Issuance.Reclaim; r != nil && r.Amount != "0" {
		limit = r.Amount
	}
	if in.ReclaimLimit != limit {
		return empty, auth.ErrConflict
	}
	manual := work.manual(token)
	manual.reclaimConfirmation = in.ReclaimLimit
	_, err = s.applyWeeklyIssuance(ctx, work.selection.Targets[0].PoolID, row.ParticipantID, manual)
	if err != nil {
		var failure *auth.Failure
		if !errors.As(err, &failure) || failure.Code != "WEEKLY_ISSUANCE_BLOCKED" && failure.Code != "WEEKLY_ISSUANCE_UNAVAILABLE" {
			return empty, err
		}
		if failure.Reason == "ISSUANCE_IN_PROGRESS" {
			return empty, auth.ErrConflict
		}
		// Only close an unlinked row. A committed intent always wins, including a lost response.
		_, err = s.pool.Exec(ctx, `UPDATE manual_issuance_items SET snapshot=snapshot || jsonb_build_object('state','not_dispatched','reason',$2::text)
    WHERE request_id=$1 AND issuance_id IS NULL AND snapshot->>'state'='ready'`, row.RequestID, failure.Reason)
		if err != nil {
			return empty, err
		}
	}
	result, err := s.readManualItem(ctx, token, in.RequestID)
	return result.row, err
}
