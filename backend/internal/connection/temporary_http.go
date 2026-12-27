package connection

import (
	"context"
	"net/http"
	"strings"
	"time"

	"sub-pool/backend/internal/auth"
)

type TemporaryHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func (h *TemporaryHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var fields []string
	var limit int64
	switch r.URL.Path {
	case allowancePrefix + "preview":
		fields, limit = []string{"input"}, 2<<20
	case allowancePrefix + "create":
		fields, limit = []string{"input", "id", "basis", "accept", "transfer", "risk"}, 2<<20
	case allowancePrefix + "reserve", allowancePrefix + "get":
		fields = []string{"id"}
	case allowancePrefix + "configure":
		fields = []string{"id", "revision", "percent"}
	case allowancePrefix + "renew":
		fields = []string{"id", "revision", "until"}
	case allowancePrefix + "end":
		fields = []string{"id", "revision"}
	case allowancePrefix + "history":
		fields = []string{"after", "limit"}
	case "/api/v1/temporary/history":
		fields = []string{"after", "limit"}
	case "/api/v1/temporary/round":
		fields = []string{"round_id"}
	case "/api/v1/temporary/rights":
		fields = []string{"round_id", "account_id"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: fields, Limit: limit}, func(ctx context.Context, token string, values auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		if action, ok := strings.CutPrefix(r.URL.Path, allowancePrefix); ok {
			return h.Service.allowanceRequest(ctx, token, action, values)
		}
		if r.URL.Path == "/api/v1/temporary/history" {
			in, err := auth.Decode[pageInput](values)
			if err != nil {
				return nil, err
			}
			return h.Service.ListTemporaryHistory(ctx, token, in.After, in.Limit)
		}
		in, err := auth.Decode[struct {
			RoundID   string `json:"round_id"`
			AccountID string `json:"account_id"`
		}](values)
		if err != nil {
			return nil, err
		}
		if r.URL.Path == "/api/v1/temporary/round" {
			return h.Service.GetTemporaryRound(ctx, token, in.RoundID)
		}
		return h.Service.GetTemporaryRights(ctx, token, in.RoundID, in.AccountID)
	})
}
