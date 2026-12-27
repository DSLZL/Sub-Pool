package notifications

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
)

var operationKinds = []string{"missed", "stale", "usage", "wallet", "expired", "temporary", "cycle", "background"}

type OperationPreference struct {
	Kind     string `json:"kind"`
	Site     bool   `json:"site"`
	Mail     bool   `json:"mail"`
	Recovery bool   `json:"recovery"`
	Seconds  int    `json:"dedupe_seconds"`
}

type operationAuthority struct {
	Source   string `json:"source"`
	Actor    string `json:"actor"`
	Revision string `json:"revision"`
}

type savedPreferences struct {
	Preferences
	Alerts    []OperationPreference `json:"alerts,omitempty"`
	Authority *operationAuthority   `json:"operation_authority,omitempty"`
}

func defaultOperations(seconds int) []OperationPreference {
	out := make([]OperationPreference, 0, len(operationKinds))
	for _, kind := range operationKinds {
		out = append(out, OperationPreference{Kind: kind, Site: true, Seconds: seconds})
	}
	return out
}

func validOperations(prefs []OperationPreference) bool {
	if len(prefs) != len(operationKinds) {
		return false
	}
	seen := map[string]bool{}
	for _, p := range prefs {
		if seen[p.Kind] || !slices.Contains(operationKinds, p.Kind) || p.Seconds < 60 || p.Seconds > 86400 {
			return false
		}
		seen[p.Kind] = true
	}
	return true
}

func financialOperation(kind string) bool {
	return kind == "missed" || kind == "wallet" || kind == "expired" || kind == "temporary"
}

func financialOperationSelected(prefs []OperationPreference) bool {
	return slices.ContainsFunc(prefs, func(p OperationPreference) bool { return p.Mail && financialOperation(p.Kind) })
}

func (s *Service) operationSettings(ctx context.Context, tx pgx.Tx, token string, old storedConfig, in SaveInput, support FinancialSupport) (savedPreferences, error) {
	prefs := savedPreferences{Preferences: in.Preferences, Alerts: old.Alerts, Authority: old.authority}
	if in.Alerts == nil && in.ActivateAlerts == nil {
		return prefs, nil
	}
	actor, err := s.auth.AuthorizeAdminSession(ctx, tx, token)
	if err != nil {
		return prefs, err
	}
	if !validOperations(in.Alerts) {
		return prefs, auth.ErrInput
	}
	prefs.Alerts = in.Alerts
	mail := slices.ContainsFunc(in.Alerts, func(p OperationPreference) bool { return p.Mail })
	if !mail {
		if in.ActivateAlerts != nil {
			return prefs, auth.ErrInput
		}
		prefs.Authority = nil
	} else if in.ActivateAlerts != nil {
		if !in.Enabled || !validID(*in.ActivateAlerts) || *in.ActivateAlerts != support.NativeSourceID {
			return prefs, auth.ErrConflict
		}
		prefs.Authority = &operationAuthority{*in.ActivateAlerts, actor.ID, actor.Revision}
	} else if !slices.Equal(in.Alerts, old.Alerts) {
		return prefs, auth.ErrInput
	}
	return prefs, nil
}

func ReadOperationPreferences(ctx context.Context, tx pgx.Tx) (map[string]OperationPreference, error) {
	c, err := readConfig(ctx, tx, "")
	m := map[string]OperationPreference{}
	for _, p := range c.Alerts {
		m[p.Kind] = p
	}
	return m, err
}

type OperationEvent struct {
	ID, Kind, Source, Revision string
	Recovered                  bool
}
type operationValidator interface {
	ValidateOperation(context.Context, pgx.Tx, OperationEvent) (bool, error)
}

func (c storedConfig) permitsOperation(e OperationEvent) bool {
	if c.authority == nil || c.authority.Source != e.Source || financialOperation(e.Kind) && !nativeFinancialEnabled(c, e.Source) {
		return false
	}
	return slices.ContainsFunc(c.Alerts, func(p OperationPreference) bool { return p.Kind == e.Kind && p.Mail && (!e.Recovered || p.Recovery) })
}

// The incident id identifies one occurrence. An unknown delivery is never retried, even after the window.
func RecordOperations(ctx context.Context, tx pgx.Tx, events []OperationEvent) error {
	if len(events) == 0 {
		return nil
	}
	c, err := readConfig(ctx, tx, configShareLock)
	if err != nil || !c.Enabled || !ready(c) || c.authority == nil {
		return err
	}
	for _, e := range events {
		if !c.permitsOperation(e) {
			continue
		}
		var last *time.Time
		var held, notified bool
		var seq int
		err := tx.QueryRow(ctx, `SELECT max(created_at),coalesce(bool_or(state IN ('queued','dispatching','unknown') OR event_reason='OPERATION_RECOVERED'),false),
    coalesce(bool_or(state='accepted'),false),count(*) FROM notifications WHERE kind='operation' AND subject_id=$1`, e.ID).Scan(&last, &held, &notified, &seq)
		if err != nil {
			return err
		}
		if held || e.Recovered && !notified {
			continue
		}
		var seconds int
		for _, p := range c.Alerts {
			if p.Kind == e.Kind {
				seconds = p.Seconds
			}
		}
		if !e.Recovered && last != nil && time.Since(*last) < time.Duration(seconds)*time.Second {
			continue
		}
		n := storedNotification{Notification: Notification{Kind: "operation", SubjectType: "system", SubjectID: e.ID, State: "queued", Reason: "QUEUED"}}
		n.sourceID, n.connectionRevision = &e.Source, &e.Revision
		version := strconv.Itoa(seq + 1)
		n.subjectRevision = &version
		n.details.ActorID, n.actorRevision = &c.authority.Actor, &c.authority.Revision
		n.details.EventKey = fmt.Sprintf("operation:%s:%s:%s", e.ID, e.Kind, version)
		n.details.EventReason = "OPERATION_OPEN"
		status := "需要处理"
		if e.Recovered {
			status = "已恢复"
			n.details.EventReason = "OPERATION_RECOVERED"
		}
		n.details.Subject = "Sub-Pool · " + status
		n.details.Body = fmt.Sprintf("异常 %s（%s）%s。请登录控制台，在概览的异常记录中核对。", e.ID, e.Kind, status)
		if _, err = insert(ctx, tx, n, c); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) operationEligible(ctx context.Context, tx pgx.Tx, c storedConfig, n storedNotification) (bool, error) {
	parts := strings.Split(n.details.EventKey, ":")
	validator, ok := s.Financial.(operationValidator)
	if !ok || len(parts) != 4 || parts[0] != "operation" || parts[1] != n.SubjectID || n.sourceID == nil || n.connectionRevision == nil || n.subjectRevision == nil || parts[3] != *n.subjectRevision {
		return false, nil
	}
	event := OperationEvent{n.SubjectID, parts[2], *n.sourceID, *n.connectionRevision, n.details.EventReason == "OPERATION_RECOVERED"}
	if !c.permitsOperation(event) || n.details.ActorID == nil || n.actorRevision == nil || c.authority.Actor != *n.details.ActorID || c.authority.Revision != *n.actorRevision {
		return false, nil
	}
	support, err := s.financialAvailable(ctx, tx)
	if err != nil || support.NativeSourceID != event.Source {
		return false, err
	}
	return validator.ValidateOperation(ctx, tx, event)
}
