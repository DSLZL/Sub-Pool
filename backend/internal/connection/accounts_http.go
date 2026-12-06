package connection

import (
	"context"
	"net/http"
	"time"

	"sub-pool/backend/internal/auth"
)

type AccountsHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func (h *AccountsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var names []string
	switch r.URL.Path {
	case "/api/v1/accounts/list":
		names = []string{"after", "search", "limit"}
	case "/api/v1/accounts/get":
		names = []string{"id"}
	case "/api/v1/accounts/adopt":
		names = []string{"source_id", "connection_revision", "upstream_id", "name", "monitoring", "source_mode"}
	case "/api/v1/accounts/update":
		names = []string{"id", "revision", "name", "monitoring", "source_mode"}
	case "/api/v1/accounts/refresh", "/api/v1/accounts/models":
		names = []string{"id", "revision", "source_id", "connection_revision"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: names}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
		case "/api/v1/accounts/list":
			in, err := auth.Decode[searchPageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ListManaged(ctx, token, in.After, in.Search, in.Limit)
		case "/api/v1/accounts/get":
			in, err := auth.Decode[idInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.GetManaged(ctx, token, in.ID)
		case "/api/v1/accounts/adopt":
			return auth.DecodeJSON(h.Service.Adopt)(ctx, token, fields)
		case "/api/v1/accounts/update":
			return auth.DecodeJSON(h.Service.UpdateManaged)(ctx, token, fields)
		case "/api/v1/accounts/refresh":
			return auth.DecodeJSON(h.Service.RefreshManaged)(ctx, token, fields)
		default:
			return auth.DecodeJSON(h.Service.ManagedModels)(ctx, token, fields)
		}
	})
}
