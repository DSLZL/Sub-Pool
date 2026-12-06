package connection

import (
	"context"
	"net/http"
	"time"

	"sub-pool/backend/internal/auth"
)

type jsonRoute struct {
	required []string
	run      func(*Service, context.Context, string, auth.JSONInput) (any, error)
}

func jsonRouteFor[T, R any](run func(*Service, context.Context, string, T) (R, error), required ...string) jsonRoute {
	return jsonRoute{required: required, run: func(s *Service, ctx context.Context, token string, body auth.JSONInput) (any, error) {
		in, err := auth.Decode[T](body)
		if err != nil {
			return nil, err
		}
		return run(s, ctx, token, in)
	}}
}

func jsonRouteForID[R any](run func(*Service, context.Context, string, string) (R, error)) jsonRoute {
	return jsonRouteFor(func(s *Service, ctx context.Context, token string, in idInput) (R, error) {
		return run(s, ctx, token, in.ID)
	}, "id")
}

func servePOSTJSON(w http.ResponseWriter, r *http.Request, boundary *auth.Handler, service *Service, routes map[string]jsonRoute) {
	route, ok := routes[r.URL.Path]
	if !ok {
		boundary.HandleJSON(w, r, r.Method, auth.JSONOptions{}, func(context.Context, string, auth.JSONInput) (any, error) {
			return nil, auth.ErrNotFound
		})
		return
	}
	boundary.HandleJSON(w, r, http.MethodPost, auth.JSONOptions{Required: route.required}, func(ctx context.Context, token string, body auth.JSONInput) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		return route.run(service, ctx, token, body)
	})
}
