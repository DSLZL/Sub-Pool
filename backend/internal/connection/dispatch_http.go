package connection

import (
	"context"
	"net/http"

	"sub-pool/backend/internal/auth"
)

type DispatchHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

var dispatchRoutes = map[string]jsonRoute{
	"/api/v1/dispatch/list":    jsonRouteFor((*Service).ListDispatchAccounts, "after", "search", "limit"),
	"/api/v1/dispatch/account": jsonRouteFor((*Service).ReadDispatchAccount, "id", "revision", "source_id", "connection_revision"),
	"/api/v1/dispatch/control": {
		run: func(s *Service, ctx context.Context, token string, _ auth.JSONInput) (any, error) {
			return s.GetDispatchControl(ctx, token)
		},
	},
	"/api/v1/dispatch/pause":      jsonRouteFor((*Service).PauseDispatch, "id", "revision", "source_id", "connection_revision", "request_id", "restore_at", "acknowledge_account_wide"),
	"/api/v1/dispatch/get":        jsonRouteForID((*Service).GetDispatchPause),
	"/api/v1/dispatch/history":    jsonRouteFor((*Service).ListDispatchHistory, "account_id", "after", "limit"),
	"/api/v1/dispatch/reschedule": jsonRouteFor((*Service).RescheduleDispatch, "id", "revision", "restore_at"),
	"/api/v1/dispatch/restore":    jsonRouteFor((*Service).RestoreDispatch, "id", "revision"),
	"/api/v1/dispatch/review":     jsonRouteFor((*Service).ReviewDispatch, "id", "revision", "acknowledge_result_unknown"),
}

func (h *DispatchHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	servePOSTJSON(w, r, h.Boundary, h.Service, dispatchRoutes)
}
