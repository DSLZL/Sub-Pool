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
	var names, optional []string
	switch r.URL.Path {
	case "/api/v1/wallet-applications/request":
		names = []string{"request_id", "participant_id", "participant_revision", "binding_id", "connection_revision", "source_id", "latest_id", "recommendation_id"}
	case "/api/v1/wallet-applications/adjust":
		names = []string{"request_id", "participant_id", "participant_revision", "binding_id", "connection_revision", "source_id", "latest_id", "recommendation_id", "native_delta"}
	case "/api/v1/wallet-applications/get", "/api/v1/wallet-applications/reconcile":
		names = []string{"id"}
	case "/api/v1/wallet-applications/list":
		names = []string{"participant_id", "start_at", "end_at", "after", "limit"}
	case "/api/v1/wallet-applications/history":
		optional = []string{"record"}
		names = []string{"participant_id", "pool_id", "start_at", "end_at", "after", "limit"}
	case "/api/v1/wallet-applications/correction-preview":
		names = []string{"record", "origin", "amount", "reason"}
	case "/api/v1/wallet-applications/correct":
		names = []string{"record", "origin", "amount", "reason", "id", "basis", "debit"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: names, Optional: optional}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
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
		case "/api/v1/wallet-applications/history":
			return auth.DecodeJSON(h.Service.Reconciliation)(ctx, token, fields)
		case "/api/v1/wallet-applications/correction-preview":
			return auth.DecodeJSON(h.Service.previewCorrection)(ctx, token, fields)
		case "/api/v1/wallet-applications/correct":
			return auth.DecodeJSON(h.Service.applyCorrection)(ctx, token, fields)
		default:
			return auth.DecodeJSON(h.Service.ListWalletApplications)(ctx, token, fields)
		}
	})
}
