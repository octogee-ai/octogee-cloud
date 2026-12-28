package publicroutes

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type stepUpHookStore struct {
	getUser func(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
}

func (s *stepUpHookStore) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return s.getUser(ctx, uid)
}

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
	boundaryAcceptAuth := now.Add(-299 * time.Second).Unix()
	boundaryRejectAuth := now.Add(-300 * time.Second).Unix()
	staleAuth := now.Add(-301 * time.Second).Unix()
	minIntAuth := int64(math.MinInt64)

	verifyToken := func(_ context.Context, token string) (middleware.AuthUser, error) {
		switch token {
		case "fresh-owner":
			return middleware.AuthUser{UID: "u-owner", AuthTime: &freshAuth}, nil
		case "boundary-299":
			return middleware.AuthUser{UID: "u-owner", AuthTime: &boundaryAcceptAuth}, nil
		case "boundary-300":
			return middleware.AuthUser{UID: "u-owner", AuthTime: &boundaryRejectAuth}, nil
		case "min-int-auth":
			return middleware.AuthUser{UID: "u-owner", AuthTime: &minIntAuth}, nil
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

	if rec := call(h, "boundary-299", `{"gatewayId":"gw-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("299s auth_time got %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := call(h, "boundary-300", `{"gatewayId":"gw-1"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "step_up_required") {
		t.Fatalf("300s auth_time got %d %s, want 403 step_up_required", rec.Code, rec.Body.String())
	}
	if rec := call(h, "min-int-auth", `{"gatewayId":"gw-1"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "step_up_required") {
		t.Fatalf("MinInt64 auth_time got %d %s, want 403 step_up_required", rec.Code, rec.Body.String())
	}

	// Clock advancing across GetUser lookup must re-evaluate auth_time freshness and fail closed at 300s.
	t.Run("rejects when auth_time expires during GetUser lookup", func(t *testing.T) {
		curNow := now
		advancingStore := &stepUpHookStore{
			getUser: func(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
				curNow = curNow.Add(time.Second)
				return store.GetUser(ctx, uid)
			},
		}
		advHandler := NewStepUpAuthHandler(StepUpAuthDeps{
			Store:       advancingStore,
			Now:         func() time.Time { return curNow },
			VerifyToken: verifyToken,
		})
		rec := call(advHandler, "boundary-299", `{"gatewayId":"gw-1"}`)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "step_up_required") {
			t.Fatalf("auth_time expiring during lookup got %d %s, want 403 step_up_required", rec.Code, rec.Body.String())
		}
	})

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

	paddedOK := `{"gatewayId":"gw-1"}` + strings.Repeat(" ", stepUpMaxBodyBytes-len(`{"gatewayId":"gw-1"}`))
	if rec := call(h, "fresh-owner", paddedOK); rec.Code != http.StatusOK {
		t.Fatalf("max-size whitespace-padded body got %d %s, want 200", rec.Code, rec.Body.String())
	}
	oversizedPadded := paddedOK + " "
	if rec := call(h, "fresh-owner", oversizedPadded); rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "payload_too_large") {
		t.Fatalf("oversized whitespace-padded body got %d %s, want 413 payload_too_large", rec.Code, rec.Body.String())
	}
	oversizedWhitespace := strings.Repeat(" ", stepUpMaxBodyBytes+1)
	if rec := call(h, "fresh-owner", oversizedWhitespace); rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "payload_too_large") {
		t.Fatalf("oversized whitespace-only body got %d %s, want 413 payload_too_large", rec.Code, rec.Body.String())
	}

	for _, tc := range []struct {
		name string
		tok  string
		body string
	}{
		{"mixed-case duplicate gatewayId overwrite", "fresh-other", `{"gatewayId":"gw-1","GatewayId":""}`},
		{"non-canonical GatewayId key", "fresh-other", `{"GatewayId":"gw-1"}`},
		{"non-canonical uppercase GATEWAYID key", "fresh-owner", `{"GATEWAYID":"gw-1"}`},
		{"exact duplicate gatewayId keys", "fresh-other", `{"gatewayId":"gw-1","gatewayId":""}`},
		{"unknown extra field", "fresh-owner", `{"gatewayId":"gw-1","extra":"x"}`},
		{"trailing JSON object", "fresh-owner", `{"gatewayId":"gw-1"}{"gatewayId":"gw-1"}`},
		{"non-string gatewayId", "fresh-owner", `{"gatewayId":123}`},
		{"non-object JSON array", "fresh-owner", `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := call(h, tc.tok, tc.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") {
				t.Fatalf("%s got %d %s, want 400 invalid_request", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}
