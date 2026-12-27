package connection

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/timeutil"
)

func walletProblems(ctx context.Context, tx pgx.Tx, sc operationScan) ([]operationIssue, error) {
	rows, err := tx.Query(ctx, `SELECT r.id::text,r.participant_id,b.source_id,p.name,r.attempted_at,
 COALESCE(x.recorded_at,r.attempted_at),COALESCE(COALESCE(x.snapshot,r.snapshot)->>'reason','unconfirmed'),
 COALESCE(o.round_id,''),COALESCE(a.pool_id,''),COALESCE(c.snapshot->>'record',''),
 b.ended_at IS NULL AND b.source_id=$1 AND p.enabled AND p.deleted_at IS NULL
 FROM wallet_application_requests r JOIN participants p ON p.id=r.participant_id JOIN participant_bindings b ON b.id=r.binding_id
 LEFT JOIN LATERAL (SELECT recorded_at,snapshot FROM wallet_application_results WHERE application_id=r.id ORDER BY id DESC LIMIT 1)x ON true
 LEFT JOIN allowance_operations o ON o.application_id=r.id LEFT JOIN allowance_rounds a ON a.id=o.round_id
 LEFT JOIN wallet_corrections c ON c.application_id=r.id WHERE `+walletApplicationObligationSQL, sc.c.SourceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (operationIssue, error) {
		row := operationIssue{Kind: "wallet", Action: "receipt", Reason: "unconfirmed"}
		var start, last time.Time
		var current bool
		err := r.Scan(&row.Application, &row.Member, &row.Source, &row.Name, &start, &last, &row.Result, &row.Round, &row.Pool, &row.Record, &current)
		row.Start, row.Attempt = operationTime(start), operationTime(last)
		if !current {
			row.Result = "identity_changed"
		} else if !sc.policy.Enabled || walletSourceBlocker(sc.c) != "" {
			row.Result = "checks_paused"
		}
		return row, err
	})
}

func (s *Service) quotaProblems(ctx context.Context, tx pgx.Tx, sc operationScan) ([]operationIssue, error) {
	accounts, err := s.readOverviewAccounts(ctx, tx, auth.Access{AllData: true}, sc.c, sc.policy, sc.now)
	if err != nil {
		return nil, err
	}
	var out []operationIssue
	for _, v := range accounts {
		a, obs := v.Account, v.Observation
		if !a.SourceCurrent || !a.Monitoring {
			continue
		}
		row := operationIssue{Kind: "stale", Account: a.ID, Name: a.Name, Action: "sync", Reason: obs.Freshness, Next: timeutil.UTC(obs.NextScheduledAt)}
		if obs.Snapshot != nil {
			row.SourceAt, row.Collected = timeutil.UTC(obs.Snapshot.SourceAt), operationTime(obs.Snapshot.ReceivedAt)
		}
		if j := obs.LatestAttempt; j != nil {
			row.Attempt, row.Result = timeutil.UTC(j.StartedAt), j.Reason
			if j.RetryAfter != nil && j.RetryAfter.After(sc.now) {
				row.Next = operationTime(*j.RetryAfter)
			}
		}
		switch {
		case a.IdentityState != "verified" || obs.Freshness == "identity_unverified":
			row.Kind, row.Action, row.Reason = "background", "account", "identity_changed"
		case !sc.policy.Enabled:
			continue
		case obs.Freshness == "fresh":
			sc.fresh[a.ID] = true
			continue
		case obs.Freshness == "missing" && sc.now.Sub(a.CreatedAt) < time.Duration(sc.policy.StaleAfterSeconds)*time.Second:
			continue
		}
		out = append(out, row)
	}
	return out, nil
}

func usageProblems(ctx context.Context, tx pgx.Tx, sc operationScan) ([]operationIssue, error) {
	if sc.c.SourceID == nil {
		return nil, nil
	}
	interval := time.Duration(sc.policy.UsageIntervalSeconds) * time.Second
	rows, err := tx.Query(ctx, `SELECT a.id,a.name,j.day,j.reason,j.state,j.updated_at,j.retry_at FROM usage_day_jobs j
 JOIN managed_accounts a ON a.id=j.account_id AND a.source_id=j.source_id AND a.resource_fingerprint=j.fingerprint
 WHERE j.source_id=$1 AND j.connection_revision=$2 AND j.state!='complete' AND
 (j.state IN ('waiting','blocked') OR j.day<$3::date AND j.state='partial' OR j.retry_at<$4)
 AND (NOT j.scheduled OR $5 AND a.monitoring)`, sc.c.SourceID, sc.c.Revision, sc.now.UTC().Truncate(24*time.Hour), sc.now.Add(-interval), sc.policy.Enabled && sc.policy.UsageEnabled)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (operationIssue, error) {
		var day, last, next time.Time
		row := operationIssue{Kind: "usage", Action: "usage"}
		err := r.Scan(&row.Account, &row.Name, &day, &row.Reason, &row.Result, &last, &next)
		row.Start, row.End = operationTime(day), operationTime(day.Add(24*time.Hour))
		row.Attempt, row.Next = operationTime(last), operationTime(next)
		return row, err
	})
	if err != nil || !sc.policy.Enabled || !sc.policy.UsageEnabled || sc.policy.UsageEnabledAt == nil {
		return out, err
	}
	rows, err = tx.Query(ctx, `SELECT a.id,a.name,d.day `+usageDayScheduleCandidates+` AND d.day::timestamp AT TIME ZONE 'UTC'<$4
 AND NOT EXISTS (SELECT 1 FROM usage_day_jobs j WHERE j.account_id=a.id AND j.source_id=a.source_id AND j.day=d.day AND NOT j.scheduled)`,
		*sc.c.SourceID, sc.c.Revision, sc.policy.UsageEnabledAt.UTC().Truncate(24*time.Hour), sc.now.Add(-interval))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var day time.Time
		row := operationIssue{Kind: "usage", Action: "usage", Reason: "missing_day", Result: "awaiting_collection"}
		if err = rows.Scan(&row.Account, &row.Name, &day); err != nil {
			return nil, err
		}
		row.Start, row.End = operationTime(day), operationTime(day.Add(24*time.Hour))
		out = append(out, row)
	}
	return out, rows.Err()
}

func allowanceProblems(ctx context.Context, tx pgx.Tx, sc operationScan) ([]operationIssue, error) {
	rows, err := tx.Query(ctx, `SELECT snapshot,next_check FROM allowance_rounds WHERE next_check IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []operationIssue
	for rows.Next() {
		var r allowanceRound
		var next time.Time
		if err = rows.Scan(&r, &next); err != nil {
			return nil, err
		}
		for _, l := range r.Lines {
			if l.State == "settled" || !r.expires(&l, sc.now) || l.pending() != nil {
				continue
			}
			if l.State != "review" && l.Reason == "" && !next.Before(sc.now.Add(-time.Minute)) {
				continue
			}
			row := operationIssue{Kind: "temporary", Reason: "recovery_delayed", Action: "round", Round: r.ID, Source: r.SourceID,
				Name: l.Name, Member: l.Participant, Pool: l.PoolID, Account: l.AccountID, End: operationTime(l.End), Next: operationTime(next), Result: l.Reason}
			if n := len(l.Operations); n > 0 {
				op := l.Operations[n-1]
				row.Attempt = operationTime(op.At)
				if op.Kind == "recover" || op.Kind == "return" {
					row.Application = op.Application
				}
			}
			out = append(out, row)
		}
	}
	return out, rows.Err()
}

func (s *Service) jobProblems(ctx context.Context, tx pgx.Tx, sc operationScan) ([]operationIssue, error) {
	if !sc.policy.Enabled || sc.c.SourceID == nil {
		return nil, nil
	}
	var records map[string]backgroundRecord
	var heartbeat *time.Time
	if err := tx.QueryRow(ctx, `SELECT heartbeat_at,background_results FROM monitoring_worker WHERE singleton`).Scan(&heartbeat, &records); err != nil {
		return nil, err
	}
	tasks, err := s.readBackgroundTasks(ctx, tx, sc.policy, sc.c, nil)
	if err != nil {
		return nil, err
	}
	var out []operationIssue
	if heartbeat != nil && sc.now.Sub(*heartbeat) > 15*time.Second {
		out = append(out, operationIssue{Kind: "background", Action: "jobs", Reason: "heartbeat_late", Name: "worker", Attempt: timeutil.UTC(heartbeat)})
	}
	for name, task := range tasks {
		rec := records[name]
		if name == backgroundCollection {
			if task.LastError == nil || task.LastRunAt != nil && task.LastRunAt.After(task.LastError.At) {
				continue
			}
			rec.LastError, rec.LastRunAt = task.LastError, task.LastRunAt
		} else if rec.Source != *sc.c.SourceID || rec.Connection != sc.c.Revision {
			continue
		}
		row := operationIssue{Kind: "background", Action: "jobs", Name: name, Record: name, Next: timeutil.UTC(task.NextRunAt), Attempt: timeutil.UTC(rec.LastRunAt)}
		if rec.LastError != nil && (rec.LastRunAt == nil || !rec.LastRunAt.After(rec.LastError.At)) {
			row.Reason = safeBackgroundReason(rec.LastError.Code)
			if slices.Contains([]string{"PENDING_ADJUSTMENT", "NATIVE_WALLET_WRITE_UNCONFIRMED", "ISSUANCE_IN_PROGRESS"}, row.Reason) {
				continue
			}
		} else if task.NextRunAt != nil && sc.now.Sub(*task.NextRunAt) > time.Duration(sc.policy.StaleAfterSeconds)*time.Second {
			row.Reason = "backlog"
		} else {
			continue
		}
		out = append(out, row)
	}
	return out, nil
}

func historyProblems(ctx context.Context, tx pgx.Tx, sc operationScan) ([]operationIssue, error) {
	var out []operationIssue
	q := reconciliationQuery{WalletApplicationQuery: WalletApplicationQuery{Limit: 100}, closedOnly: true}
	for {
		page, err := readReconciliation(ctx, tx, q, "", sc.now)
		if err != nil {
			return nil, err
		}
		for _, r := range page.Entries {
			if r.State == "unknown" || r.Version != weeklySettlementVersion {
				continue
			}
			for _, l := range r.Lines {
				if l.End.After(sc.now) || len(l.Findings) == 0 || slices.Contains(l.Findings, "pending_correction") || slices.Contains(l.Findings, "replaced") {
					continue
				}
				if l.Remaining == "0" && !slices.Contains(l.Findings, "incorrect_offset") {
					continue
				}
				kind := "missed"
				if l.Phase == "reclaim" {
					kind = "expired"
				}
				out = append(out, operationIssue{Kind: kind, Action: "history", Source: r.Source, Name: r.Name, Member: r.Participant, Pool: l.Pool, Account: l.Account, Record: r.ID,
					Reason: l.Findings[0], Result: "manual_review", End: operationTime(l.End), Application: r.Application, Attempt: operationTime(r.At)})
			}
		}
		if page.Next == nil {
			return out, nil
		}
		q.After = *page.Next
	}
}

func operationResolution(ctx context.Context, tx pgx.Tx, sc operationScan, prev operationIssue) (string, string, error) {
	if sc.c.SourceID == nil || *sc.c.SourceID != prev.Source || !sc.policy.Enabled || sc.c.reverificationRequired {
		return "paused", "", nil
	}
	// Losing scope, changing a blocker or starting a verification is not proof of recovery.
	switch prev.Section {
	case "quota":
		if !sc.fresh[prev.Account] {
			return "paused", "", nil
		}
	case "usage":
		var published bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM usage_day_jobs j JOIN managed_accounts a
		ON a.id=j.account_id AND a.source_id=j.source_id AND a.resource_fingerprint=j.fingerprint
		WHERE j.source_id=$1 AND j.account_id=$2 AND j.connection_revision=$3 AND j.day=$4::date
		AND j.published_capture_id IS NOT NULL AND (j.state='complete' OR j.state='partial' AND j.day=$5::date))`,
			prev.Source, prev.Account, sc.c.Revision, prev.Start, sc.now.UTC().Truncate(24*time.Hour)).Scan(&published)
		if err != nil || !published {
			return "paused", "", err
		}
	case "allowance":
		var round allowanceRound
		err := tx.QueryRow(ctx, `SELECT snapshot FROM allowance_rounds WHERE id=$1 AND source_id=$2`, prev.Round, prev.Source).Scan(&round)
		if errors.Is(err, pgx.ErrNoRows) {
			return "manual_review", "", nil
		}
		if err != nil {
			return "", "", err
		}
		for i, l := range round.Lines {
			if l.Participant != prev.Member || l.AccountID != prev.Account || l.PoolID != prev.Pool {
				continue
			}
			if l.State != "settled" {
				return "await_receipt", "", nil
			}
			if err := verifyAllowanceReceipts(ctx, tx, &round, i); err != nil {
				var block weeklyIssuanceBlock
				if errors.As(err, &block) {
					return "manual_review", "", nil
				}
				return "", "", err
			}
			return "recovered", round.ID, nil
		}
		return "manual_review", "", nil
	case "history":
		page, err := readReconciliation(ctx, tx, reconciliationQuery{WalletApplicationQuery: WalletApplicationQuery{Limit: 1, ParticipantID: prev.Member}, PoolID: prev.Pool}, prev.Record, sc.now)
		if err != nil {
			return "", "", err
		}
		for _, r := range page.Entries {
			for _, line := range r.Lines {
				if line.Pool == prev.Pool && line.Account == prev.Account && prev.End != nil && line.End.Equal(*prev.End) && line.Remaining == "0" && !slices.Contains(line.Findings, "pending_correction") && !slices.Contains(line.Findings, "incorrect_offset") {
					return "recovered", r.ID, nil
				}
			}
		}
		return "manual_review", "", nil
	case "weekly":
		if prev.Kind == "cycle" {
			var basis string
			err := tx.QueryRow(ctx, `SELECT basis FROM weekly_wallet_cycle_resolutions WHERE source_id=$1 AND account_id=$2 AND previous_end=$3 AND window_end=$4 AND evidence->>'previous_origin'=$5 ORDER BY decided_at DESC LIMIT 1`, prev.Source, prev.Account, prev.Start, prev.End, prev.Record).Scan(&basis)
			if errors.Is(err, pgx.ErrNoRows) {
				return "manual_review", "", nil
			}
			return "recovered", basis, err
		}
		if prev.Kind == "expired" && !sc.settledCredits[prev.Record] {
			member, err := readParticipant(ctx, tx, prev.Member, sc.c, false, false)
			if errors.Is(err, auth.ErrNotFound) {
				return "paused", "", nil
			}
			if err != nil {
				return "", "", err
			}
			book, err := readWeeklyIssuanceBook(ctx, tx, member)
			if err != nil {
				return "", "", err
			}
			for _, p := range book {
				if p.origin == prev.Record && selectedCredit(p, member.Binding.ID) && !p.recoveryUnverified && p.recovered != nil && p.recovered.Cmp(weeklyWalletAmount(p.Amount)) == 0 {
					return "recovered", p.origin, nil
				}
			}
			return "paused", "", nil
		}
	}
	if prev.Kind == "wallet" {
		var state, ledger string
		err := tx.QueryRow(ctx, `SELECT x.snapshot->>'state',COALESCE(x.snapshot#>>'{details,native_adjustment,ledger_id}','') FROM wallet_application_results x WHERE application_id=$1 ORDER BY id DESC LIMIT 1`, prev.Application).Scan(&state, &ledger)
		if errors.Is(err, pgx.ErrNoRows) {
			return "manual_review", "", nil
		}
		return state, ledger, err
	}
	if prev.Section == "weekly" && prev.Kind == "missed" {
		var id string
		err := tx.QueryRow(ctx, `SELECT w.id::text FROM weekly_wallet_issuances w JOIN participant_bindings b ON b.id=w.binding_id
   CROSS JOIN LATERAL jsonb_array_elements(w.snapshot->'contributions') j LEFT JOIN wallet_application_requests r ON r.id=w.application_id
   WHERE b.source_id=$1 AND b.participant_id=$2 AND j->>'pool_id'=$3 AND j->>'account_id'=$4 AND
   (j->>'period_end')::timestamptz=$5 AND j->>'phase'=$6 AND COALESCE(j->>'manual_mode','') IN ('','advance','fixed')
   AND (w.application_id IS NULL AND COALESCE(w.snapshot->>'delta',w.snapshot->>'amount')='0' OR (`+walletApplicationResolvedSQL+`) AND `+walletApplicationSnapshotSQL+`->>'state'='applied')
   ORDER BY w.id DESC LIMIT 1`, prev.Source, prev.Member, prev.Pool, prev.Account, prev.End, prev.Reason).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "paused", "", nil
		}
		return "applied", "issuance:" + id, err
	}
	return "recovered", "", nil
}
