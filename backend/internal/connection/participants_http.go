package connection

import (
	"context"
	"net/http"
	"time"

	"sub-pool/backend/internal/auth"
)

type ParticipantsHandler struct {
	Service  *Service
	Boundary *auth.Handler
}

func (h *ParticipantsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var names, optional []string
	switch r.URL.Path {
	case "/api/v1/participants/candidates":
		names = []string{"source_id", "revision", "page", "search"}
		optional = []string{"include_binding_owners"}
	case "/api/v1/participants/create":
		names = []string{"source_id", "connection_revision", "upstream_id", "name", "contact", "notes", "enabled"}
	case "/api/v1/participants/update":
		names = []string{"id", "revision", "source_id", "connection_revision", "upstream_id", "name", "contact", "notes", "enabled"}
	case "/api/v1/participants/list":
		names = []string{"after", "search", "limit"}
		optional = []string{"include_pool_shares"}
	case "/api/v1/participants/get":
		names = []string{"id"}
	case "/api/v1/participants/delete", "/api/v1/participants/exit":
		names = []string{"id", "revision", "confirmation"}
	case "/api/v1/participants/exit-result", "/api/v1/participants/delete-result":
		names = []string{"id", "revision"}
	case "/api/v1/participants/bindings":
		names = []string{"id", "after", "limit"}
	case "/api/v1/participants/usage/captures":
		names = []string{"account_id", "after", "limit"}
	case "/api/v1/participants/usage/recorded":
		names = []string{"account_ids", "participant_id", "model", "api_key_id", "grain", "after", "limit", "start_at", "end_at", "basis"}
		optional = []string{"participant_breakdown", "fallback_latest"}
	case "/api/v1/participants/usage/view", "/api/v1/participants/usage/window", "/api/v1/participants/usage/history":
		names = []string{"capture_ids", "participant_id", "model", "api_key_id", "grain", "after", "limit"}
		if r.URL.Path != "/api/v1/participants/usage/view" {
			names = append(names, "start_at", "end_at")
		}
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: names, Optional: optional}, func(ctx context.Context, token string, fields auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		switch r.URL.Path {
		case "/api/v1/participants/candidates":
			in, err := auth.Decode[struct {
				DiscoverInput
				IncludeBindingOwners bool `json:"include_binding_owners"`
			}](fields)
			if err != nil {
				return nil, err
			}
			in.DiscoverInput.includeBindingOwners = in.IncludeBindingOwners
			return h.Service.DiscoverUsers(ctx, token, in.DiscoverInput)
		case "/api/v1/participants/create", "/api/v1/participants/update":
			in, err := auth.Decode[ParticipantUpdate](fields)
			if err != nil || r.URL.Path == "/api/v1/participants/update" && (!managedID(in.ID) || !validRevision(in.Revision)) {
				return nil, auth.ErrInput
			}
			return h.Service.SaveParticipant(ctx, token, in)
		case "/api/v1/participants/list":
			in, err := auth.Decode[struct {
				searchPageInput
				IncludePoolShares bool `json:"include_pool_shares"`
			}](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.listParticipants(ctx, token, in.After, in.Search, in.Limit, in.IncludePoolShares)
		case "/api/v1/participants/get":
			in, err := auth.Decode[idInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.GetParticipant(ctx, token, in.ID)
		case "/api/v1/participants/delete", "/api/v1/participants/exit":
			in, err := auth.Decode[struct {
				idRevisionInput
				Confirmation string `json:"confirmation"`
			}](fields)
			if err != nil {
				return nil, err
			}
			if r.URL.Path == "/api/v1/participants/exit" {
				return h.Service.ExitParticipant(ctx, token, in.ID, in.Revision, in.Confirmation)
			}
			err = h.Service.DeleteParticipant(ctx, token, in.ID, in.Revision, in.Confirmation)
			return map[string]bool{"deleted": err == nil}, err
		case "/api/v1/participants/exit-result", "/api/v1/participants/delete-result":
			in, err := auth.Decode[idRevisionInput](fields)
			if err != nil {
				return nil, err
			}
			if r.URL.Path == "/api/v1/participants/exit-result" {
				return h.Service.GetParticipantExit(ctx, token, in.ID, in.Revision)
			}
			return h.Service.GetParticipantDeletion(ctx, token, in.ID, in.Revision)
		case "/api/v1/participants/bindings":
			in, err := auth.Decode[idPageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ListParticipantBindings(ctx, token, in.ID, in.After, in.Limit)
		case "/api/v1/participants/usage/captures":
			in, err := auth.Decode[accountPageInput](fields)
			if err != nil {
				return nil, err
			}
			return h.Service.ListAttributedCaptures(ctx, token, in.AccountID, in.After, in.Limit)
		case "/api/v1/participants/usage/recorded":
			in, err := auth.Decode[RecordedUsageQuery](fields)
			if err != nil || in.StartAt == "" || in.EndAt == "" {
				return nil, auth.ErrInput
			}
			return h.Service.GetRecordedUsage(ctx, token, in)
		default:
			in, err := auth.Decode[AttributedUsageQuery](fields)
			if err != nil || r.URL.Path != "/api/v1/participants/usage/view" && (in.StartAt == "" || in.EndAt == "") {
				return nil, auth.ErrInput
			}
			if r.URL.Path == "/api/v1/participants/usage/history" {
				return h.Service.GetUsageHistory(ctx, token, in)
			}
			return h.Service.GetAttributedUsage(ctx, token, in)
		}
	})
}
