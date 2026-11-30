package connection

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
)

func TestWeeklyWalletPreflightUsesSavedConnectionAndExpires(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	var calls atomic.Int64
	var rebate atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("connection preflight sent %s to %s", r.Method, r.URL.Path)
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.RequestURI() {
		case keyRunModePath:
			respond(w, map[string][]string{"models": {"fixture-model"}})
		case "/api/v1/admin/settings":
			respond(w, map[string]bool{"affiliate_enabled": rebate.Load(), "affiliate_admin_recharge_enabled": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	now := time.Now().UTC().Truncate(time.Microsecond)
	s.clock = func() time.Time { return now }
	c := save(t, s, token, server.URL)
	check := func(reason weeklyIssuanceBlock, checked *time.Time) {
		t.Helper()
		before := calls.Load()
		view, err := s.GetWriteGrants(ctx, token)
		got := view.WalletPreflight
		if err != nil || (got.BlockedReason == nil) != (reason == "") ||
			got.BlockedReason != nil && *got.BlockedReason != reason ||
			(got.CheckedAt == nil) != (checked == nil) || checked != nil && !checked.Equal(*got.CheckedAt) ||
			calls.Load() != before {
			t.Fatalf("preflight view for %q: %+v, err=%v", reason, got, err)
		}
	}
	test := func(credential string, saved bool) {
		t.Helper()
		before := calls.Load()
		diagnostic, err := s.Test(ctx, token, TestInput{Revision: c.Revision, BaseURL: c.BaseURL, Credential: credential})
		if err != nil || diagnostic.Saved != saved || calls.Load() <= before {
			t.Fatalf("connection test saved=%t: %+v, err=%v", saved, diagnostic, err)
		}
	}
	check("WRITE_PREFLIGHT_REQUIRED", nil)
	test("fixture-draft-key", false)
	check("WRITE_PREFLIGHT_REQUIRED", nil)
	rebate.Store(true)
	test("", true)
	check("AFFILIATE_REBATE_ACTIVE", &now)
	setTestWriteGrant(t, s, token, writeWallet, true)
	check("AFFILIATE_REBATE_ACTIVE", &now)

	rebate.Store(false)
	now = now.Add(time.Second)
	test("", true)
	positive := now
	s.recordWeeklyWalletPreflight(ctx, storedConfig{Configuration: c}, now.Add(-time.Second), "WRITE_MODE_SIMPLE")
	check("", &positive)

	now = now.Add(time.Microsecond)
	s.recordWeeklyWalletPreflight(ctx, storedConfig{Configuration: c}, now, "UPSTREAM_BUSY")
	check("UPSTREAM_BUSY", &now)
	positive = now
	now = now.Add(10 * time.Second)
	check("", &positive)

	policy, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Duration(policy.StaleAfterSeconds+1) * time.Second)
	check("WRITE_PREFLIGHT_STALE", &positive)

	test("", true)
	previous := c
	c = save(t, s, token, server.URL)
	s.recordWeeklyWalletPreflight(ctx, storedConfig{Configuration: previous}, now.Add(time.Second), "")
	check("WRITE_PREFLIGHT_REQUIRED", nil)
	exec(t, db, "UPDATE connection_config SET reverification_required=true WHERE singleton")
	check("CONNECTION_REVERIFICATION_REQUIRED", nil)
	test("", true)
	check("", &now)
}

func TestWeeklyWalletRecalculationUnavailableExplainsReason(t *testing.T) {
	s, db, token := setup(t)
	ctx := context.Background()
	if _, err := db.Exec(ctx, "UPDATE monitoring_config SET enabled=false"); err != nil {
		t.Fatal(err)
	}
	check := func(service *Service, reason string) {
		t.Helper()
		_, err := service.QueueWeeklyWalletRecommendation(ctx, token, "AAAAAAAAAAAAAAAAAAAAAA")
		var failure *auth.Failure
		if !errors.As(err, &failure) || failure.Status != http.StatusConflict ||
			failure.Code != "RECALCULATION_UNAVAILABLE" || failure.Reason != reason {
			t.Fatalf("recalculation expected %s, got %#v", reason, err)
		}
	}
	check(s, "MONITORING_DISABLED")
	exec(t, db, "UPDATE monitoring_config SET enabled=true")
	check(s, "CONNECTION_NOT_CONFIGURED")
	save(t, s, token, "http://127.0.0.1:1")
	check(s, "PARTICIPANT_OR_POOL_UNAVAILABLE")
	withoutSecrets, err := New(db, s.auth, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	check(withoutSecrets, "SECRET_STORAGE_UNAVAILABLE")
	exec(t, db, "UPDATE connection_config SET reverification_required=true")
	check(s, "CONNECTION_REVERIFICATION_REQUIRED")
	var count int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM weekly_wallet_recommendation_queue").Scan(&count); err != nil || count != 0 {
		t.Fatalf("disabled monitoring created %d requests, err=%v", count, err)
	}
}
