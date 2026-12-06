package connection

import (
	"context"
	"net/http"

	"sub-pool/backend/internal/auth"
)

type MaintenanceHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

type maintenanceApplyInput struct {
	idInput
	Basis        string `json:"basis"`
	Confirmation bool   `json:"confirmation"`
}

var maintenanceRoutes = map[string]jsonRoute{
	"/api/v1/maintenance/preflight": jsonRouteFor((*Service).PreflightMaintenance, "account_id", "from", "until", "kind", "rules_version"),
	"/api/v1/maintenance/plan":      jsonRouteForID((*Service).GetMaintenancePlan),
	"/api/v1/maintenance/plans": jsonRouteFor(func(s *Service, ctx context.Context, token string, in accountPageInput) (any, error) {
		return s.ListMaintenancePlans(ctx, token, in.AccountID, in.After, in.Limit)
	}, "account_id", "after", "limit"),
	"/api/v1/maintenance/apply": jsonRouteFor(func(s *Service, ctx context.Context, token string, in maintenanceApplyInput) (any, error) {
		return s.ApplyMaintenancePlan(ctx, token, in.ID, in.Basis, in.Confirmation)
	}, "id", "basis", "confirmation"),
}

func (h *MaintenanceHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	servePOSTJSON(w, r, h.Boundary, h.Service, maintenanceRoutes)
}
