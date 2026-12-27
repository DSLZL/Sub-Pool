package connection

import (
	"context"
	"net/http"
	"time"

	"sub-pool/backend/internal/auth"
)

type WalletsHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func (h *WalletsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var names, optional []string
	switch r.URL.Path {
	case "/api/v1/wallets/list":
		names = []string{"after", "limit"}
	case "/api/v1/wallets/breakdown":
		names = []string{"participant_id", "after", "limit"}
	case "/api/v1/wallets/get":
		names = []string{"participant_id"}
	case "/api/v1/wallets/history":
		names = []string{"participant_id", "kind", "after", "limit"}
		optional = []string{"start_at", "end_at"}
	case "/api/v1/wallets/refresh":
		names = []string{"participant_id", "participant_revision", "binding_id", "connection_revision", "source_id", "latest_id"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: names, Optional: optional}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
		case "/api/v1/wallets/list":
			in, err := auth.Decode[pageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ListWallets(ctx, token, in.After, in.Limit)
		case "/api/v1/wallets/breakdown":
			return auth.DecodeJSON(h.Service.WalletBreakdown)(ctx, token, fields)
		case "/api/v1/wallets/get":
			in, err := auth.Decode[struct {
				ParticipantID string `json:"participant_id"`
			}](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.GetWallet(ctx, token, in.ParticipantID)
		case "/api/v1/wallets/history":
			in, err := auth.Decode[struct {
				pageInput
				ParticipantID string `json:"participant_id"`
				Kind          string `json:"kind"`
				Start         string `json:"start_at"`
				End           string `json:"end_at"`
			}](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.listWalletHistory(ctx, token, in.ParticipantID, in.Kind, in.After, in.Limit, in.Start, in.End)
		default:
			return auth.DecodeJSON(h.Service.RefreshWallet)(ctx, token, fields)
		}
	})
}
