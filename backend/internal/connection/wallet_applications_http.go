package connection

import (
	"context"
	"net/http"
	"time"

	"sub-pool/backend/internal/auth"
)

type WalletApplicationsHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func (h *WalletApplicationsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var names []string
	switch r.URL.Path {
	case "/api/v1/wallet-applications/request":
		names = []string{"request_id", "participant_id", "participant_revision", "binding_id", "connection_revision", "source_id", "latest_id", "recommendation_id"}
	case "/api/v1/wallet-applications/adjust":
		names = []string{"request_id", "participant_id", "participant_revision", "binding_id", "connection_revision", "source_id", "latest_id", "recommendation_id", "native_delta"}
	case "/api/v1/wallet-applications/get", "/api/v1/wallet-applications/reconcile":
		names = []string{"id"}
	case "/api/v1/wallet-applications/list":
		names = []string{"participant_id", "start_at", "end_at", "after", "limit"}
	case "/api/v1/wallet-applications/automation/history":
		names = []string{"after", "limit"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: names}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
		case "/api/v1/wallet-applications/automation/history":
			in, err := auth.Decode[pageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ListWalletAutomation(ctx, token, in.After, in.Limit)
		case "/api/v1/wallet-applications/request", "/api/v1/wallet-applications/adjust":
			in, err := auth.Decode[WalletApplicationInput](fields)
			if err != nil || r.URL.Path == "/api/v1/wallet-applications/adjust" && !validNativeDelta(in.NativeDelta) {
				return nil, auth.ErrInput
			}
			return h.Service.RequestWalletApplication(ctx, token, in)
		case "/api/v1/wallet-applications/get", "/api/v1/wallet-applications/reconcile":
			in, err := auth.Decode[idInput](fields)
			if err != nil {
				return nil, err
			}
			if r.URL.Path == "/api/v1/wallet-applications/reconcile" {
				return h.Service.ReconcileWalletApplication(ctx, token, in.ID)
			}
			return h.Service.GetWalletApplication(ctx, token, in.ID)
		default:
			return auth.DecodeJSON(h.Service.ListWalletApplications)(ctx, token, fields)
		}
	})
}
