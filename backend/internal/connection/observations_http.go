package connection

import (
	"context"
	"net/http"
	"sub-pool/backend/internal/auth"
	"time"
)

type ObservationsHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func (h *ObservationsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var names []string
	switch r.URL.Path {
	case "/api/v1/observations/list", "/api/v1/observations/list-usage":
		names = []string{"account_id", "source_id", "source_mode", "validity", "start_at", "end_at", "after", "limit"}
	case "/api/v1/observations/daily-history":
		names = []string{"account_id", "start_at", "end_at", "settings_revision"}
	case "/api/v1/observations/get", "/api/v1/observations/estimate-link", "/api/v1/observations/recommendation-link", "/api/v1/observations/usage-evidence":
		names = []string{"id"}
	case "/api/v1/observations/events":
		names = []string{"account_id", "after", "limit"}
	case "/api/v1/observations/state":
		names = []string{"account_id"}
	case "/api/v1/observations/review":
		names = []string{"account_id", "revision", "observation_id", "excluded", "reason"}
	case "/api/v1/observations/start":
		names = []string{"account_id", "revision", "start_observation_id", "end_observation_id", "window_kind", "reason"}
	case "/api/v1/observations/revoke":
		names = []string{"account_id", "revision", "reason"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: names}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
		case "/api/v1/observations/list":
			return auth.DecodeJSON(h.Service.ListObservations)(ctx, token, fields)
		case "/api/v1/observations/list-usage":
			return auth.DecodeJSON(h.Service.ListObservationUsage)(ctx, token, fields)
		case "/api/v1/observations/daily-history":
			return auth.DecodeJSON(h.Service.GetDailyObservationHistory)(ctx, token, fields)
		case "/api/v1/observations/events":
			in, err := auth.Decode[accountPageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ListObservationEvents(ctx, token, in.AccountID, in.After, in.Limit)
		case "/api/v1/observations/state":
			in, err := auth.Decode[accountIDInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.GetObservationManagement(ctx, token, in.AccountID)
		case "/api/v1/observations/review":
			return auth.DecodeJSON(h.Service.ReviewObservation)(ctx, token, fields)
		case "/api/v1/observations/start", "/api/v1/observations/revoke":
			in, err := auth.Decode[ObservationStartInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ChangeObservationStart(ctx, token, in, r.URL.Path == "/api/v1/observations/revoke")
		default:
			in, err := auth.Decode[idInput](fields)
			if err != nil {
				return nil, err
			}
			switch r.URL.Path {
			case "/api/v1/observations/get":
				return h.Service.GetObservation(ctx, token, in.ID)
			case "/api/v1/observations/estimate-link":
				return h.Service.GetObservationEstimateLink(ctx, token, in.ID)
			case "/api/v1/observations/recommendation-link":
				return h.Service.GetObservationRecommendationLink(ctx, token, in.ID)
			default:
				return h.Service.GetObservationUsageEvidence(ctx, token, in.ID)
			}
		}
	})
}
