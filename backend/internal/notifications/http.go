package notifications

import (
	"context"
	"net/http"
	"time"

	"sub-pool/backend/internal/auth"
)

type Handler struct {
	Service  *Service
	Boundary *auth.Handler
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var names, optional []string
	switch r.URL.Path {
	case "/api/v1/notifications/config":
		names = []string{}
	case "/api/v1/notifications/config/update":
		names = []string{"revision", "enabled", "financial_enabled", "channel", "from", "recipient", "smtp", "preferences", "dedupe_seconds", "credential_action", "credential"}
		optional = []string{"activate_native_source_id", "alerts", "activate_alerts_source_id"}
	case "/api/v1/notifications/test":
		names = []string{"request_id", "revision"}
	case "/api/v1/notifications/get":
		names = []string{"id"}
	case "/api/v1/notifications/list":
		names = []string{"start_at", "end_at", "kind", "participant_id", "subject_type", "subject_id", "state", "after", "limit"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: names, Optional: optional}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		if r.URL.Path == "/api/v1/notifications/config/update" {
			if _, e := auth.ObjectFields(fields.Field("smtp"), []string{"host", "port", "tls", "username"}, nil, false); e != nil {
				return nil, auth.ErrInput
			}
			if _, e := auth.ObjectFields(fields.Field("preferences"), []string{"balance_low", "recommendation_changed", "estimate_changed", "collection_failed"}, nil, false); e != nil {
				return nil, auth.ErrInput
			}
		}
		switch r.URL.Path {
		case "/api/v1/notifications/config":
			return h.Service.GetConfiguration(ctx, token)
		case "/api/v1/notifications/config/update":
			return auth.DecodeJSON(h.Service.SaveConfiguration)(ctx, token, fields)
		case "/api/v1/notifications/test":
			return auth.DecodeJSON(h.Service.RequestTest)(ctx, token, fields)
		case "/api/v1/notifications/get":
			in, err := auth.Decode[struct {
				ID string `json:"id"`
			}](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.Get(ctx, token, in.ID)
		default:
			return auth.DecodeJSON(h.Service.List)(ctx, token, fields)
		}
	})
}
