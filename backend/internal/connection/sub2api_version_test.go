package connection

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"sub-pool/backend/internal/fakesub2api"
)

func TestConnectionModeIsIndependentOfVersion(t *testing.T) {
	s, pool, token := setup(t)
	ctx := context.Background()
	fixture := fakesub2api.New(fakesub2api.Options{Version: "0.2.24"})
	var modeOnly atomic.Bool
	var keyReads, administratorReads atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Cookie") != "" {
			t.Error("diagnostic sent an unexpected upstream method or session")
			http.Error(w, "unexpected diagnostic request", http.StatusBadRequest)
			return
		}
		switch r.URL.RequestURI() {
		case keyRunModePath:
			keyReads.Add(1)
			if r.Header.Get("x-api-key") != fakesub2api.ManagementKey || r.Header.Get("Authorization") != "" {
				t.Error("key mode probe received an unexpected credential")
			}
		case "/api/v1/auth/me":
			administratorReads.Add(1)
			if r.Header.Get("Authorization") != "Bearer "+fakesub2api.BearerToken || r.Header.Get("x-api-key") != "" {
				t.Error("administrator profile received an unexpected credential")
			}
		case "/health":
		default:
			if modeOnly.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		fixture.ServeHTTP(w, r)
	}))
	defer upstream.Close()

	assertVersion := func(d Diagnostic, saved bool) {
		t.Helper()
		if d.Saved != saved || d.Version == nil || *d.Version != "0.2.24" {
			t.Fatalf("incorrect version: %+v", d)
		}
		version := checkByID(t, d, "version.read")
		if version.State != "available" || version.Reason != "VERIFIED_READ" ||
			version.HTTPStatus == nil || *version.HTTPStatus != http.StatusOK {
			t.Fatalf("incorrect version evidence: %+v", version)
		}
	}
	assertMode := func(d Diagnostic, err error) {
		t.Helper()
		mode, identity := checkByID(t, d, "run_mode"), checkByID(t, d, "management_auth")
		if err != nil || d.RunMode == nil || *d.RunMode != "standard" ||
			mode.State != "available" || mode.Reason != "VERIFIED_READ" || identity.State != "available" {
			t.Fatalf("missing standard mode or management evidence: %+v %+v %v", mode, identity, err)
		}
		for _, id := range []string{"wallet.write", "scheduling.write", "pricing.write"} {
			if check := checkByID(t, d, id); check.State != "unverified" || check.Evidence != nil {
				t.Fatalf("probe credited a write receipt: %+v", check)
			}
		}
	}

	c := save(t, s, token, upstream.URL)
	input := TestInput{Revision: c.Revision, BaseURL: upstream.URL}
	keyResult, err := s.Test(ctx, token, input)
	assertMode(keyResult, err)
	assertVersion(keyResult, true)

	keyResult.capability("version.read").Reason = "VERSION_UNVERIFIED"
	*keyResult.capability("run_mode") = unknown("run_mode", "MODE_REQUIRES_JWT")
	keyResult.RunMode = nil
	legacy, err := json.Marshal(keyResult)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, "UPDATE connection_config SET diagnostic=$1 WHERE singleton", legacy); err != nil {
		t.Fatal(err)
	}
	view, err := s.Get(ctx, token)
	if err != nil || view.Diagnostic == nil {
		t.Fatalf("missing retained diagnostic: %v", err)
	}
	assertVersion(*view.Diagnostic, true)
	if mode := checkByID(t, *view.Diagnostic, "run_mode"); view.Diagnostic.RunMode != nil || mode.Reason != "MODE_PROBE_REQUIRED" {
		t.Fatalf("legacy diagnostic assumed a new mode: %+v", mode)
	}
	var persisted Diagnostic
	if err := pool.QueryRow(ctx, "SELECT diagnostic FROM connection_config WHERE singleton").Scan(&persisted); err != nil ||
		checkByID(t, persisted, "version.read").Reason != "VERSION_UNVERIFIED" ||
		checkByID(t, persisted, "run_mode").Reason != "MODE_REQUIRES_JWT" {
		t.Fatalf("readback rewrote the historical diagnostic: %v", err)
	}
	if keyReads.Load() != 1 {
		t.Fatal("reading the saved diagnostic queried the upstream", keyReads.Load())
	}

	modeOnly.Store(true)
	restricted, err := s.Test(ctx, token, input)
	assertMode(restricted, err)
	if !restricted.Saved || restricted.Version != nil || restricted.VersionSince != nil ||
		checkByID(t, restricted, "version.read").Reason != "FORBIDDEN" {
		t.Fatalf("restricted key unexpectedly read a version: %+v", restricted)
	}
	after, err := s.Get(ctx, token)
	if err != nil || after.Diagnostic == nil || after.Diagnostic.Version != nil {
		t.Fatalf("restricted diagnostic did not persist: %v", err)
	}
	assertMode(*after.Diagnostic, nil)

	modeOnly.Store(false)
	input.Credential = "Bearer " + fakesub2api.BearerToken
	preview, err := s.Test(ctx, token, input)
	assertMode(preview, err)
	assertVersion(preview, false)
	updated, err := s.Save(ctx, token, SaveInput{Revision: c.Revision, BaseURL: upstream.URL,
		CredentialAction: "replace", Credential: input.Credential})
	if err != nil {
		t.Fatal(err)
	}
	saved, err := s.Test(ctx, token, TestInput{Revision: updated.Configuration.Revision, BaseURL: upstream.URL})
	assertMode(saved, err)
	assertVersion(saved, true)
	if keyReads.Load() != 2 || administratorReads.Load() != 2 {
		t.Fatalf("unexpected mode requests: key=%d jwt=%d", keyReads.Load(), administratorReads.Load())
	}
}
