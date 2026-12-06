package connection

import (
	"context"
	"net/http"
	"sub-pool/backend/internal/auth"
	"time"
)

type EstimatesHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func (h *EstimatesHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var names []string
	switch r.URL.Path {
	case "/api/v1/estimates/current":
		names = []string{"account_id"}
	case "/api/v1/estimates/record":
		names = []string{"id"}
	case "/api/v1/estimates/history":
		names = []string{"account_id", "after", "limit", "window_kind", "period_end_at"}
	case "/api/v1/estimates/weekly-history":
		names = []string{"account_id", "before"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: names}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
		case "/api/v1/estimates/current":
			in, err := auth.Decode[accountIDInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.GetEstimateCurrent(ctx, token, in.AccountID)
		case "/api/v1/estimates/record":
			in, err := auth.Decode[idInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.GetEstimateRecord(ctx, token, in.ID)
		case "/api/v1/estimates/history":
			return auth.DecodeJSON(h.Service.ListEstimateHistory)(ctx, token, fields)
		default:
			in, err := auth.Decode[struct {
				accountIDInput
				Before string `json:"before"`
			}](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ListNativeWeeklyHistory(ctx, token, in.AccountID, in.Before)
		}
	})
}
