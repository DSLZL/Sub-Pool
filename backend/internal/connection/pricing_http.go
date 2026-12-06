package connection

import (
	"context"
	"encoding/json"
	"net/http"

	"sub-pool/backend/internal/auth"
)

type PricingHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

var pricingRoutes = map[string]jsonRoute{
	"/api/v1/pricing/groups":  jsonRouteFor((*Service).ListPricingGroups, "revision", "source_id", "page", "search"),
	"/api/v1/pricing/group":   jsonRouteFor((*Service).ReadPricingGroup, "revision", "source_id", "group_id", "page"),
	"/api/v1/pricing/default": jsonRouteFor((*Service).ReadPricingDefault, "revision", "source_id", "model"),
	"/api/v1/pricing/control": jsonRouteFor((*Service).GetPricingControl, "revision", "source_id", "group_id"),
	"/api/v1/pricing/apply": {
		required: []string{"revision", "source_id", "group_id", "request_id", "expected_fingerprint", "acknowledge_shared_impact", "changes"},
		run:      (*Service).applyPricingJSON,
	},
	"/api/v1/pricing/operation": jsonRouteForID((*Service).GetPricingOperation),
	"/api/v1/pricing/history":   jsonRouteFor((*Service).ListPricingHistory, "source_id", "group_id", "after", "limit"),
	"/api/v1/pricing/revert":    jsonRouteFor((*Service).RevertPricing, "id", "revision", "acknowledge_shared_impact"),
	"/api/v1/pricing/retry":     jsonRouteFor((*Service).RetryPricing, "id", "revision", "request_id", "acknowledge_shared_impact"),
	"/api/v1/pricing/review":    jsonRouteFor((*Service).ReviewPricing, "id", "revision", "acknowledge_result_unknown"),
}

func (h *PricingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	servePOSTJSON(w, r, h.Boundary, h.Service, pricingRoutes)
}

func (s *Service) applyPricingJSON(ctx context.Context, token string, body auth.JSONInput) (any, error) {
	var items []json.RawMessage
	if decode(body.Field("changes"), &items) != nil {
		return nil, auth.ErrInput
	}
	for _, item := range items {
		fields, ok := usageObject(item)
		var kind string
		if !ok || json.Unmarshal(fields["kind"], &kind) != nil {
			return nil, auth.ErrInput
		}
		keys := map[string][]string{"fast": {"kind", "force_fast", "free_fast", "value"}, "long_context": {"kind", "enabled", "value"}, "model_price": {"kind", "rule_index", "price_field", "value"}}[kind]
		if len(keys) == 0 || len(keys) != len(fields) {
			return nil, auth.ErrInput
		}
		for _, key := range keys {
			if fields[key] == nil {
				return nil, auth.ErrInput
			}
		}
	}
	return auth.DecodeJSON(s.ApplyPricing)(ctx, token, body)
}
