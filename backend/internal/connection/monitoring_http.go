package connection

import (
	"context"
	"net/http"
	"time"

	"sub-pool/backend/internal/auth"
)

type MonitoringHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func ProcessHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.RawQuery != "" || r.ContentLength > 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_, _ = w.Write([]byte(`{"status":"ok","scope":"process"}`))
}

func (h *MonitoringHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := http.MethodPost
	var names, optional []string
	switch r.URL.Path {
	case "/api/v1/monitoring/config", "/api/v1/monitoring/status", "/api/v1/monitoring/background":
		method = http.MethodGet
	case "/api/v1/monitoring/notice/dismiss":
		names = []string{"notice"}
	case "/api/v1/monitoring/config/update":
		names = []string{"revision", "enabled", "interval_seconds", "stale_after_seconds", "refresh_on_change", "near_reset_enabled", "near_reset_lead_seconds", "near_reset_interval_seconds", "stale_warnings_enabled"}
		optional = []string{"usage_enabled", "usage_interval_seconds"}
	case "/api/v1/monitoring/collect":
		names = []string{"source_id", "connection_revision", "all", "account_ids"}
	case "/api/v1/monitoring/runs/list":
		names = []string{"after", "limit"}
	case "/api/v1/monitoring/runs/get":
		names = []string{"id", "after", "limit"}
	case "/api/v1/monitoring/accounts/get":
		names = []string{"id"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, method, auth.JSONOptions{Required: names, Optional: optional}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
		case "/api/v1/monitoring/config":
			return h.Service.GetMonitoringConfig(ctx, token)
		case "/api/v1/monitoring/config/update":
			in, err := auth.Decode[MonitoringConfig](fields)
			if err != nil {
				return nil, err
			}
			enabled := fields.Field("usage_enabled") != nil
			interval := fields.Field("usage_interval_seconds") != nil
			if enabled != interval || interval && in.UsageIntervalSeconds == 0 {
				return nil, auth.ErrInput
			}
			return h.Service.UpdateMonitoringConfig(ctx, token, in)
		case "/api/v1/monitoring/status":
			return h.Service.GetMonitoringStatus(ctx, token)
		case "/api/v1/monitoring/background":
			return h.Service.GetMonitoringBackground(ctx, token)
		case "/api/v1/monitoring/notice/dismiss":
			in, err := auth.Decode[struct {
				Notice string `json:"notice"`
			}](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.DismissMonitoringNotice(ctx, token, in.Notice)
		case "/api/v1/monitoring/collect":
			return auth.DecodeJSON(h.Service.QueueCollection)(ctx, token, fields)
		case "/api/v1/monitoring/runs/list":
			in, err := auth.Decode[pageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ListCollectionRuns(ctx, token, in.After, in.Limit)
		case "/api/v1/monitoring/runs/get":
			in, err := auth.Decode[idPageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.GetCollectionRun(ctx, token, in.ID, in.After, in.Limit)
		default:
			in, err := auth.Decode[idInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.GetAccountObservation(ctx, token, in.ID)
		}
	})
}
