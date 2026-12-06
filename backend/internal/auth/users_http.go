package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

func (h *Handler) serveUsers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	action := strings.TrimPrefix(r.URL.Path, "/api/v1/users/")
	names := map[string][]string{
		"list":   {"after", "search", "limit"},
		"get":    {"id"},
		"create": {"username", "password", "enabled", "features", "account_ids", "participant_ids"},
		"update": {"id", "revision", "username", "enabled", "features", "account_ids", "participant_ids", "new_password"},
		"delete": {"id", "revision", "confirmation"},
	}
	method := http.MethodPost
	if r.URL.Path == "/api/v1/access" {
		action, method = "access", http.MethodGet
	} else if _, found := names[action]; !found {
		failure(ctx, w, ErrNotFound)
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		failure(ctx, w, &Failure{Status: 405, Code: "METHOD_NOT_SUPPORTED"})
		return
	}
	var fields JSONInput
	var err error
	role := "user"
	if method == http.MethodPost {
		if len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != h.origin {
			failure(ctx, w, ErrForbidden)
			return
		}
		optional := []string{"role"}
		if action == "create" || action == "update" {
			optional = append(optional, "current_password")
		}
		fields, err = readJSON(w, r, JSONOptions{Required: names[action], Optional: optional})
		if err != nil {
			failure(ctx, w, err)
			return
		}
		if raw := fields.Field("role"); raw != nil && (json.Unmarshal(raw, &role) != nil || !validUserRole(role)) {
			failure(ctx, w, ErrInput)
			return
		}
	} else if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		failure(ctx, w, ErrInput)
		return
	}
	token := h.token(r)
	var result any
	switch action {
	case "access":
		result, err = h.service.CurrentAccess(ctx, token)
	case "list":
		type input struct {
			After  string `json:"after"`
			Search string `json:"search"`
			Limit  int    `json:"limit"`
			Role   string `json:"role"`
		}
		result, err = DecodeJSON(func(ctx context.Context, token string, in input) (any, error) {
			return h.service.listUsers(ctx, token, in.After, in.Search, in.Limit, role)
		})(ctx, token, fields)
	case "get":
		type input struct {
			ID   string `json:"id"`
			Role string `json:"role"`
		}
		result, err = DecodeJSON(func(ctx context.Context, token string, in input) (any, error) {
			return h.service.getUser(ctx, token, in.ID, role)
		})(ctx, token, fields)
	case "create":
		result, err = DecodeJSON(h.service.CreateUser)(ctx, token, fields)
	case "update":
		result, err = DecodeJSON(h.service.UpdateUser)(ctx, token, fields)
	case "delete":
		type input struct {
			ID           string `json:"id"`
			Revision     string `json:"revision"`
			Confirmation string `json:"confirmation"`
			Role         string `json:"role"`
		}
		result, err = DecodeJSON(func(ctx context.Context, token string, in input) (any, error) {
			err := h.service.deleteUser(ctx, token, in.ID, in.Revision, in.Confirmation, role)
			return map[string]bool{"deleted": true}, err
		})(ctx, token, fields)
	}
	if err != nil {
		if errors.Is(err, ErrUnauthorized) {
			h.cookie(w, "", time.Time{})
		}
		failure(ctx, w, err)
		return
	}
	reply(w, http.StatusOK, result)
}
