package backups

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"sub-pool/backend/internal/auth"
)

type Handler struct {
	Service  *Service
	Boundary *auth.Handler
}

func LongOperation(r *http.Request) bool {
	if r.Method != http.MethodPost || r.URL.EscapedPath() != r.URL.Path {
		return false
	}
	switch r.URL.Path {
	case "/api/v1/backups/export", "/api/v1/backups/preflight", "/api/v1/backups/preflight-file",
		"/api/v1/backups/download", "/api/v1/backups/apply":
		return true
	}
	return false
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1/backups/preflight-file" || r.URL.Path == "/api/v1/backups/download" {
		h.Boundary.HandleBrowserTransfer(w, r, h.transfer)
		return
	}
	type idInput struct {
		ID string `json:"id"`
	}
	var options auth.JSONOptions
	var run auth.JSONHandler
	switch r.URL.Path {
	case "/api/v1/backups/export":
		options = auth.JSONOptions{Required: []string{"request_id", "include_secrets"}, Optional: []string{"scope"}}
		type input struct {
			RequestID      string  `json:"request_id"`
			IncludeSecrets bool    `json:"include_secrets"`
			Scope          *string `json:"scope"`
		}
		run = auth.DecodeJSON(func(ctx context.Context, token string, in input) (any, error) {
			if in.Scope == nil {
				return h.Service.Export(ctx, token, in.RequestID, in.IncludeSecrets)
			}
			if *in.Scope != fullScope && *in.Scope != lightScope {
				return nil, auth.ErrInput
			}
			return h.Service.export(ctx, token, in.RequestID, in.IncludeSecrets, *in.Scope)
		})
	case "/api/v1/backups/get":
		options.Required = []string{"id"}
		run = auth.DecodeJSON(func(ctx context.Context, token string, in idInput) (any, error) {
			return h.Service.GetFile(ctx, token, in.ID)
		})
	case "/api/v1/backups/list":
		options.Required = []string{"after", "limit"}
		type input struct {
			After string `json:"after"`
			Limit int    `json:"limit"`
		}
		run = auth.DecodeJSON(func(ctx context.Context, token string, in input) (any, error) {
			return h.Service.List(ctx, token, in.After, in.Limit)
		})
	case "/api/v1/backups/preflight":
		options = auth.JSONOptions{Required: []string{"request_id"}, Optional: []string{"content", "archive_id"}, Limit: maxJSON}
		type input struct {
			RequestID string  `json:"request_id"`
			Content   *string `json:"content"`
			ArchiveID *string `json:"archive_id"`
		}
		run = auth.DecodeJSON(func(ctx context.Context, token string, in input) (any, error) {
			if in.ArchiveID != nil {
				if in.Content != nil || !objectID.MatchString(*in.ArchiveID) {
					return nil, auth.ErrInput
				}
				return h.Service.preflightStream(ctx, token, in.RequestID, nil, *in.ArchiveID)
			}
			if in.Content == nil {
				return nil, auth.ErrInput
			}
			return h.Service.Preflight(ctx, token, in.RequestID, *in.Content)
		})
	case "/api/v1/backups/plan":
		options.Required = []string{"id"}
		run = auth.DecodeJSON(func(ctx context.Context, token string, in idInput) (any, error) {
			return h.Service.GetPlan(ctx, token, in.ID)
		})
	case "/api/v1/backups/checks":
		options.Required = []string{"id"}
		run = auth.DecodeJSON(func(ctx context.Context, token string, in idInput) (any, error) {
			return h.Service.Checks(ctx, token, in.ID)
		})
	case "/api/v1/backups/apply":
		options.Required = []string{"id", "target_basis", "acknowledged"}
		run = auth.DecodeJSON(h.Service.Apply)
	case "/api/v1/backups/review":
		options.Required = []string{"id", "acknowledged"}
		type input struct {
			ID           string `json:"id"`
			Acknowledged bool   `json:"acknowledged"`
		}
		run = auth.DecodeJSON(func(ctx context.Context, token string, in input) (any, error) {
			return h.Service.Review(ctx, token, in.ID, in.Acknowledged)
		})
	default:
		h.Boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) { return nil, auth.ErrNotFound })
		return
	}
	h.Boundary.HandleJSON(w, r, http.MethodPost, options, func(ctx context.Context, token string, input auth.JSONInput) (any, error) {
		if r.URL.EscapedPath() != r.URL.Path {
			return nil, auth.ErrInput
		}
		if !LongOperation(r) {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 12*time.Second)
			defer cancel()
		}
		result, err := run(ctx, token, input)
		return result, backupRequestError(err)
	})
}

func backupRequestError(err error) error {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return ErrLimit
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && (pg.Code == "23505" || pg.Code == "40001" || pg.Code == "40P01") {
		return auth.ErrConflict
	}
	return err
}

func (h *Handler) transfer(w http.ResponseWriter, r *http.Request, token string) (any, error) {
	if r.URL.EscapedPath() != r.URL.Path || len(r.Header.Values("Content-Type")) != 1 || len(r.Header.Values("Content-Encoding")) != 0 {
		return nil, auth.ErrInput
	}
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return nil, auth.ErrInput
	}
	if r.URL.Path == "/api/v1/backups/preflight-file" {
		if media != "application/octet-stream" || len(params) != 0 || len(r.Header.Values("X-Backup-Request-ID")) != 1 {
			return nil, auth.ErrInput
		}
		if r.ContentLength > h.Service.MaxBytes {
			return nil, ErrLimit
		}
		plan, err := h.Service.preflightFile(r.Context(), token, r.Header.Get("X-Backup-Request-ID"), http.MaxBytesReader(w, r.Body, h.Service.MaxBytes))
		return plan, backupRequestError(err)
	}
	if media != "application/x-www-form-urlencoded" || len(params) > 1 || len(params) == 1 && !strings.EqualFold(params["charset"], "utf-8") {
		return nil, auth.ErrInput
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil {
		return nil, auth.ErrInput
	}
	form, err := url.ParseQuery(string(body))
	if err != nil || len(form["id"]) != 1 || !objectID.MatchString(form.Get("id")) {
		return nil, auth.ErrInput
	}
	planID := form.Get("plan_id")
	for key, values := range form {
		if key != "id" && (key != "plan_id" || len(values) != 1 || !objectID.MatchString(planID)) {
			return nil, auth.ErrInput
		}
	}
	return nil, backupRequestError(h.Service.download(r.Context(), w, token, form.Get("id"), planID))
}
