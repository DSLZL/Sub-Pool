package connection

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

type idInput struct {
	ID string `json:"id"`
}

type idRevisionInput struct {
	idInput
	Revision string `json:"revision"`
}

type accountIDInput struct {
	AccountID string `json:"account_id"`
}

type pageInput struct {
	After string `json:"after"`
	Limit int    `json:"limit"`
}

type searchPageInput struct {
	pageInput
	Search string `json:"search"`
}

type idPageInput struct {
	idInput
	pageInput
}

type accountPageInput struct {
	accountIDInput
	pageInput
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := http.MethodPost
	var names []string
	switch r.URL.Path {
	case "/api/v1/connection", "/api/v1/connection/impact", "/api/v1/connection/write-grants", "/api/v1/settings":
		method = http.MethodGet
	case "/api/v1/connection/write-grants/update":
		names = []string{"source_id", "connection_revision", "capability", "expected_grant_id", "enabled", "confirmation_sha256", "current_password"}
	case "/api/v1/connection/save":
		names = []string{"revision", "base_url", "credential_action", "credential", "confirmation"}
	case "/api/v1/connection/test":
		names = []string{"revision", "base_url", "credential"}
	case "/api/v1/connection/discover":
		names = []string{"revision", "source_id", "page", "search"}
	case "/api/v1/settings/update":
		names = []string{"revision", "timezone"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, method, auth.JSONOptions{Required: names}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
		case "/api/v1/connection":
			return h.Service.Get(ctx, token)
		case "/api/v1/connection/impact":
			return h.Service.GetConnectionImpact(ctx, token)
		case "/api/v1/connection/write-grants":
			return h.Service.GetWriteGrants(ctx, token)
		case "/api/v1/connection/write-grants/update":
			return auth.DecodeJSON(h.Service.UpdateWriteGrant)(ctx, token, fields)
		case "/api/v1/connection/save":
			return auth.DecodeJSON(h.Service.Save)(ctx, token, fields)
		case "/api/v1/connection/test":
			return auth.DecodeJSON(h.Service.Test)(ctx, token, fields)
		case "/api/v1/connection/discover":
			return auth.DecodeJSON(h.Service.Discover)(ctx, token, fields)
		case "/api/v1/settings":
			return h.Service.GetSettings(ctx, token)
		default:
			in, err := auth.Decode[struct {
				Revision string `json:"revision"`
				Timezone string `json:"timezone"`
			}](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.UpdateSettings(ctx, token, in.Revision, in.Timezone)
		}
	})
}
