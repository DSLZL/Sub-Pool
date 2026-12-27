package connection

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/estimation"
)

const weeklyDate = "2006-01-02"

type nativeWeeklyCost struct {
	Cost             *estimation.Amount `json:"cost"`
	Records          int                `json:"records"`
	Missing          bool               `json:"missing"`
	WalletCost       *estimation.Amount `json:"wallet_cost,omitempty"`
	WalletRows       int                `json:"wallet_rows,omitempty"`
	DiagnosedRows    int                `json:"diagnosed_rows,omitempty"`
	UnattributedRows int                `json:"unattributed_rows,omitempty"`
	CostIssueRows    int                `json:"cost_issue_rows,omitempty"`
}

func (c *nativeWeeklyCost) add(other nativeWeeklyCost) {
	if other.Cost != nil {
		sum, _ := other.Cost.Rational()
		if previous, ok := c.Cost.Rational(); ok {
			sum.Add(sum, previous)
		}
		c.Cost = estimation.Exact(sum)
	}
	c.Records += other.Records
	c.Missing = c.Missing || other.Missing
	if sum, ok := other.WalletCost.Rational(); ok {
		if previous, valid := c.WalletCost.Rational(); valid {
			sum.Add(sum, previous)
		}
		c.WalletCost = estimation.Exact(sum)
	}
	c.WalletRows += other.WalletRows
	c.DiagnosedRows += other.DiagnosedRows
	c.UnattributedRows += other.UnattributedRows
	c.CostIssueRows += other.CostIssueRows
}

type nativeWeeklyDayScan struct {
	Total int64  `json:"total"`
	Seen  int64  `json:"seen"`
	First string `json:"first,omitempty"`
}

type nativeWeeklyWork struct {
	Plan           nativeWeeklyPlan                `json:"plan"`
	State          string                          `json:"state"`
	Costs          []nativeWeeklyCost              `json:"costs"`
	Tail           []nativeWeeklyCost              `json:"tail,omitempty"`
	Day            time.Time                       `json:"day"`
	VerifiedAt     time.Time                       `json:"verified_at"`
	Scan           nativeWeeklyDayScan             `json:"scan"`
	WalletCapacity *estimation.Amount              `json:"wallet_capacity,omitempty"`
	Local          map[string]nativeWeeklyLocalDay `json:"local_days"`
}

type nativeWeeklyProgress struct {
	State      string    `json:"state"`
	Day        time.Time `json:"day"`
	Scanned    int64     `json:"scanned"`
	Total      int64     `json:"total"`
	Rechecking bool      `json:"rechecking"`
}

func (w *nativeWeeklyWork) progress() *nativeWeeklyProgress {
	return &nativeWeeklyProgress{w.State, w.Day, w.Scan.Seen, w.Scan.Total, w.Scan.First != ""}
}

func (w *nativeWeeklyWork) done() bool {
	return !w.Day.Before(w.Plan.through().At)
}

func (w *nativeWeeklyWork) checkpoints(wallet bool) (points []NativeWeeklyCheckpoint, records int, complete bool) {
	if len(w.Costs) != len(w.Plan.Points) || len(w.Tail) != 0 && len(w.Tail) != len(w.Costs) {
		return nil, 0, false
	}
	total := new(big.Rat)
	for i, point := range w.Plan.Points {
		pieces := []nativeWeeklyCost{w.Costs[i]}
		if len(w.Tail) != 0 {
			pieces = append(pieces, w.Tail[i])
		}
		for _, cost := range pieces {
			if cost.Missing {
				return points, records, false
			}
			if wallet {
				_, valid := cost.WalletCost.Rational()
				if cost.Records < 0 || cost.WalletRows != cost.Records || cost.WalletRows > 0 && !valid {
					return points, records, false
				}
				cost.Cost = cost.WalletCost
				if cost.WalletRows == 0 {
					cost.Cost = nil
				}
			}
			if amount, ok := cost.Cost.Rational(); ok {
				total.Add(total, amount)
			}
			records += cost.Records
		}
		used := weeklyWalletAmount(point.UsedPercent)
		if total.Sign() > 0 && used != nil && used.Sign() > 0 && used.Cmp(big.NewRat(100, 1)) <= 0 {
			capacity := new(big.Rat).Quo(new(big.Rat).Mul(total, big.NewRat(100, 1)), used)
			points = append(points, NativeWeeklyCheckpoint{point, estimation.Exact(total), estimation.Exact(capacity)})
		}
	}
	return points, records, true
}

func (w *nativeWeeklyWork) record(account storedAccount, c storedConfig, id string) *NativeWeeklyRecord {
	points, records, complete := w.checkpoints(false)
	if !complete {
		w.State = "cost_unavailable"
		return nil
	}
	if len(points) == 0 {
		w.State = "no_cost"
		return nil
	}
	r := &NativeWeeklyRecord{
		ID: id, AccountID: account.ID, SourceID: account.SourceID, ConnectionRevision: c.Revision, AccountRevision: account.Revision,
		GeneratedAt: time.Now().UTC(), Observation: w.Plan.through(), Period: *w.Plan.Period,
		Cumulative: &NativeWeeklyCumulative{ReadAt: w.VerifiedAt}, Records: records,
	}
	walletPoints, _, walletComplete := w.checkpoints(true)
	for len(walletPoints) > 0 && walletPoints[0].Observation.At.Before(points[0].Observation.At) {
		walletPoints = walletPoints[1:]
	}
	points = points[max(0, len(points)-3):]
	last := points[len(points)-1]
	r.Cumulative.Checkpoints = points
	r.Cumulative.Confidence = weeklyConfidence(points)
	if walletComplete && len(walletPoints) >= 3 && weeklyConfidence(walletPoints[len(walletPoints)-3:]) == "trusted" {
		w.WalletCapacity = walletPoints[len(walletPoints)-1].Capacity
	}
	r.StandardCost, r.Capacity = last.StandardCost, last.Capacity
	r.Remaining = nativeWeeklyRemaining(r.Capacity, r.Observation.UsedPercent)
	return r
}

func weeklyConfidence(points []NativeWeeklyCheckpoint) string {
	if len(points) < 3 {
		return "collecting"
	}
	last := points[len(points)-1]
	used, _ := new(big.Rat).SetString(last.Observation.UsedPercent)
	if used.Cmp(big.NewRat(20, 1)) < 0 {
		return "collecting"
	}
	current, _ := last.Capacity.Rational()
	low, high := current, current
	for _, point := range points {
		value, _ := point.Capacity.Rational()
		if value.Cmp(low) < 0 {
			low = value
		}
		if value.Cmp(high) > 0 {
			high = value
		}
	}
	if new(big.Rat).Sub(high, low).Cmp(new(big.Rat).Quo(current, big.NewRat(10, 1))) > 0 {
		return "unstable"
	}
	return "trusted"
}

type nativeWeeklyJob struct {
	ID     string
	Retry  time.Time
	Work   nativeWeeklyWork
	Result *NativeWeeklyRecord

	revalidating bool
}

func readNativeWeeklyWork(ctx context.Context, tx pgx.Tx, account, key string) (pending, latest *nativeWeeklyJob, err error) {
	rows, err := tx.Query(ctx, `SELECT id::text,retry_at,work,result FROM native_weekly_estimates WHERE account_id=$1 AND result IS NULL
	 UNION ALL (SELECT id::text,retry_at,work,result FROM native_weekly_estimates WHERE account_id=$1 AND result IS NOT NULL
	  ORDER BY (basis_key=$2) DESC,native_weekly_estimates.id DESC LIMIT 1)`, account, key)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var job nativeWeeklyJob
		if err = rows.Scan(&job.ID, &job.Retry, &job.Work, &job.Result); err != nil {
			return nil, nil, err
		}
		if job.Result == nil {
			pending = &job
		} else {
			latest = &job
		}
	}
	return pending, latest, rows.Err()
}

func (s *Service) prepareNativeWeekly(ctx context.Context, tx pgx.Tx, a storedAccount, c storedConfig, policy MonitoringConfig) (*nativeWeeklyJob, error) {
	now := s.monitoringNow()
	view, plan, err := readNativeWeeklyPlan(ctx, tx, a, c, policy, now)
	if err != nil || len(plan.Points) == 0 {
		return nil, err
	}
	revalidating := view.State == "source_stale"
	if !revalidating {
		window := usageDayRange{Start: plan.Period.StartAt, End: plan.through().At}
		if err = queueWeeklyUsage(ctx, tx, c, a, window, now, view.Observation.At.Add(time.Duration(policy.StaleAfterSeconds)*time.Second), true, false, nil); err != nil {
			return nil, err
		}
	}
	key := plan.key()
	pending, latest, err := readNativeWeeklyWork(ctx, tx, a.ID, key)
	if err != nil {
		return nil, err
	}
	if revalidating {
		if latest == nil || plan.CostVersion != latest.Work.Plan.CostVersion {
			return nil, nil
		}
		capacity, valid := latest.Work.WalletCapacity.Rational()
		if !valid || capacity.Sign() <= 0 {
			return nil, nil
		}
		matches, err := plan.includesSaved(ctx, tx, latest.Work.Plan, true)
		if err != nil || !matches || latest.Work.Plan.through().At.After(now) {
			return nil, err
		}
		// Recheck local usage against the already qualified observations for this cycle.
		plan.Points = latest.Work.Plan.Points
		key = plan.key()
	}
	if latest != nil && plan.sameCheckpoints(latest.Work.Plan) && plan.includesCompleted(latest.Work.Plan) {
		current, err := nativeWeeklyLocalCurrent(ctx, tx, a, c, latest.Work)
		if err != nil || current {
			if err == nil && pending != nil {
				matches, matchErr := plan.includesSaved(ctx, tx, pending.Work.Plan, false)
				if matchErr != nil {
					return nil, matchErr
				}
				if !matches {
					_, err = tx.Exec(ctx, `DELETE FROM native_weekly_estimates WHERE id=$1 AND result IS NULL`, pending.ID)
				}
			}
			return nil, err
		}
	}
	if pending != nil {
		exhausted := pending.Work.State == "no_cost" || pending.Work.State == "cost_unavailable"
		matches, err := plan.includesSaved(ctx, tx, pending.Work.Plan, false)
		if err != nil {
			return nil, err
		}
		if pending.Work.Local != nil && plan.CostVersion == pending.Work.Plan.CostVersion &&
			matches && (!(exhausted || revalidating) || plan.sameCheckpoints(pending.Work.Plan)) {
			if exhausted {
				current, err := nativeWeeklyLocalCurrent(ctx, tx, a, c, pending.Work)
				if err != nil || current {
					return nil, err
				}
				pending.Retry = time.Time{}
			}
			if now.Before(pending.Retry) {
				return nil, nil
			}
			pending.revalidating = revalidating
			return pending, nil
		}
		if _, err = tx.Exec(ctx, `DELETE FROM native_weekly_estimates WHERE id=$1 AND result IS NULL`, pending.ID); err != nil {
			return nil, err
		}
	}
	job := &nativeWeeklyJob{Work: newNativeLocalWeeklyWork(plan, latest), revalidating: revalidating}
	// Release the plan's queue key when its published usage proof has been replaced.
	if _, err = tx.Exec(ctx, `UPDATE native_weekly_estimates SET
		basis_key=encode(sha256(convert_to(basis_key||':'||id::text,'UTF8')),'hex')
		WHERE account_id=$1 AND basis_key=$2 AND result IS NOT NULL`, a.ID, key); err != nil {
		return nil, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO native_weekly_estimates(account_id,basis_key,retry_at,work) VALUES($1,$2,$3,$4) RETURNING id::text`,
		a.ID, key, now, job.Work).Scan(&job.ID)
	return job, err
}

const nativeWeeklyScheduledAccounts = `FROM managed_accounts
	WHERE source_id=$1 AND monitoring AND source_mode='passive' AND identity_state='verified'
	AND snapshot #>> '{account,platform}'='openai' AND snapshot #>> '{account,type}'='oauth'`

// The estimate worker builds its checkpoint from recorded usage.
func (s *Service) processNativeWeekly(ctx context.Context, after string) (_ string, runErr error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	release, err := s.Runtime.Enter(ctx)
	if err != nil {
		return after, err
	}
	defer release()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return after, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return after, err
	}
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil || !policy.Enabled {
		return after, err
	}
	c, err := s.config(ctx, tx, false)
	if err != nil || c.SourceID == nil || !c.CredentialSet || c.reverificationRequired {
		return after, err
	}
	var account string
	err = tx.QueryRow(ctx, `SELECT id `+nativeWeeklyScheduledAccounts+`
 AND id > $2 ORDER BY id LIMIT 1`, c.SourceID, after).Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return after, err
	}
	a, err := readManaged(ctx, tx, account, c, false)
	if err != nil {
		return account, err
	}
	job, err := s.prepareNativeWeekly(ctx, tx, a, c, policy)
	if err != nil {
		return account, err
	}
	if job == nil {
		return account, tx.Commit(ctx)
	}
	claim, err := claimCollectorWork(ctx, tx, "estimate", account)
	if errors.Is(err, pgx.ErrNoRows) {
		return account, nil
	}
	if err != nil {
		return account, err
	}
	if err = tx.Commit(ctx); err != nil {
		return account, err
	}
	defer s.releaseCollectorClaim(ctx, claim)
	ctx = withCollectorClaim(ctx, claim)
	started := time.Now().UTC()
	defer func() {
		var reason string
		switch job.Work.State {
		case "usage_denied":
			reason = "USAGE_DENIED"
		case "usage_rate_limited":
			reason = "RATE_LIMITED"
		case "pagination_changed":
			reason = "PAGINATION_CHANGED"
		case "usage_invalid":
			reason = "INVALID_RESPONSE"
		case "cost_unavailable":
			reason = "ACTUAL_COST_UNAVAILABLE"
		}
		s.recordBackgroundAttempt(ctx, backgroundEstimate, c, started, reason, runErr)
	}()
	local, err := s.pool.Begin(ctx)
	if err != nil {
		return account, err
	}
	defer local.Rollback(ctx)
	if err = collectNativeWeeklyLocal(ctx, local, a, c, &job.Work); err != nil {
		return account, err
	}
	if err = local.Commit(ctx); err != nil {
		return account, err
	}
	return account, s.saveNativeWeeklyWork(ctx, account, job)
}

func (s *Service) saveNativeWeeklyWork(ctx context.Context, account string, job *nativeWeeklyJob) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return err
	}
	policy, c, a, err := s.estimateEnvironment(ctx, tx, account)
	if err != nil {
		return err
	}
	now := s.monitoringNow()
	view, plan, err := readNativeWeeklyPlan(ctx, tx, a, c, policy, now)
	if err != nil {
		return err
	}
	w := &job.Work
	matches, err := plan.includesSaved(ctx, tx, w.Plan, false)
	if err != nil {
		return err
	}
	if plan.CostVersion != w.Plan.CostVersion || !matches || (view.State == "source_stale" && !job.revalidating) {
		return tx.Commit(ctx)
	}
	if w.done() {
		current, err := nativeWeeklyLocalCurrent(ctx, tx, a, c, *w)
		if err != nil || !current {
			return err
		}
		job.Result = w.record(a, c, job.ID)
		if job.Result != nil {
			_, prior, err := readNativeWeeklyWork(ctx, tx, account, w.Plan.key())
			if err != nil {
				return err
			}
			var reuse bool
			if prior != nil {
				reuse, err = w.reverifiedConnection(ctx, tx, prior.Work, c.Revision)
				if err != nil {
					return err
				}
			}
			if reuse {
				tag, err := tx.Exec(ctx, `WITH rechecked AS (
					DELETE FROM native_weekly_estimates WHERE id=$1 AND result IS NULL RETURNING account_id
				) UPDATE native_weekly_estimates e SET work=jsonb_set(e.work,'{local_days}',$3::jsonb)
				FROM rechecked WHERE e.account_id=rechecked.account_id AND e.id=$2 AND e.result IS NOT NULL`,
					job.ID, prior.ID, w.Local)
				if err != nil || tag.RowsAffected() == 0 {
					return err
				}
				return tx.Commit(ctx)
			}
		}
	}
	updated, err := tx.Exec(ctx, `UPDATE native_weekly_estimates SET retry_at=$2,work=$3,result=$4 WHERE id=$1 AND result IS NULL`,
		job.ID, now, w, job.Result)
	if err != nil {
		return err
	}
	if updated.RowsAffected() == 1 && job.Result != nil {
		if err = s.recordNativeEstimateNotification(ctx, tx, c, job); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Reuse a published estimate only when every replaced daily capture changed
// connection revision. A correction under the same revision needs a new ID,
// even when its aggregate cost happens to be identical.
func (w *nativeWeeklyWork) reverifiedConnection(ctx context.Context, tx pgx.Tx, prior nativeWeeklyWork, revision string) (bool, error) {
	if w.Plan.Binding == prior.Plan.Binding || !w.Plan.sameCheckpoints(prior.Plan) || !w.Plan.includesCompleted(prior.Plan) ||
		!reflect.DeepEqual(w.WalletCapacity, prior.WalletCapacity) || len(w.Local) != len(prior.Local) {
		return false, nil
	}
	rebound := false
	for day, input := range w.Local {
		old, ok := prior.Local[day]
		if !ok || !old.Done || !reflect.DeepEqual(old.Costs, input.Costs) {
			return false, nil
		}
		if input.Capture == old.Capture {
			continue
		}
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM usage_captures a JOIN usage_captures b
			ON a.account_id=b.account_id AND a.collection_day=b.collection_day
			WHERE a.id=$1 AND b.id=$2 AND a.snapshot->>'connection_revision'<>$3 AND b.snapshot->>'connection_revision'=$3)`,
			old.Capture, input.Capture, revision).Scan(&rebound)
		if err != nil || !rebound {
			return false, err
		}
	}
	return rebound, nil
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
