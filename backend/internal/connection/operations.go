package connection

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/identifier"
	"sub-pool/backend/internal/notifications"
)

type operationsQuery struct {
	State string `json:"state"`
	After string `json:"after"`
	Limit int    `json:"limit"`
}

type operationPage struct {
	Entries     []operationIssue `json:"entries"`
	Total       *int             `json:"total"`
	Next        *string          `json:"next_after"`
	Unavailable []string         `json:"unavailable"`
}

type operationStep struct {
	At        time.Time `json:"at"`
	Result    string    `json:"result"`
	Reference string    `json:"reference,omitempty"`
}

type operationIssue struct {
	ID          string          `json:"id"`
	Section     string          `json:"section"`
	Kind        string          `json:"kind"`
	Source      string          `json:"source_id"`
	Member      string          `json:"participant_id,omitempty"`
	Pool        string          `json:"pool_id,omitempty"`
	Account     string          `json:"account_id,omitempty"`
	Name        string          `json:"name"`
	Application string          `json:"application_id,omitempty"`
	Record      string          `json:"record,omitempty"`
	Round       string          `json:"round_id,omitempty"`
	Start       *time.Time      `json:"start_at,omitempty"`
	End         *time.Time      `json:"end_at,omitempty"`
	Reason      string          `json:"reason"`
	State       string          `json:"state"`
	Action      string          `json:"action"`
	First       time.Time       `json:"first_at"`
	Last        time.Time       `json:"last_at"`
	SourceAt    *time.Time      `json:"source_at,omitempty"`
	Collected   *time.Time      `json:"collected_at,omitempty"`
	Attempt     *time.Time      `json:"attempt_at,omitempty"`
	Next        *time.Time      `json:"next_at,omitempty"`
	Result      string          `json:"result"`
	Steps       []operationStep `json:"steps"`
	Notice      bool            `json:"notice"`
	EligibleAt  *time.Time      `json:"eligible_at,omitempty"`
	Restored    bool            `json:"restored,omitempty"`
}

func (i operationIssue) fingerprint() string {
	fields := []string{i.Section, i.Kind, i.Source, i.Member, i.Pool, i.Account, i.Round, i.Application, i.Record, i.Reason}
	if i.End != nil {
		fields = append(fields, i.End.UTC().Format(time.RFC3339Nano))
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(fields, "\x00"))))
}
func operationTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	v := t.UTC()
	return &v
}

type operationScan struct {
	c              storedConfig
	policy         MonitoringConfig
	now            time.Time
	issues         map[string]operationIssue
	fresh          map[string]bool
	settledCredits map[string]bool
	failed         []string
}

func (s *Service) scanOperations(ctx context.Context, tx pgx.Tx, only string) (operationScan, error) {
	sc := operationScan{now: s.monitoringNow().UTC().Truncate(time.Microsecond), issues: map[string]operationIssue{}, fresh: map[string]bool{}, settledCredits: map[string]bool{}, failed: []string{}}
	var err error
	sc.policy, err = readMonitoringConfig(ctx, tx, false)
	if err != nil {
		return sc, err
	}
	sc.c, err = s.config(ctx, tx, false)
	if err != nil {
		return sc, err
	}
	for _, part := range []struct {
		name string
		read func(context.Context, pgx.Tx, operationScan) ([]operationIssue, error)
	}{{"wallet", walletProblems}, {"quota", s.quotaProblems}, {"usage", usageProblems}, {"weekly", s.weeklyProblems}, {"allowance", allowanceProblems}, {"jobs", s.jobProblems}, {"history", historyProblems}} {
		if only != "" && only != part.name {
			continue
		}
		rows := overviewSection(ctx, tx, func(t pgx.Tx) ([]operationIssue, error) { return part.read(ctx, t, sc) })
		if rows == nil {
			sc.failed = append(sc.failed, part.name)
			continue
		}
		for _, row := range *rows {
			if row.Source == "" && sc.c.SourceID != nil {
				row.Source = *sc.c.SourceID
			}
			if row.Source == "" {
				continue
			}
			row.Section = part.name
			if row.State == "" {
				row.State = "open"
			}
			if row.Result == "" {
				row.Result = row.Reason
			}
			key := row.fingerprint()
			sc.issues[key] = row
		}
	}
	return sc, nil
}

func (i *operationIssue) step(at time.Time, result, ref string) {
	i.Steps = append(i.Steps, operationStep{at.UTC(), result, ref})
}

func (sc operationScan) combine(current, previous operationIssue) operationIssue {
	current.First, current.Last = sc.now, sc.now
	if previous.ID != "" {
		current.Restored = previous.Restored
		current.First, current.ID, current.Steps = previous.First, previous.ID, previous.Steps
		if current.Kind == "wallet" && previous.Next != nil && current.Attempt != nil && previous.Attempt != nil && previous.Attempt.After(*current.Attempt) {
			current.Attempt, current.Next = previous.Attempt, previous.Next
		}
	} else {
		current.ID = current.fingerprint()
		current.step(sc.now, "detected", "")
	}
	if current.Kind == "missed" && current.Section == "weekly" && current.Result == "eligible" {
		current.EligibleAt = previous.EligibleAt
		if current.EligibleAt == nil {
			current.EligibleAt = operationTime(sc.now)
		}
		due := current.EligibleAt.Add(time.Duration(sc.policy.IntervalSeconds) * time.Second)
		if sc.now.Before(due) {
			current.State, current.Next = "waiting", &due
		} else {
			current.Result = "overdue"
		}
	}
	if previous.Result != current.Result || previous.State != current.State || current.Attempt != nil && (previous.Attempt == nil || !previous.Attempt.Equal(*current.Attempt)) {
		current.step(sc.now, current.Result, current.Application)
	}
	return current
}

func openOperations(ctx context.Context, tx pgx.Tx) (map[string]operationIssue, error) {
	rows, err := tx.Query(ctx, `SELECT fingerprint,snapshot FROM operation_incidents WHERE closed_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	old := map[string]operationIssue{}
	for rows.Next() {
		var key string
		var entry operationIssue
		if err = rows.Scan(&key, &entry); err != nil {
			return nil, err
		}
		old[key] = entry
	}
	return old, rows.Err()
}

func (s *Service) Operations(ctx context.Context, token string, q operationsQuery) (operationPage, error) {
	var out operationPage
	if q.Limit < 1 || q.Limit > 100 || len(q.After) > 64 || !slices.Contains([]string{"open", "waiting", "resolved"}, q.State) {
		return out, auth.ErrInput
	}
	tx, _, err := s.manualSession(ctx, token)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	out, err = s.readOperationPage(ctx, tx, q)
	if err != nil {
		return operationPage{}, err
	}
	return out, s.finish(ctx, tx, token, true)
}

func (s *Service) readOperationPage(ctx context.Context, tx pgx.Tx, q operationsQuery) (operationPage, error) {
	out := operationPage{Entries: []operationIssue{}, Unavailable: []string{}}
	var items []operationIssue
	if q.State == "resolved" {
		rows, err := tx.Query(ctx, `SELECT snapshot FROM operation_incidents WHERE closed_at IS NOT NULL ORDER BY closed_at DESC,id`)
		if err != nil {
			return out, err
		}
		items, err = pgx.CollectRows(rows, pgx.RowTo[operationIssue])
		if err != nil {
			return out, err
		}
	} else {
		sc, err := s.scanOperations(ctx, tx, "")
		if err != nil {
			return out, err
		}
		old, err := openOperations(ctx, tx)
		if err != nil {
			return out, err
		}
		out.Unavailable = sc.failed
		for key, row := range sc.issues {
			issue := sc.combine(row, old[key])
			if issue.State == q.State {
				items = append(items, issue)
			}
		}
		slices.SortFunc(items, func(a, b operationIssue) int { return strings.Compare(a.fingerprint(), b.fingerprint()) })
	}
	prefs := overviewSection(ctx, tx, func(tx pgx.Tx) (map[string]notifications.OperationPreference, error) {
		return notifications.ReadOperationPreferences(ctx, tx)
	})
	if prefs == nil {
		out.Unavailable = append(out.Unavailable, "notifications")
	}
	for i, row := range items {
		if prefs == nil {
			continue
		}
		p := (*prefs)[row.Kind]
		items[i].Notice = p.Site && (row.State == "open" || row.State == "resolved" && p.Recovery && recoveredOperation(row.Result))
	}
	total := len(items)
	if len(out.Unavailable) == 0 {
		out.Total = &total
	}
	if q.After != "" {
		i := slices.IndexFunc(items, func(v operationIssue) bool { return v.ID == q.After })
		if i < 0 {
			return out, auth.ErrConflict
		}
		items = items[i+1:]
	}
	if len(items) > q.Limit {
		items = items[:q.Limit]
		out.Next = &items[q.Limit-1].ID
	}
	out.Entries = append(out.Entries, items...)
	return out, nil
}

func (s *Service) processOperations(ctx context.Context) (bool, error) {
	release, err := s.Runtime.Enter(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return false, err
	}
	sc, err := s.scanOperations(ctx, tx, "")
	if err != nil {
		return false, err
	}
	old, err := openOperations(ctx, tx)
	if err != nil {
		return false, err
	}
	var events []notifications.OperationEvent
	for key, row := range sc.issues {
		prev := old[key]
		issue := sc.combine(row, prev)
		delete(old, key)
		if prev.ID == "" {
			if issue.State == "waiting" && issue.Result != "eligible" {
				continue
			}
			issue.ID, err = identifier.New()
			if err != nil {
				return false, err
			}
		}
		sc.issues[key] = issue
		if issue.State == "open" && !issue.Restored {
			events = append(events, notifications.OperationEvent{ID: issue.ID, Kind: issue.Kind, Source: issue.Source, Revision: sc.c.Revision})
		}
		if prev.ID == "" || len(issue.Steps) != len(prev.Steps) || sc.now.Sub(prev.Last) >= time.Minute {
			_, err = tx.Exec(ctx, `INSERT INTO operation_incidents(id,source_id,fingerprint,started_at,snapshot)
    VALUES($1,$2,$3,$4,$5) ON CONFLICT(id) DO UPDATE SET snapshot=excluded.snapshot`, issue.ID, issue.Source, key, issue.First, issue)
			if err != nil {
				return false, err
			}
		}
	}
	for _, prev := range old {
		if slices.Contains(sc.failed, prev.Section) || prev.Restored && (!sc.policy.Enabled || sc.c.reverificationRequired) {
			continue
		}
		if prev.State == "waiting" && !slices.ContainsFunc(prev.Steps, func(step operationStep) bool { return step.Result == "overdue" }) {
			if _, err = tx.Exec(ctx, `DELETE FROM operation_incidents WHERE id=$1`, prev.ID); err != nil {
				return false, err
			}
			continue
		}
		result, ref, err := operationResolution(ctx, tx, sc, prev)
		if err != nil {
			return false, err
		}
		if result == "await_receipt" {
			// The unknown application is shown separately until the original round settles.
			continue
		}
		prev.Last, prev.State, prev.Result = sc.now, "resolved", result
		prev.step(sc.now, result, ref)
		if recoveredOperation(result) && !prev.Restored {
			events = append(events, notifications.OperationEvent{ID: prev.ID, Kind: prev.Kind, Source: prev.Source, Revision: sc.c.Revision, Recovered: true})
		}
		_, err = tx.Exec(ctx, `UPDATE operation_incidents SET snapshot=$2,closed_at=$3 WHERE id=$1`, prev.ID, prev, sc.now)
		if err != nil {
			return false, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	if sc.policy.Enabled && walletSourceBlocker(sc.c) == "" {
		for _, row := range sc.issues {
			if row.Kind == "wallet" && row.Source == *sc.c.SourceID && row.Round == "" && row.Attempt != nil && sc.now.Sub(*row.Attempt) >= time.Minute {
				if err = s.checkOutstandingOperation(ctx, sc.c, row); err != nil {
					return false, err
				}
			}
		}
	}
	if len(events) == 0 {
		return false, nil
	}
	// Keep the operational history durable even when the outbox cannot accept a message.
	mail, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer mail.Rollback(ctx)
	if err = lockCollectorWork(ctx, mail); err != nil {
		return false, err
	}
	if err = notifications.RecordOperations(ctx, mail, events); err != nil {
		return false, err
	}
	return false, mail.Commit(ctx)
}

func recoveredOperation(result string) bool { return result == "recovered" || result == "applied" }

// Recheck the original scope and supporting facts immediately before sending.
func (s *Service) ValidateOperation(ctx context.Context, tx pgx.Tx, e notifications.OperationEvent) (bool, error) {
	var issue operationIssue
	var key string
	err := tx.QueryRow(ctx, `SELECT snapshot,fingerprint FROM operation_incidents WHERE id=$1 AND source_id=$2 AND (closed_at IS NOT NULL)=$3`, e.ID, e.Source, e.Recovered).Scan(&issue, &key)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil || issue.Restored || issue.Kind != e.Kind || key != issue.fingerprint() {
		return false, err
	}
	sc, err := s.scanOperations(ctx, tx, issue.Section)
	if err != nil || len(sc.failed) != 0 || sc.c.Revision != e.Revision || nativeFinancialSource(sc.c) != e.Source || !sc.policy.Enabled {
		return false, err
	}
	row, exists := sc.issues[key]
	if e.Recovered {
		if exists || !recoveredOperation(issue.Result) {
			return false, nil
		}
		result, _, err := operationResolution(ctx, tx, sc, issue)
		return recoveredOperation(result), err
	}
	return exists && sc.combine(row, issue).State == "open", nil
}
