package publicroutes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestStepUpAuthHandler(t *testing.T) {
	now := time.Unix(1_700_000_500, 0)
	store := newFakePublicStore()
	store.users["u-owner"] = &platformstate.PlatformUserRecord{
		UID:     "u-owner",
		Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw-1"},
	}
	store.users["u-other"] = &platformstate.PlatformUserRecord{
		UID:     "u-other",
		Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw-2"},
	}
	store.users["u-suspended"] = &platformstate.PlatformUserRecord{
		UID:              "u-suspended",
		AccountLifecycle: &platformstate.AccountLifecycle{Status: "suspended"},
		Gateway:          &platformstate.IsolatedGatewayMirror{GatewayID: "gw-3"},
	}

	freshAuth := now.Add(-60 * time.Second).Unix()
	staleAuth := now.Add(-301 * time.Second).Unix()

	verifyToken := func(_ context.Context, token string) (middleware.AuthUser, error) {
		switch token {
		case "fresh-owner":
			return middleware.AuthUser{UID: "u-owner", AuthTime: &freshAuth}, nil
		case "stale-owner":
			return middleware.AuthUser{UID: "u-owner", AuthTime: &staleAuth}, nil
		case "no-authtime":
			return middleware.AuthUser{UID: "u-owner"}, nil
		case "fresh-other":
			return middleware.AuthUser{UID: "u-other", AuthTime: &freshAuth}, nil
		case "fresh-suspended":
			return middleware.AuthUser{UID: "u-suspended", AuthTime: &freshAuth}, nil
		case "fresh-deleted":
			return middleware.AuthUser{UID: "u-deleted", AuthTime: &freshAuth}, nil
		default:
			return middleware.AuthUser{}, middleware.ErrIdentityService
		}
	}

	h := NewStepUpAuthHandler(StepUpAuthDeps{
		Store:       store,
		Now:         func() time.Time { return now },
		VerifyToken: verifyToken,
	})

	call := func(handler http.Handler, tok, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	if rec := call(h, "fresh-owner", `{"gatewayId":"gw-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("fresh owner got %d %s, want 200", rec.Code, rec.Body.String())
	} else {
		var out map[string]any
		if json.Unmarshal(rec.Body.Bytes(), &out) != nil || out["authorized"] != true || out["uid"] != "u-owner" {
			t.Fatalf("unexpected step-up body: %s", rec.Body.String())
		}
	}

	if rec := call(h, "fresh-owner", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("fresh active owner with empty gatewayId got %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := call(h, "stale-owner", `{"gatewayId":"gw-1"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("stale auth_time got %d %s, want 403", rec.Code, rec.Body.String())
	}
	if rec := call(h, "no-authtime", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("missing auth_time got %d %s, want 403", rec.Code, rec.Body.String())
	}
	if rec := call(h, "fresh-other", `{"gatewayId":"gw-1"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("wrong gateway owner got %d %s, want 403", rec.Code, rec.Body.String())
	}
	if rec := call(h, "", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token got %d %s, want 401", rec.Code, rec.Body.String())
	}
	if rec := call(h, "fresh-suspended", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("suspended user with empty json body got %d %s, want 403", rec.Code, rec.Body.String())
	}
	if rec := call(h, "fresh-suspended", ``); rec.Code != http.StatusForbidden {
		t.Fatalf("suspended user with empty body got %d %s, want 403", rec.Code, rec.Body.String())
	}
	if rec := call(h, "fresh-deleted", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("deleted user with empty body got %d %s, want 403", rec.Code, rec.Body.String())
	}

	nilStoreHandler := NewStepUpAuthHandler(StepUpAuthDeps{
		Store:       nil,
		Now:         func() time.Time { return now },
		VerifyToken: verifyToken,
	})
	if rec := call(nilStoreHandler, "fresh-owner", `{"gatewayId":"gw-1"}`); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "store_unavailable") {
		t.Fatalf("nil store with gatewayId got %d %s, want 503 store_unavailable", rec.Code, rec.Body.String())
	}
	if rec := call(nilStoreHandler, "fresh-owner", `{}`); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "store_unavailable") {
		t.Fatalf("nil store with empty body got %d %s, want 503 store_unavailable", rec.Code, rec.Body.String())
	}
}
