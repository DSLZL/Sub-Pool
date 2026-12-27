package connection

import (
	"context"
	"net/http"
	"time"

	"sub-pool/backend/internal/auth"
)

type UsageHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func (h *UsageHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var names, optional []string
	switch r.URL.Path {
	case "/api/v1/usage/days/queue", "/api/v1/usage/days/status":
		names = []string{"id", "revision", "source_id", "connection_revision", "start_at", "end_at"}
		if r.URL.Path == "/api/v1/usage/days/queue" {
			optional = []string{"immediate"}
		}
	case "/api/v1/usage/captures/list":
		names = []string{"account_id", "after", "limit"}
	case "/api/v1/usage/captures/get":
		names = []string{"id", "after", "limit", "model", "user_id", "api_key_id", "grain"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: names, Optional: optional}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
		case "/api/v1/usage/days/queue":
			return auth.DecodeJSON(h.Service.QueueUsageDays)(ctx, token, fields)
		case "/api/v1/usage/days/status":
			return auth.DecodeJSON(h.Service.UsageDayStatus)(ctx, token, fields)
		case "/api/v1/usage/captures/list":
			in, err := auth.Decode[accountPageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ListUsageCaptures(ctx, token, in.AccountID, in.After, in.Limit)
		default:
			return auth.DecodeJSON(h.Service.GetUsageCapture)(ctx, token, fields)
		}
	})
}
