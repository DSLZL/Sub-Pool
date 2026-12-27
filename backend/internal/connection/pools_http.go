package connection

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"sub-pool/backend/internal/allocation"
	"sub-pool/backend/internal/auth"
)

type PoolsHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func validatePoolMemberJSON(accounts, participants json.RawMessage) error {
	for _, group := range []struct {
		body    json.RawMessage
		names   []string
		maximum int
		tooMany error
	}{
		{accounts, []string{"id", "revision"}, 100, auth.ErrInput},
		{participants, []string{"id", "revision", "share_percent"}, allocation.MemberLimit, errPoolMemberLimit},
	} {
		if group.body == nil {
			continue
		}
		var members []json.RawMessage
		if json.Unmarshal(group.body, &members) != nil || members == nil {
			return auth.ErrInput
		}
		if len(members) > group.maximum {
			return group.tooMany
		}
		for _, raw := range members {
			if _, err := auth.ObjectFields(raw, group.names, nil, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateManualMembers(raw json.RawMessage, required []string) error {
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || len(rows) == 0 || len(rows) > allocation.MemberLimit {
		return auth.ErrInput
	}
	for _, row := range rows {
		fields, err := auth.ObjectFields(row, required, nil, false)
		if err != nil {
			return err
		}
		if splits := fields["splits"]; splits != nil {
			if err := validateManualMembers(splits, []string{"id", "amount"}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *PoolsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var names, optional []string
	var bodyLimit int64 = 65_536
	switch r.URL.Path {
	case "/api/v1/pools/manual-issuance/sources":
		bodyLimit = 2 * 1024 * 1024
		names = []string{"pools", "members"}
	case "/api/v1/pools/manual-issuance/plan":
		bodyLimit = 2 * 1024 * 1024
		names = []string{"pools", "members", "mode", "source", "distribution", "split", "note"}
		optional = []string{"amount"}
	case "/api/v1/pools/manual-issuance/preview":
		names = []string{"request_id", "retry"}
	case "/api/v1/pools/manual-issuance/apply":
		names = []string{"request_id", "basis"}
		optional = []string{"reclaim_limit"}
	case "/api/v1/pools/manual-issuance/get":
		names = []string{"id"}
	case "/api/v1/pools/create":
		bodyLimit = 2 * 1024 * 1024
		names = []string{"source_id", "connection_revision", "name", "enabled", "accounts", "participants"}
	case "/api/v1/pools/update":
		bodyLimit = 2 * 1024 * 1024
		names = []string{"id", "revision", "source_id", "connection_revision", "name", "enabled", "accounts", "participants"}
	case "/api/v1/pools/disable":
		names = []string{"id", "revision"}
	case "/api/v1/pools/list":
		names = []string{"after", "search", "limit"}
	case "/api/v1/pools/get", "/api/v1/pools/contract":
		names = []string{"id"}
	case "/api/v1/pools/members":
		names = []string{"id", "after", "limit"}
	case "/api/v1/pools/history":
		names = []string{"id", "after", "limit"}
	case "/api/v1/pools/usage-evidence":
		names = []string{"capture_id", "after", "limit"}
	case "/api/v1/pools/weekly-wallet":
		names = []string{"id"}
	case "/api/v1/pools/weekly-wallet/configure":
		names = []string{"id", "pool_revision", "revision", "enabled", "auto_allocate"}
		optional = []string{"first_week_capacity", "calibrate_balance"}
	case "/api/v1/pools/weekly-wallet/calibration-preview":
		names = []string{"id", "after", "limit"}
	case "/api/v1/pools/weekly-wallet/recommendation", "/api/v1/pools/weekly-wallet/recommendation/recalculate":
		names = []string{"id"}
	case "/api/v1/pools/weekly-wallet/apply":
		names = []string{"pool_id", "participant_id", "basis"}
		optional = []string{"cutoff", "reclaim_confirmation"}
	case "/api/v1/pools/weekly-wallet/resolve-cycle":
		names = []string{"pool_id", "account_id", "participant_id", "basis", "decision"}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Limit: bodyLimit, Required: names, Optional: optional}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
		case "/api/v1/pools/manual-issuance/plan", "/api/v1/pools/manual-issuance/sources":
			if err := validateManualMembers(fields.Field("pools"), []string{"id", "revision", "accounts"}); err != nil {
				return nil, err
			}
			if r.URL.Path == "/api/v1/pools/manual-issuance/sources" {
				return auth.DecodeJSON(h.Service.manualIssuanceSources)(ctx, token, fields)
			}
			required := []string{"id"}
			if string(fields.Field("distribution")) == `"individual"` {
				required = append(required, "amount")
			}
			if string(fields.Field("split")) == `"custom"` {
				required = append(required, "splits")
			}
			if err := validateManualMembers(fields.Field("members"), required); err != nil {
				return nil, err
			}
			return auth.DecodeJSON(h.Service.PlanManualIssuance)(ctx, token, fields)
		case "/api/v1/pools/manual-issuance/preview":
			return auth.DecodeJSON(h.Service.PreviewManualIssuance)(ctx, token, fields)
		case "/api/v1/pools/manual-issuance/apply":
			return auth.DecodeJSON(h.Service.ApplyManualIssuance)(ctx, token, fields)
		case "/api/v1/pools/manual-issuance/get":
			return auth.DecodeJSON(h.Service.GetManualIssuance)(ctx, token, fields)
		case "/api/v1/pools/weekly-wallet":
			in, err := auth.Decode[idInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.GetWeeklyWallet(ctx, token, in.ID)
		case "/api/v1/pools/weekly-wallet/calibration-preview":
			in, err := auth.Decode[idPageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.PreviewWeeklyWalletCalibration(ctx, token, in.ID, in.After, in.Limit)
		case "/api/v1/pools/weekly-wallet/recommendation", "/api/v1/pools/weekly-wallet/recommendation/recalculate":
			in, err := auth.Decode[idInput](fields)
			if err != nil {
				return nil, err
			}
			if r.URL.Path == "/api/v1/pools/weekly-wallet/recommendation/recalculate" {
				return h.Service.QueueWeeklyWalletRecommendation(ctx, token, in.ID)
			}
			return h.Service.GetWeeklyWalletRecommendation(ctx, token, in.ID)
		case "/api/v1/pools/weekly-wallet/apply":
			application, err := auth.Decode[WeeklyWalletApplyInput](fields)
			if err != nil || fields.Field("reclaim_confirmation") != nil && application.ReclaimConfirmation == "" {
				return nil, auth.ErrInput
			}
			return h.Service.ApplyWeeklyWallet(ctx, token, application)
		case "/api/v1/pools/weekly-wallet/resolve-cycle":
			return auth.DecodeJSON(h.Service.ResolveWeeklyWalletCycle)(ctx, token, fields)
		case "/api/v1/pools/weekly-wallet/configure":
			control, err := auth.Decode[WeeklyWalletInput](fields)
			if err != nil || fields.Field("calibrate_balance") != nil && control.CalibrateBalance == nil {
				return nil, auth.ErrInput
			}
			if raw := fields.Field("first_week_capacity"); raw != nil {
				if _, ok := usageObject(raw); !ok {
					return nil, auth.ErrInput
				}
			}
			return h.Service.ConfigureWeeklyWallet(ctx, token, control)
		case "/api/v1/pools/create", "/api/v1/pools/update":
			if err := validatePoolMemberJSON(fields.Field("accounts"), fields.Field("participants")); err != nil {
				return nil, err
			}
			in, err := auth.Decode[PoolUpdate](fields)
			if err != nil || r.URL.Path == "/api/v1/pools/update" && (!managedID(in.ID) || !validRevision(in.Revision)) {
				return nil, auth.ErrInput
			}
			return h.Service.SavePool(ctx, token, in)
		case "/api/v1/pools/disable":
			in, err := auth.Decode[idRevisionInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.DisablePool(ctx, token, in.ID, in.Revision)
		case "/api/v1/pools/list":
			in, err := auth.Decode[searchPageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ListPools(ctx, token, in.After, in.Search, in.Limit)
		case "/api/v1/pools/get", "/api/v1/pools/contract":
			in, err := auth.Decode[idInput](fields)
			if err != nil {
				return nil, err
			}
			if r.URL.Path == "/api/v1/pools/contract" {
				return h.Service.GetPoolContract(ctx, token, in.ID)
			}
			return h.Service.GetPool(ctx, token, in.ID)
		case "/api/v1/pools/members", "/api/v1/pools/history":
			in, err := auth.Decode[idPageInput](fields)
			if err != nil {
				return nil, err
			}
			if r.URL.Path == "/api/v1/pools/history" {
				return h.Service.ListPoolHistory(ctx, token, in.ID, in.After, in.Limit)
			}
			return h.Service.ListPoolMembers(ctx, token, in.ID, in.After, in.Limit)
		default:
			in, err := auth.Decode[struct {
				pageInput
				CaptureID string `json:"capture_id"`
			}](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.GetPoolUsageEvidence(ctx, token, in.CaptureID, in.After, in.Limit)
		}
	})
}
