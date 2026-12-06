package connection

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
)

type weeklyWalletCycleConflict struct {
	Previous            weeklyWalletCycle  `json:"previous"`
	Current             weeklyWalletCycle  `json:"current"`
	PreviousObservation *NativeWeeklyPoint `json:"previous_observation"`
	CurrentObservation  NativeWeeklyPoint  `json:"current_observation"`
	ResetObservation    *NativeWeeklyPoint `json:"reset_observation,omitempty"`
	ParticipantID       string             `json:"participant_id"`
	PreviousOrigin      string             `json:"previous_origin"`
	Basis               string             `json:"basis"`
}

type weeklyWalletCycleResolution struct {
	previous weeklyWalletCycle
	current  weeklyWalletCycle
	anchor   time.Time
	decision string
	basis    string
}

func walletCycleIdentity(account storedAccount, view *NativeWeeklyCurrent) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%x:%s",
		account.SourceID, account.UpstreamID, account.fingerprint, view.management))))
}

func walletObservedCycle(key weeklyWalletAccountKey, period *ObservationPeriod) weeklyWalletCycle {
	return weeklyWalletCycle{
		weeklyWalletAccountKey: key,
		Start:                  period.StartAt.UTC().Truncate(time.Microsecond),
		End:                    period.EndAt.UTC().Truncate(time.Microsecond),
	}
}

func readWeeklyCycleResolutions(ctx context.Context, tx pgx.Tx, key weeklyWalletAccountKey, source, identity string) ([]weeklyWalletCycleResolution, error) {
	rows, err := tx.Query(ctx, `SELECT previous_start,previous_end,window_start,window_end,anchor_end,decision,basis,evidence
		FROM weekly_wallet_cycle_resolutions WHERE source_id=$1 AND account_id=$2 AND account_identity=$3
		ORDER BY decided_at,window_end`, source, key.AccountID, identity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var resolutions []weeklyWalletCycleResolution
	for rows.Next() {
		var r weeklyWalletCycleResolution
		var raw []byte
		if err = rows.Scan(&r.previous.Start, &r.previous.End, &r.current.Start, &r.current.End,
			&r.anchor, &r.decision, &r.basis, &raw); err != nil {
			return nil, err
		}
		var evidence weeklyWalletCycleConflict
		if err = json.Unmarshal(raw, &evidence); err != nil {
			return nil, err
		}
		r.previous.weeklyWalletAccountKey, r.current.weeklyWalletAccountKey = key, key
		r.previous.AnchorEnd = evidence.Previous.AnchorEnd
		resolutions = append(resolutions, r)
	}
	return resolutions, rows.Err()
}

func applyWeeklyCycleResolutions(book weeklyIssuanceBook, key weeklyWalletAccountKey, resolutions []weeklyWalletCycleResolution) {
	for i := range book {
		item := &book[i]
		if item.weeklyWalletAccountKey != key {
			continue
		}
		for _, r := range resolutions {
			anchor := item.phaseEnd()
			drift := item.End.Sub(r.previous.End)
			if !anchor.Equal(r.previous.phaseEnd()) && (drift < -nativeResetDrift || drift > nativeResetDrift) {
				continue
			}
			item.AnchorEnd, item.Resolution = &anchor, r.basis
			if r.decision == "same_cycle" {
				item.Start, item.End = r.current.Start, r.current.End
			} else if item.End.After(r.current.Start) {
				item.End = r.current.Start
			}
		}
	}
}

func latestWeeklyCyclePosition(book weeklyIssuanceBook, key weeklyWalletAccountKey) *weeklyIssuancePosition {
	var previous *weeklyIssuancePosition
	for i := range book {
		item := &book[i]
		if item.weeklyWalletAccountKey == key && !item.retry && (previous == nil || item.End.After(previous.End)) {
			previous = item
		}
	}
	return previous
}

func selectWeeklyWalletCycle(cycle weeklyWalletCycle, observed time.Time, previous *weeklyIssuancePosition, resolutions []weeklyWalletCycleResolution) (weeklyWalletCycle, bool) {
	for _, r := range slices.Backward(resolutions) {
		if !cycle.Start.Equal(r.current.Start) || !cycle.End.Equal(r.current.End) {
			continue
		}
		anchor := r.anchor
		if previous != nil && previous.End.After(cycle.Start.Add(nativeResetDrift)) && !previous.phaseEnd().Equal(anchor) {
			if previous.Resolution != r.basis || r.decision != "same_cycle" {
				return cycle, false
			}
			anchor = previous.phaseEnd()
		}
		cycle.AnchorEnd, cycle.Resolution = &anchor, r.basis
		return cycle, true
	}
	if previous != nil && previous.Resolution != "" && cycle.Start.Before(previous.End.Add(-nativeResetDrift)) {
		for _, r := range resolutions {
			if r.basis == previous.Resolution {
				return normalizeWeeklyIssuanceCycle(cycle, observed, previous)
			}
		}
		return cycle, false
	}
	return normalizeWeeklyIssuanceCycle(cycle, observed, previous)
}

type weeklyObservedCycle struct {
	cycle       weeklyWalletCycle
	identity    string
	resolutions []weeklyWalletCycleResolution
}

func readObservedWeeklyCycle(ctx context.Context, tx pgx.Tx, account storedAccount, pool weeklyWalletPool, view *NativeWeeklyCurrent) (weeklyObservedCycle, error) {
	key := weeklyWalletAccountKey{pool.ID, account.ID}
	cycle := walletObservedCycle(key, view.Period)
	identity := walletCycleIdentity(account, view)
	resolutions, err := readWeeklyCycleResolutions(ctx, tx, key, account.SourceID, identity)
	return weeklyObservedCycle{cycle: cycle, identity: identity, resolutions: resolutions}, err
}

func resolveWeeklyWalletCycle(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, account storedAccount,
	pool weeklyWalletPool, view *NativeWeeklyCurrent, book weeklyIssuanceBook) (weeklyWalletCycle, *weeklyWalletCycleConflict, error) {
	observed, err := readObservedWeeklyCycle(ctx, tx, account, pool, view)
	if err != nil {
		return observed.cycle, nil, err
	}
	return observed.resolve(ctx, tx, env, account, pool, view, book)
}

func (observed weeklyObservedCycle) resolve(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, account storedAccount,
	pool weeklyWalletPool, view *NativeWeeklyCurrent, book weeklyIssuanceBook) (weeklyWalletCycle, *weeklyWalletCycleConflict, error) {
	cycle := observed.cycle
	key := cycle.weeklyWalletAccountKey
	applyWeeklyCycleResolutions(book, key, observed.resolutions)
	previous := latestWeeklyCyclePosition(book, key)
	if resolved, ok := selectWeeklyWalletCycle(cycle, view.Observation.At, previous, observed.resolutions); ok {
		return resolved, nil, nil
	}
	review := &weeklyWalletCycleConflict{
		Previous: previous.weeklyWalletCycle, Current: cycle, CurrentObservation: *view.Observation,
		ParticipantID: env.member.ID, PreviousOrigin: previous.origin,
	}
	var point NativeWeeklyPoint
	var seconds, nanos int64
	windowEnd := previous.End
	err := tx.QueryRow(ctx, `SELECT observation_id::text,observed_seconds,observed_nanoseconds,used_percent
		FROM weekly_observation_projections WHERE account_id=$1 AND source_id=$2 AND NOT excluded AND used_percent IS NOT NULL
	AND period_end_seconds BETWEEN $3 AND $4 AND (observed_seconds,observed_nanoseconds) < ($5,$6)
		ORDER BY observed_seconds DESC,observed_nanoseconds DESC,observation_id DESC LIMIT 1`,
		account.ID, account.SourceID, windowEnd.Add(-nativeResetDrift).Unix(), windowEnd.Add(nativeResetDrift).Unix(),
		view.Observation.At.Unix(), int32(view.Observation.At.Nanosecond())).Scan(&point.ID, &seconds, &nanos, &point.UsedPercent)
	if err == nil {
		point.At = time.Unix(seconds, nanos).UTC()
		review.PreviousObservation = &point
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return cycle, nil, err
	}
	if review.PreviousObservation != nil && review.PreviousObservation.At.Before(cycle.Start) {
		var resetPoint NativeWeeklyPoint
		err = tx.QueryRow(ctx, `SELECT observation_id::text,observed_seconds,observed_nanoseconds,used_percent
			FROM weekly_observation_projections WHERE account_id=$1 AND source_id=$2 AND NOT excluded
			AND period_end_seconds BETWEEN $3 AND $4 AND (observed_seconds,observed_nanoseconds) >= ($5,$6)
			AND (observed_seconds,observed_nanoseconds) <= ($7,$8) AND used_percent::numeric < $9::text::numeric
			ORDER BY observed_seconds,observed_nanoseconds,observation_id LIMIT 1`, account.ID, account.SourceID,
			cycle.End.Add(-nativeResetDrift).Unix(), cycle.End.Add(nativeResetDrift).Unix(), cycle.Start.Unix(), int32(cycle.Start.Nanosecond()),
			view.Observation.At.Unix(), int32(view.Observation.At.Nanosecond()), review.PreviousObservation.UsedPercent).
			Scan(&resetPoint.ID, &seconds, &nanos, &resetPoint.UsedPercent)
		if err == nil {
			resetPoint.At = time.Unix(seconds, nanos).UTC()
			review.ResetObservation = &resetPoint
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return cycle, nil, err
		}
	}
	body, err := json.Marshal([]any{review, observed.identity, account.Revision, pool.ContractID, env.config.Revision, env.member.Binding.ID, env.member.Revision})
	if err != nil {
		return cycle, nil, err
	}
	review.Basis = fmt.Sprintf("%x", sha256.Sum256(body))
	return cycle, review, nil
}

type WeeklyWalletCycleInput struct {
	PoolID        string `json:"pool_id"`
	AccountID     string `json:"account_id"`
	ParticipantID string `json:"participant_id"`
	Basis         string `json:"basis"`
	Decision      string `json:"decision"`
}

func (s *Service) ResolveWeeklyWalletCycle(ctx context.Context, token string, input WeeklyWalletCycleInput) (WeeklyWalletCycleInput, error) {
	if !managedID(input.PoolID) || !managedID(input.AccountID) || !managedID(input.ParticipantID) ||
		len(input.Basis) != sha256.Size*2 || input.Decision != "same_cycle" && input.Decision != "new_cycle" {
		return input, auth.ErrInput
	}
	if _, err := hex.DecodeString(input.Basis); err != nil {
		return input, auth.ErrInput
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return input, err
	}
	defer tx.Rollback(ctx)
	actor, err := s.auth.AuthorizeAdminSession(ctx, tx, token)
	if err != nil {
		return input, err
	}
	if err = lockWallet(ctx, tx, input.ParticipantID); err != nil {
		return input, err
	}
	env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, input.ParticipantID, nil)
	if err != nil {
		return input, err
	}
	if !active || !slices.ContainsFunc(env.pools, func(p weeklyWalletRef) bool { return p.ID == input.PoolID }) {
		return input, auth.ErrConflict
	}
	if err = lockWallet(ctx, tx, nativeWalletLockKey(env.member.Binding.SourceID, env.member.Binding.UpstreamUserID)); err != nil {
		return input, err
	}
	p, err := s.readWeeklyWalletPool(ctx, tx, env.config, input.PoolID)
	if err != nil {
		return input, err
	}
	if !slices.Contains(p.ReadyAccounts, input.AccountID) {
		return input, auth.ErrConflict
	}
	account, err := readManaged(ctx, tx, input.AccountID, env.config, true)
	if err != nil {
		return input, err
	}
	now := s.monitoringNow()
	view, _, err := readNativeWeeklyPlan(ctx, tx, account, env.config, env.policy, now)
	if err != nil {
		return input, err
	}
	if !view.activeCycle(now) || view.State == "source_stale" {
		return input, auth.ErrConflict
	}
	observed, err := readObservedWeeklyCycle(ctx, tx, account, p, view)
	if err != nil {
		return input, err
	}
	cycle, identity := observed.cycle, observed.identity
	for _, r := range observed.resolutions {
		if cycle.Start.Equal(r.current.Start) && cycle.End.Equal(r.current.End) {
			if r.basis == input.Basis && r.decision == input.Decision {
				return input, tx.Commit(ctx)
			}
			return input, auth.ErrConflict
		}
	}
	if id, _, err := pendingWeeklyIssuance(ctx, tx, env.member); err != nil {
		return input, err
	} else if id != "" {
		return input, auth.ErrConflict
	}
	book, err := readWeeklyIssuanceBook(ctx, tx, env.member)
	if err != nil {
		return input, err
	}
	_, review, err := observed.resolve(ctx, tx, env, account, p, view, book)
	if err != nil {
		return input, err
	}
	if review == nil || review.Basis != input.Basis || review.PreviousObservation == nil ||
		!review.PreviousObservation.At.Before(review.CurrentObservation.At) {
		return input, auth.ErrConflict
	}
	anchor := review.Previous.phaseEnd()
	if input.Decision == "new_cycle" {
		if !review.Previous.Start.Before(cycle.Start) || review.ResetObservation == nil {
			return input, auth.ErrConflict
		}
		anchor = cycle.End
	}
	if _, err = tx.Exec(ctx, `INSERT INTO weekly_wallet_cycle_resolutions
		(source_id,account_id,account_identity,previous_start,previous_end,window_start,window_end,anchor_end,decision,basis,actor_id,decided_at,evidence)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		account.SourceID, account.ID, identity, review.Previous.Start, review.Previous.End, cycle.Start, cycle.End,
		anchor, input.Decision, review.Basis, actor.ID, now, review); err != nil {
		return input, err
	}
	if _, err = audit.Record(ctx, tx, audit.Entry{ActorID: &actor.ID, Action: "pool.weekly_wallet.resolve_cycle",
		Outcome: "succeeded", TargetType: "account", TargetID: account.ID, Revision: &account.Revision, SourceID: env.config.SourceID}); err != nil {
		return input, err
	}
	if _, err = s.auth.AuthorizeAdminSession(ctx, tx, token); err != nil {
		return input, err
	}
	return input, tx.Commit(ctx)
}

func (s *Service) weeklyWalletCycleConflicts(ctx context.Context, tx pgx.Tx, c storedConfig, p weeklyWalletPool, history WeeklyWalletStatus) ([]weeklyWalletCycleConflict, error) {
	if len(p.ReadyAccounts) == 0 || !p.Eligible {
		return nil, nil
	}
	type memberPosition struct {
		member string
		end    time.Time
	}
	members, _, err := readWeeklyWalletShares(ctx, tx, p.ContractID)
	if err != nil {
		return nil, err
	}
	positions := make(map[string]memberPosition)
	remember := func(account, member string, end time.Time) {
		if _, current := members[member]; current && end.After(positions[account].end) {
			positions[account] = memberPosition{member, end}
		}
	}
	for _, entry := range history.Issuances {
		if entry.State == "applied" {
			for _, part := range entry.Issuance.Contributions {
				if part.PoolID == p.ID {
					remember(part.AccountID, entry.ParticipantID, part.End)
				}
			}
		}
	}
	for _, entry := range history.Groups {
		if entry.State == "applied" {
			for _, part := range entry.Group.Contributions {
				if part.PoolID == p.ID && part.Phase != "unfunded" {
					remember(part.AccountID, entry.ParticipantID, part.End)
				}
			}
		}
	}
	if len(p.AccountIDs) == 1 {
		for _, entry := range history.Entries {
			if entry.State == "applied" {
				remember(p.AccountIDs[0], entry.ParticipantID, entry.PeriodEnd)
			}
		}
	}
	if len(positions) == 0 {
		return nil, nil
	}
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil || !policy.Enabled {
		return nil, err
	}
	now := s.monitoringNow()
	var conflicts []weeklyWalletCycleConflict
	for _, id := range p.ReadyAccounts {
		position := positions[id]
		if position.member == "" {
			continue
		}
		member, err := readParticipant(ctx, tx, position.member, c, false, true)
		if errors.Is(err, auth.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !member.Enabled || !member.SourceCurrent || member.Binding.EndedAt != nil {
			continue
		}
		account, err := readManaged(ctx, tx, id, c, false)
		if err != nil {
			return nil, err
		}
		view, _, err := readNativeWeeklyPlan(ctx, tx, account, c, policy, now)
		if err != nil {
			return nil, err
		}
		if !view.activeCycle(now) || view.State == "source_stale" {
			continue
		}
		book, err := readWeeklyIssuanceBook(ctx, tx, member)
		if err != nil {
			return nil, err
		}
		env := weeklyWalletGroupEnvironment{config: c, policy: policy, member: member}
		_, conflict, err := resolveWeeklyWalletCycle(ctx, tx, env, account, p, view, book)
		if err != nil {
			return nil, err
		}
		if conflict != nil {
			conflicts = append(conflicts, *conflict)
		}
	}
	return conflicts, nil
}
