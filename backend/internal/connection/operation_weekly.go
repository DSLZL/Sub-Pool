package connection

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/timeutil"
)

func (s *Service) weeklyProblems(ctx context.Context, tx pgx.Tx, sc operationScan) ([]operationIssue, error) {
	if sc.c.SourceID == nil {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT m.participant_id,x.name FROM pools p JOIN pool_contracts pc ON pc.pool_id=p.id AND pc.revision=p.revision
 JOIN pool_contract_participants m ON m.contract_id=pc.id JOIN participants x ON x.id=m.participant_id
 JOIN participant_bindings b ON b.id=m.binding_id AND b.ended_at IS NULL AND b.source_id=pc.source_id
 WHERE p.enabled AND pc.enabled AND pc.source_id=$1 AND x.enabled AND x.deleted_at IS NULL ORDER BY m.participant_id`, sc.c.SourceID)
	if err != nil {
		return nil, err
	}
	members, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (weeklyWalletRef, error) {
		var ref weeklyWalletRef
		err := r.Scan(&ref.ID, &ref.Name)
		return ref, err
	})
	if err != nil {
		return nil, err
	}
	preflight, err := readWeeklyWalletPreflight(ctx, tx, sc.c)
	if err != nil {
		return nil, err
	}
	var out []operationIssue
	for _, m := range members {
		waiting := operationIssue{Name: m.Name, Member: m.ID, Action: "weekly", Kind: "missed", State: "waiting"}
		env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, m.ID, nil)
		if err != nil {
			return nil, err
		}
		if !active {
			waiting.Reason = string(weeklyIssuanceEnvironmentBlocker(env))
			out = append(out, waiting)
			continue
		}
		pending, _, err := pendingWeeklyIssuance(ctx, tx, env.member)
		if err != nil {
			return nil, err
		}
		if pending != "" {
			continue
		}
		enabled := false
		for _, ref := range env.pools {
			p, err := s.readWeeklyWalletPool(ctx, tx, sc.c, ref.ID)
			if err != nil {
				return nil, err
			}
			row := waiting
			row.Pool = p.ID
			if !p.Control.Enabled && !p.Control.AutoAllocate {
				row.Reason = "automatic_disabled"
				out = append(out, row)
			}
			if !p.Control.active() {
				continue
			}
			if !p.current(sc.c) {
				row.Reason, row.Kind, row.State, row.Action = "account_unavailable", "background", "open", "account"
				if len(p.AccountIDs) > 0 {
					row.Account = p.AccountIDs[0]
				}
				out = append(out, row)
				continue
			}
			if _, err = s.auth.AuthorizeBackgroundAdmin(ctx, tx, p.Control.ActorID, p.Control.ActorRevision); err != nil {
				if !auth.BackgroundAuthorityLost(err) {
					return nil, err
				}
				row.Kind, row.Reason, row.State = "background", "authority_changed", "open"
				out = append(out, row)
				continue
			}
			enabled = true
		}
		if !enabled {
			continue
		}
		selected, err := s.weeklyIssuanceCandidate(ctx, tx, env, "", nil)
		if err != nil {
			return nil, err
		}
		entry := selected.entry
		for _, issue := range selected.issues {
			row := waiting
			row.Pool, row.Account, row.Reason = issue.PoolID, issue.AccountID, issue.Reason
			if issue.CycleConflict != nil {
				row.Kind, row.State, row.Action = "cycle", "open", "cycle"
				row.Start, row.End = operationTime(issue.CycleConflict.Previous.End), operationTime(issue.CycleConflict.Current.End)
				row.Record = issue.CycleConflict.PreviousOrigin
			}
			if issue.Reason == "usage_unavailable" || issue.Reason == "usage_conflict" {
				row.Action = "usage"
				for _, d := range entry.settlementDemands {
					if d.Account.ID == row.Account {
						row.Start, row.End = operationTime(d.Key.Range.Start), operationTime(d.Key.Range.End)
					}
				}
			}
			out = append(out, row)
		}
		if entry.Issuance == nil {
			continue
		}
		blocker := s.weeklyIssuanceCandidateBlocker(entry, "")
		for _, c := range entry.Issuance.Contributions {
			row := waiting
			row.Pool, row.Account, row.Start, row.End, row.Reason = c.PoolID, c.AccountID, operationTime(c.Start), operationTime(c.End), c.Phase
			row.Result = "eligible"
			if blocker != "" {
				row.Result = string(blocker)
			} else {
				row.State = "open"
				if preflight.BlockedReason != nil {
					row.Attempt = timeutil.UTC(preflight.CheckedAt)
					row.Next = timeutil.UTC(preflight.busyUntil)
					row.Result = string(*preflight.BlockedReason)
					row.State = "waiting"
				}
			}
			out = append(out, row)
		}
		if entry.calibration != nil && len(entry.calibration.scope.Expired) > 0 {
			proof, err := entry.calibration.readProtection(ctx, tx, env, sc.now)
			if err != nil {
				return nil, err
			}
			for _, credit := range proof.Credits {
				if credit.Complete && credit.Limit == "0" {
					sc.settledCredits[credit.Origin] = true
				}
				if credit.Cycle.End.After(sc.now) || credit.Limit == "0" && credit.Complete {
					continue
				}
				row := operationIssue{Kind: "expired", Action: "calibrate", Member: m.ID, Name: m.Name, Pool: credit.Cycle.PoolID, Account: credit.Cycle.AccountID,
					Start: operationTime(credit.Cycle.Start), End: operationTime(credit.Cycle.End), Reason: "expired_credit", Record: credit.Origin}
				if blocker != "" {
					row.Result = string(blocker)
				} else if !credit.Complete {
					row.Result = "usage_unavailable"
				}
				out = append(out, row)
			}
		}
	}
	return out, nil
}

// Standalone adjustments and corrections have no weekly phase for the issuance worker to visit.
func (s *Service) checkOutstandingOperation(ctx context.Context, c storedConfig, row operationIssue) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return err
	}
	out, err := scanWalletApplication(tx.QueryRow(ctx, `SELECT `+walletApplicationColumns+` FROM wallet_application_requests r
  JOIN participant_bindings b ON b.id=r.binding_id AND b.ended_at IS NULL
  JOIN participants p ON p.id=r.participant_id AND p.enabled AND p.deleted_at IS NULL
  WHERE r.id=$1 AND b.source_id=$2 AND r.snapshot->>'unit'='native_wallet' AND NOT (`+walletApplicationResolvedSQL+`)
  AND NOT EXISTS(SELECT 1 FROM allowance_operations WHERE application_id=r.id)
  AND NOT EXISTS(SELECT 1 FROM weekly_wallet_issuances WHERE application_id=r.id)
  AND NOT EXISTS(SELECT 1 FROM weekly_wallet_groups WHERE application_id=r.id)
	  AND NOT EXISTS(SELECT 1 FROM weekly_wallet_allocations WHERE application_id=r.id)`, row.Application, c.SourceID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || !weeklyReceiptUnresolved(out) {
		return err
	}
	member, err := readParticipant(ctx, tx, out.ParticipantID, c, false, true)
	if err != nil {
		return err
	}
	if member.Binding.ID != out.Details.Input.BindingID || member.Binding.UpstreamUserID != out.Details.UpstreamUserID || member.Binding.Identity == nil {
		return nil
	}
	if err = checkWeeklyWalletReceiptScope(ctx, tx, c, out); err != nil {
		return err
	}
	// Unchanged search results do not create another wallet receipt. Claim the read on the incident instead.
	row.Attempt, row.Next = operationTime(row.Last), operationTime(row.Last.Add(time.Minute))
	row.step(row.Last, "receipt_check", row.Application)
	claimed, err := tx.Exec(ctx, `UPDATE operation_incidents SET snapshot=$2 WHERE id=$1 AND closed_at IS NULL
	 AND COALESCE((snapshot->>'next_at')::timestamptz,'-infinity')<=$3
	 AND EXISTS(SELECT FROM monitoring_config WHERE enabled) AND EXISTS(SELECT FROM connection_config WHERE revision=$4)`,
		row.ID, row, row.Last, c.Revision)
	if err != nil || claimed.RowsAffected() != 1 {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	kind, secret, err := s.decrypt(c)
	if err != nil {
		return err
	}
	if _, _, verified := s.boundWalletFields(ctx, c, kind, secret, member.Binding.UpstreamUserID, member.Binding.Identity); !verified {
		return nil
	}
	_, err = s.observeWeeklyIssuance(ctx, c, out, "", "wallet_reconciliation", "")
	return err
}
