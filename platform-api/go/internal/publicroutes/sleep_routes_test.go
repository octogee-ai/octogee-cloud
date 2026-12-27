package publicroutes

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/sleepwake"
)

const testSleepSAJWT = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJzeXN0ZW06c2VydmljZWFjY291bnQ6b2N0b2dlZTpnYXRld2F5LXJvdXRlciJ9.signature_segment_0123456789"

type fakeSleepTicketStore struct {
	gwTickets   map[string]*platformstate.GatewayTicket
	ctrlTickets map[string]*platformstate.ControlTicket
	gwErr       error
	ctrlErr     error
}

func (s *fakeSleepTicketStore) GetGatewayTicket(_ context.Context, ticketID string) (*platformstate.GatewayTicket, error) {
	if s.gwErr != nil {
		return nil, s.gwErr
	}
	return s.gwTickets[ticketID], nil
}

func (s *fakeSleepTicketStore) GetControlTicket(_ context.Context, ticketHash string) (*platformstate.ControlTicket, error) {
	if s.ctrlErr != nil {
		return nil, s.ctrlErr
	}
	return s.ctrlTickets[ticketHash], nil
}

func TestSleepEdgeTicketVerifyAuthAndNonConsumingValidation(t *testing.T) {
	now := time.UnixMilli(1_798_220_000_000).UTC()
	redeemedAt := now.Add(-time.Second).UnixMilli()

	const (
		validWSTicket        = "ws-ticket-valid-0123456789abcdef"
		validVoiceTicket     = "voice-ticket-valid-0123456789abcd"
		expiredWSTicket      = "ws-ticket-expired-0123456789abcd"
		consumedWSTicket     = "ws-ticket-consumed-0123456789abc"
		scheduleLedgerTicket = "schedule-ledger-ticket-012345678"
		validLaunchTicket    = "launch-ticket-opaque-0123456789abcdef012345"
		redeemedLaunchTicket = "launch-ticket-redeemed-0123456789abcdef0123"
		expiredLaunchTicket  = "launch-ticket-expired-0123456789abcdef01234"
	)

	store := &fakeSleepTicketStore{
		gwTickets: map[string]*platformstate.GatewayTicket{
			validWSTicket: {
				TicketID:  validWSTicket,
				UID:       "u1",
				GatewayID: "gw-1",
				ExpiresAt: now.Add(30 * time.Second).UnixMilli(),
				Grant:     map[string]any{"purpose": "openclaw-ws"},
			},
			validVoiceTicket: {
				TicketID:  validVoiceTicket,
				UID:       "u1",
				GatewayID: "gw-1",
				ExpiresAt: now.Add(30 * time.Second).UnixMilli(),
				Grant:     map[string]any{"purpose": "voice-ws"},
			},
			expiredWSTicket: {
				TicketID:  expiredWSTicket,
				UID:       "u1",
				GatewayID: "gw-1",
				ExpiresAt: now.Add(-time.Second).UnixMilli(),
				Grant:     map[string]any{"purpose": "openclaw-ws"},
			},
			consumedWSTicket: {
				TicketID:  consumedWSTicket,
				UID:       "u1",
				GatewayID: "gw-1",
				ExpiresAt: now.Add(30 * time.Second).UnixMilli(),
				Grant:     map[string]any{"purpose": "openclaw-ws", "consumedAt": redeemedAt},
			},
			scheduleLedgerTicket: {
				TicketID:  scheduleLedgerTicket,
				UID:       "u1",
				GatewayID: "gw-1",
				ExpiresAt: now.Add(24 * time.Hour).UnixMilli(),
				Grant:     map[string]any{"registeredAt": now.UnixMilli(), "version": 1},
			},
		},
		ctrlTickets: map[string]*platformstate.ControlTicket{
			sha256HexString(validLaunchTicket): {
				TicketHash: sha256HexString(validLaunchTicket),
				GatewayID:  "gw-1",
				UID:        "u1",
				CreatedAt:  now.UnixMilli(),
				ExpiresAt:  now.Add(2 * time.Minute).UnixMilli(),
			},
			sha256HexString(redeemedLaunchTicket): {
				TicketHash: sha256HexString(redeemedLaunchTicket),
				GatewayID:  "gw-1",
				UID:        "u1",
				CreatedAt:  now.UnixMilli(),
				ExpiresAt:  now.Add(2 * time.Minute).UnixMilli(),
				RedeemedAt: &redeemedAt,
			},
			sha256HexString(expiredLaunchTicket): {
				TicketHash: sha256HexString(expiredLaunchTicket),
				GatewayID:  "gw-1",
				UID:        "u1",
				CreatedAt:  now.Add(-5 * time.Minute).UnixMilli(),
				ExpiresAt:  now.Add(-time.Second).UnixMilli(),
			},
		},
	}

	reviewResult := k8sauth.ReviewResult{
		Authenticated: true,
		SAName:        "gateway-router",
		Namespace:     "octogee",
		Audiences:     []string{sleepwake.Audience},
	}
	var reviewErr error

	h := NewSleepEdgeTicketVerifyHandler(SleepEdgeTicketVerifyDeps{
		Store: store,
		Review: func(context.Context, string) (k8sauth.ReviewResult, error) {
			return reviewResult, reviewErr
		},
		Namespace:  "octogee",
		AllowedSAs: []string{"gateway-router"},
		Now:        func() time.Time { return now },
	})

	call := func(authHeader, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/internal/sleep/verify-edge-ticket", strings.NewReader(body))
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Valid WS, voice, and Control UI launch tickets return 200 {"valid": true} WITHOUT consuming.
	for _, ticket := range []string{validWSTicket, validVoiceTicket, validLaunchTicket} {
		for attempt := 1; attempt <= 2; attempt++ {
			rec := call("Bearer "+testSleepSAJWT, `{"gatewayId":"gw-1","ticket":"`+ticket+`"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("ticket %q attempt %d: status=%d body=%s, want 200", ticket, attempt, rec.Code, rec.Body.String())
			}
			var out map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out["valid"] != true {
				t.Fatalf("ticket %q attempt %d: unexpected body %s", ticket, attempt, rec.Body.String())
			}
		}
	}
	if store.ctrlTickets[sha256HexString(validLaunchTicket)].RedeemedAt != nil {
		t.Fatal("control ticket must NOT be marked redeemed by verify-edge-ticket")
	}

	// Invalid, expired, consumed, redeemed, schedule-ledger, and cross-gateway tickets return 401 {"valid": false}.
	invalidCases := []struct {
		name      string
		gatewayID string
		ticket    string
	}{
		{"unknown", "gw-1", "does-not-exist"},
		{"wrong gateway ws", "gw-2", validWSTicket},
		{"wrong gateway launch", "gw-2", validLaunchTicket},
		{"expired ws", "gw-1", expiredWSTicket},
		{"consumed ws", "gw-1", consumedWSTicket},
		{"schedule ledger record", "gw-1", scheduleLedgerTicket},
		{"redeemed launch", "gw-1", redeemedLaunchTicket},
		{"expired launch", "gw-1", expiredLaunchTicket},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := call("Bearer "+testSleepSAJWT, `{"gatewayId":"`+tc.gatewayID+`","ticket":"`+tc.ticket+`"}`)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status=%d body=%s, want 401", rec.Code, rec.Body.String())
			}
			var out map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out["valid"] != false {
				t.Fatalf("unexpected body %s", rec.Body.String())
			}
		})
	}

	// Auth failure modes (fail-closed).
	t.Run("auth failures", func(t *testing.T) {
		if rec := call("", `{"gatewayId":"gw-1","ticket":"`+validWSTicket+`"}`); rec.Code != http.StatusUnauthorized {
			t.Fatalf("missing bearer: got %d, want 401", rec.Code)
		}
		if rec := call("Bearer not-a-jwt", `{"gatewayId":"gw-1","ticket":"`+validWSTicket+`"}`); rec.Code != http.StatusUnauthorized {
			t.Fatalf("malformed jwt: got %d, want 401", rec.Code)
		}

		reviewResult = k8sauth.ReviewResult{Authenticated: false}
		if rec := call("Bearer "+testSleepSAJWT, `{"gatewayId":"gw-1","ticket":"`+validWSTicket+`"}`); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated review: got %d, want 401", rec.Code)
		}

		reviewResult = k8sauth.ReviewResult{Authenticated: true, SAName: "gateway-router", Namespace: "octogee", Audiences: []string{"wrong-aud"}}
		if rec := call("Bearer "+testSleepSAJWT, `{"gatewayId":"gw-1","ticket":"`+validWSTicket+`"}`); rec.Code != http.StatusForbidden {
			t.Fatalf("wrong audience: got %d, want 403", rec.Code)
		}

		reviewResult = k8sauth.ReviewResult{Authenticated: true, SAName: "octogee-gateway", Namespace: "octogee", Audiences: []string{sleepwake.Audience}}
		if rec := call("Bearer "+testSleepSAJWT, `{"gatewayId":"gw-1","ticket":"`+validWSTicket+`"}`); rec.Code != http.StatusForbidden {
			t.Fatalf("disallowed SA: got %d, want 403", rec.Code)
		}

		reviewResult = k8sauth.ReviewResult{Authenticated: true, SAName: "gateway-router", Namespace: "other-ns", Audiences: []string{sleepwake.Audience}}
		if rec := call("Bearer "+testSleepSAJWT, `{"gatewayId":"gw-1","ticket":"`+validWSTicket+`"}`); rec.Code != http.StatusForbidden {
			t.Fatalf("wrong namespace: got %d, want 403", rec.Code)
		}

		reviewErr = errors.New("apiserver unavailable")
		if rec := call("Bearer "+testSleepSAJWT, `{"gatewayId":"gw-1","ticket":"`+validWSTicket+`"}`); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("reviewer error: got %d, want 503", rec.Code)
		}
		reviewErr = nil
		reviewResult = k8sauth.ReviewResult{Authenticated: true, SAName: "gateway-router", Namespace: "octogee", Audiences: []string{sleepwake.Audience}}
	})

	// Strict payload validation and method enforcement.
	t.Run("method and payload validation", func(t *testing.T) {
		getRec := httptest.NewRecorder()
		h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/internal/sleep/verify-edge-ticket", nil))
		if getRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET status=%d, want 405", getRec.Code)
		}
		if rec := call("Bearer "+testSleepSAJWT, `{"gatewayId":"gw-1","ticket":"x","extra":true}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("unknown field: got %d, want 400", rec.Code)
		}
		if rec := call("Bearer "+testSleepSAJWT, `{"gatewayId":"../bad","ticket":"x"}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad gatewayId: got %d, want 400", rec.Code)
		}
		oversized := `{"gatewayId":"gw-1","ticket":"` + strings.Repeat("a", maxVerifyEdgeTicketBodyBytes) + `"}`
		if rec := call("Bearer "+testSleepSAJWT, oversized); rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized body: got %d, want 413", rec.Code)
		}
	})

	// Store error fails closed with 503.
	store.gwErr = errors.New("postgres down")
	if rec := call("Bearer "+testSleepSAJWT, `{"gatewayId":"gw-1","ticket":"`+validWSTicket+`"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("store error: got %d, want 503", rec.Code)
	}
	store.gwErr = nil
}

func signMattermostWakeTest(secret, ts string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

type unavailableSleepLookup struct{ *sleepWakeProxyFakeStore }

func (*unavailableSleepLookup) GetGatewaySleepState(context.Context, string) (*platformstate.GatewaySleepState, error) {
	return nil, context.DeadlineExceeded
}

type failingWakeLookup struct {
	*sleepWakeProxyFakeStore
	fail string
}

func (s *failingWakeLookup) FindWorkspaceChannelByMattermostID(ctx context.Context, id string) (*platformstate.WorkspaceChannel, error) {
	if s.fail == "channel" {
		return nil, context.DeadlineExceeded
	}
	return s.sleepWakeProxyFakeStore.FindWorkspaceChannelByMattermostID(ctx, id)
}
func (s *failingWakeLookup) GetWorkspace(ctx context.Context, id string) (*platformstate.WorkspaceRecord, error) {
	if s.fail == "workspace" {
		return nil, context.DeadlineExceeded
	}
	return s.sleepWakeProxyFakeStore.GetWorkspace(ctx, id)
}
func (s *failingWakeLookup) GetUser(ctx context.Context, id string) (*platformstate.PlatformUserRecord, error) {
	if s.fail == "user" {
		return nil, context.DeadlineExceeded
	}
	return s.sleepWakeProxyFakeStore.GetUser(ctx, id)
}

type blockedChannelStore struct {
	*sleepWakeProxyFakeStore
	first            atomic.Bool
	entered, release chan struct{}
}

func (s *blockedChannelStore) FindWorkspaceChannelByMattermostID(ctx context.Context, id string) (*platformstate.WorkspaceChannel, error) {
	if s.first.CompareAndSwap(false, true) {
		close(s.entered)
		<-s.release
	}
	return s.sleepWakeProxyFakeStore.FindWorkspaceChannelByMattermostID(ctx, id)
}

type overlappingWebhookStore struct {
	*sleepWakeProxyFakeStore
	observations chan time.Time
	release      chan struct{}
}

func (*overlappingWebhookStore) PreserveMattermostReceipt(context.Context, string, time.Time, [32]byte) error {
	return context.DeadlineExceeded
}

func (s *overlappingWebhookStore) RecordMattermostWebhook(_ context.Context, _ string, at time.Time, _ [32]byte) (int64, error) {
	s.observations <- at
	<-s.release
	return 0, context.DeadlineExceeded
}

func TestSleepMattermostWebhookReceiver(t *testing.T) {
	const (
		secret   = "octogee-wake-hmac-test-secret-0123456789"
		chID     = "chan1234567890123456789012"
		postID   = "post1234567890123456789012"
		gwID     = "gw-builder-1"
		ownerUID = "u-owner-1"
	)
	now := time.UnixMilli(1_798_217_000_456).UTC()
	slug := "alice"
	chIDCopy := chID

	base := newFakePublicStore()
	base.users[ownerUID] = &platformstate.PlatformUserRecord{
		UID:     ownerUID,
		Slug:    &slug,
		Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: gwID},
	}
	base.workspaces[slug] = &platformstate.WorkspaceRecord{
		Slug:     slug,
		OwnerUID: ownerUID,
	}
	store := &sleepWakeProxyFakeStore{
		fakePublicStore: base,
		channelsByMMID: map[string]*platformstate.WorkspaceChannel{
			chID: {
				Scope:               platformstate.WorkspaceChannelScope{WorkspaceSlug: slug},
				ChannelID:           "coach-dm",
				MattermostChannelID: &chIDCopy,
			},
		},
		sleepStates: map[string]*platformstate.GatewaySleepState{
			gwID: {GatewayID: gwID, SleepState: platformstate.SleepStateSleeping},
		},
	}

	// 1. Fail closed when OCTOGEE_SLEEP_WAKE_WEBHOOK_SECRET is unset.
	t.Run("disabled when secret unset", func(t *testing.T) {
		waker := newRecordingWaker()
		h := NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{
			Store:      store,
			SleepWaker: waker,
			Secret:     "   ",
			Now:        func() time.Time { return now },
		})
		body := []byte(`{"channelId":"` + chID + `","postId":"` + postID + `","event":"posted","occurredAtMs":1798217000456}`)
		req := httptest.NewRequest(http.MethodPost, "/internal/sleep/mattermost-webhook", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("unset secret status=%d, want 503", rec.Code)
		}
		if waker.count() != 0 {
			t.Fatalf("expected 0 wakes when disabled, got %d", waker.count())
		}
	})

	waker := newRecordingWaker()
	h := NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{
		Store:      store,
		SleepWaker: waker,
		Secret:     "  " + secret + "\n",
		Now:        func() time.Time { return now },
	})

	sendSigned := func(body []byte, ts string, sig string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/internal/sleep/mattermost-webhook", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if ts != "" {
			req.Header.Set(SleepWakeTimestampHeader, ts)
		}
		if sig != "" {
			req.Header.Set(SleepWakeSignatureHeader, sig)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	tsNow := strconv.FormatInt(now.UnixMilli(), 10)

	t.Run("overlapping signed retry keeps the first observation", func(t *testing.T) {
		blocked := &overlappingWebhookStore{store, make(chan time.Time, 2), make(chan struct{})}
		original := h
		received := now
		h = NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{Store: blocked, Secret: secret, Now: func() time.Time { return received }})
		body := []byte(`{"channelId":"` + chID + `","postId":"` + postID + `","event":"posted","occurredAtMs":1798217000456}`)
		sig := signMattermostWakeTest(secret, tsNow, body)
		done := make(chan int, 2)
		send := func() { done <- sendSigned(body, tsNow, sig).Code }
		go send()
		first := <-blocked.observations
		received = now.Add(time.Second)
		go send()
		second := <-blocked.observations
		close(blocked.release)
		for range 2 {
			if code := <-done; code != http.StatusServiceUnavailable {
				t.Errorf("status %d", code)
			}
		}
		h = original
		if !first.Equal(now) || !second.Equal(first) {
			t.Errorf("observations %v and %v", first, second)
		}
	})

	store.durableOffset = 17
	// 2. Valid metadata-only events wake sleeping / sleeping_prep / waking gateways.
	for _, ev := range []string{"posted", "post_edited", "reaction_added"} {
		body, _ := json.Marshal(map[string]any{
			"channelId":    chID,
			"postId":       postID,
			"event":        ev,
			"occurredAtMs": now.UnixMilli(),
		})
		rec := sendSigned(body, tsNow, signMattermostWakeTest(secret, tsNow, body))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("event %q status=%d body=%s, want 202", ev, rec.Code, rec.Body.String())
		}
		select {
		case got := <-waker.ch:
			if got.GatewayID != gwID || got.Reason != sleepwake.ReasonMattermostPost || got.OccurredAtMs != now.UnixMilli()+store.durableOffset {
				t.Fatalf("event %q wake=%+v, want {%s %s}", ev, got, gwID, sleepwake.ReasonMattermostPost)
			}
		case <-time.After(time.Second):
			t.Fatalf("event %q did not trigger WakeAsync", ev)
		}
	}

	if len(store.recorded) != 3 || store.recorded[0] != gwID {
		t.Errorf("durable wake requests for webhook events = %v", store.recorded)
	}
	beforeFailure := waker.count()
	store.recordErr = context.DeadlineExceeded
	retryBody := []byte(`{"channelId":"` + chID + `","postId":"` + postID + `","event":"posted","occurredAtMs":1798216999456}`)
	if rec := sendSigned(retryBody, tsNow, signMattermostWakeTest(secret, tsNow, retryBody)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("webhook acknowledged failed wake write, status = %d", rec.Code)
	}
	store.recordErr = nil
	t.Run("pinned wake on schedule failure", func(t *testing.T) {
		if waker.count() != beforeFailure+1 {
			t.Errorf("missed immediate fallback on a durable receipt")
		}
	})

	// 3. Awake gateway returns 202 without waking.
	wakesBefore := waker.count()
	store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateAwake})
	bodyAwake := []byte(`{"channelId":"` + chID + `","postId":"` + postID + `","event":"posted","occurredAtMs":1798217000456}`)
	recAwake := sendSigned(bodyAwake, tsNow, signMattermostWakeTest(secret, tsNow, bodyAwake))
	if recAwake.Code != http.StatusAccepted {
		t.Fatalf("awake status=%d, want 202", recAwake.Code)
	}
	if waker.count() != wakesBefore {
		t.Fatalf("expected 0 wakes for awake gateway, got %d", waker.count()-wakesBefore)
	}

	t.Run("failed delivery retried during a later preparation", func(t *testing.T) {
		store.receiptErr = context.DeadlineExceeded
		defer func() { store.receiptErr = nil }()
		initial := now
		defer func() { now = initial }()
		failed := bytes.ReplaceAll(bodyAwake, []byte(postID), []byte("post1234567890123456789013"))
		sig := signMattermostWakeTest(secret, tsNow, failed)
		store.recordErr = context.DeadlineExceeded
		if rec := sendSigned(failed, tsNow, sig); rec.Code != http.StatusServiceUnavailable {
			t.Fatal(rec.Code)
		}
		store.recordErr, store.receiptErr = nil, nil
		now = now.Add(2 * time.Second)
		cutoff := initial.Add(time.Second).UnixMilli()
		store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleepingPrep, ReplayFromMs: &cutoff})
		if rec := sendSigned(failed, tsNow, sig); rec.Code != http.StatusAccepted || waker.count() != wakesBefore {
			t.Errorf("retry moved past preparation: %d %d", rec.Code, waker.count())
		}
	})
	t.Run("failed delivery retried through another replica", func(t *testing.T) {
		initial := now
		defer func() { now = initial }()
		failed := bytes.ReplaceAll(bodyAwake, []byte(postID), []byte("post1234567890123456789014"))
		sig := signMattermostWakeTest(secret, tsNow, failed)
		store.recordErr = context.DeadlineExceeded
		if rec := sendSigned(failed, tsNow, sig); rec.Code != http.StatusServiceUnavailable {
			t.Fatal(rec.Code)
		}
		store.recordErr = nil
		original := h
		defer func() { h = original }()
		h = NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{Store: store, SleepWaker: waker, Secret: secret, Now: func() time.Time { return now }})
		now = now.Add(2 * time.Second)
		cutoff := initial.Add(time.Second).UnixMilli()
		store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleepingPrep, ReplayFromMs: &cutoff})
		if rec := sendSigned(failed, tsNow, sig); rec.Code != http.StatusAccepted || waker.count() != wakesBefore {
			t.Errorf("retry moved past preparation: %d %d", rec.Code, waker.count())
		}
	})
	t.Run("retry retains earlier cutoff after partial receipt failure", func(t *testing.T) {
		old := h
		defer func() { h = old; store.receiptErr = nil }()
		blocked := &blockedChannelStore{sleepWakeProxyFakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		obs := &MattermostWakeObservations{}
		h = NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{Store: blocked, WakeObservations: obs, SleepWaker: waker, Secret: secret, Now: func() time.Time { return now }})
		event := mattermostWakeWebhookPayload{ChannelID: chID, PostID: "post1234567890123456789058", Event: "posted", OccurredAtMs: now.UnixMilli()}
		body, _ := json.Marshal(event)
		sig := signMattermostWakeTest(secret, tsNow, body)
		cutoff := now.Add(-time.Second).UnixMilli()
		store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleepingPrep, ReplayFromMs: &cutoff})
		before := waker.count()
		done := make(chan int, 1)
		go func() { done <- sendSigned(body, tsNow, sig).Code }()
		select {
		case <-blocked.entered:
		case code := <-done:
			t.Fatalf("lookup skipped: %d", code)
		}
		// Only the later webhook time made it to storage before the outage.
		earlier := now.Add(-2 * time.Second)
		store.receiptErr = context.DeadlineExceeded
		// A concurrent delivery of the same post reports a two-second age.
		laterSignature := strconv.FormatInt(now.Add(2*time.Second).UnixMilli(), 10)
		second := sendSigned(body, laterSignature, signMattermostWakeTest(secret, laterSignature, body))
		close(blocked.release)
		if code := <-done; code != http.StatusServiceUnavailable || second.Code != http.StatusServiceUnavailable {
			t.Fatalf("outage responses = %d, %d", code, second.Code)
		}
		store.receiptErr = nil
		rec := sendSigned(body, tsNow, sig)
		if rec.Code != http.StatusAccepted || waker.count() != before || store.lastAttempt != earlier.UnixMilli()+store.durableOffset {
			t.Errorf("retry crossed sleep boundary: status=%d wakes=%d observed=%d want=%d", rec.Code, waker.count()-before, store.lastAttempt, earlier.UnixMilli()+store.durableOffset)
		}
	})
	t.Run("earlier REST observation during webhook lookup", func(t *testing.T) {
		old := h
		defer func() { h = old }()
		blocked := &blockedChannelStore{sleepWakeProxyFakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		obs := &MattermostWakeObservations{}
		h = NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{Store: blocked, WakeObservations: obs, SleepWaker: waker, Secret: secret, Now: func() time.Time { return now }})
		event := mattermostWakeWebhookPayload{ChannelID: chID, PostID: "post1234567890123456789040", Event: "posted", OccurredAtMs: now.UnixMilli()}
		body, _ := json.Marshal(event)
		cutoff := now.Add(-time.Second).UnixMilli()
		store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleepingPrep, ReplayFromMs: &cutoff})
		before := waker.count()
		done := make(chan int, 1)
		go func() { done <- sendSigned(body, tsNow, signMattermostWakeTest(secret, tsNow, body)).Code }()
		select {
		case <-blocked.entered:
		case code := <-done:
			t.Fatalf("lookup skipped: %d", code)
		}
		earlier := now.Add(-2 * time.Second)
		_, finish := obs.reserve(event.fingerprint(), earlier, earlier)
		close(blocked.release)
		code := <-done
		finish(time.Time{}, false)
		if code != 202 || waker.count() != before || store.lastAttempt != earlier.UnixMilli()+store.durableOffset {
			t.Errorf("status=%d wakes=%d scheduled with %d", code, waker.count()-before, store.lastAttempt)
		}
	})
	for i, stage := range []string{"channel", "workspace", "user"} {
		t.Run("retry after lookup error "+stage, func(t *testing.T) {
			old, initial := h, now
			defer func() { h, now = old, initial }()
			lookup := &failingWakeLookup{store, stage}
			obs := &MattermostWakeObservations{}
			if stage == "channel" {
				for j := range 1024 {
					_, finish := obs.reserve(sha256.Sum256([]byte(strconv.Itoa(j))), now, now)
					finish(time.Time{}, true)
				}
			}
			h = NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{WakeObservations: obs, Store: lookup, SleepWaker: waker, Secret: secret, Now: func() time.Time { return now }})
			body := bytes.ReplaceAll(bodyAwake, []byte(postID), []byte("post123456789012345678903"+strconv.Itoa(i)))
			sig := signMattermostWakeTest(secret, tsNow, body)
			first := sendSigned(body, tsNow, sig)
			if first.Code != http.StatusServiceUnavailable || first.Header().Get("Retry-After") == "" {
				t.Fatalf("acknowledged failed %s lookup: %d", stage, first.Code)
			}
			lookup.fail = ""
			now = initial.Add(2 * time.Second)
			cutoff := initial.Add(time.Second).UnixMilli()
			store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleepingPrep, ReplayFromMs: &cutoff})
			if rec := sendSigned(body, tsNow, sig); rec.Code != http.StatusAccepted || waker.count() != wakesBefore {
				t.Errorf("retry crossed into later sleep: status=%d wakes=%d", rec.Code, waker.count()-wakesBefore)
			}
		})
	}
	t.Run("retry overtakes channel lookup after unknown channels", func(t *testing.T) {
		blocked := &blockedChannelStore{sleepWakeProxyFakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		before := waker.count()
		old, initial := h, now
		defer func() { h, now = old, initial }()
		h = NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{Store: blocked, SleepWaker: waker, Secret: secret, Now: func() time.Time { return now }})
		blocked.first.Store(true)
		for i := 0; i < 1024; i++ {
			unknown := bytes.ReplaceAll(bodyAwake, []byte(chID), []byte("unknownchannel123456789012"))
			unknown = bytes.ReplaceAll(unknown, []byte(postID), []byte("post123456789012345678"+strconv.Itoa(1000+i)))
			if rec := sendSigned(unknown, tsNow, signMattermostWakeTest(secret, tsNow, unknown)); rec.Code != http.StatusAccepted {
				t.Fatal(rec.Code)
			}
		}
		blocked.first.Store(false)
		body := bytes.ReplaceAll(bodyAwake, []byte(postID), []byte("post1234567890123456789015"))
		sig := signMattermostWakeTest(secret, tsNow, body)
		cutoff := initial.Add(time.Second).UnixMilli()
		store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleepingPrep, ReplayFromMs: &cutoff})
		done := make(chan int, 1)
		go func() { done <- sendSigned(body, tsNow, sig).Code }()
		<-blocked.entered
		now = now.Add(2 * time.Second)
		retry := sendSigned(body, tsNow, sig)
		close(blocked.release)
		if code := <-done; code != 202 || retry.Code != 202 || waker.count() != before {
			t.Errorf("lookup race: %d %d wakes=%d", code, retry.Code, waker.count()-before)
		}
	})
	t.Run("freshly signed failover after both writes fail", func(t *testing.T) {
		before := waker.count()
		old, initial := h, now
		defer func() { h, now = old, initial }()
		body := bytes.ReplaceAll(bodyAwake, []byte(postID), []byte("post1234567890123456789016"))
		store.recordErr, store.receiptErr = context.DeadlineExceeded, context.DeadlineExceeded
		first := sendSigned(body, tsNow, signMattermostWakeTest(secret, tsNow, body))
		store.recordErr, store.receiptErr = nil, nil
		now = now.Add(2 * time.Second)
		cutoff := initial.Add(time.Second).UnixMilli()
		store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleepingPrep, ReplayFromMs: &cutoff})
		h = NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{Store: store, SleepWaker: waker, Secret: secret, Now: func() time.Time { return now }})
		retryAt := strconv.FormatInt(now.UnixMilli(), 10)
		retry := sendSigned(body, retryAt, signMattermostWakeTest(secret, retryAt, body))
		if first.Code != 503 || retry.Code != 202 || waker.count() != before {
			t.Errorf("failover: %d %d wakes=%d", first.Code, retry.Code, waker.count()-before)
		}
	})
	wakesBefore = waker.count()
	t.Run("same signed delivery after new preparation", func(t *testing.T) {
		initial := now
		defer func() { now = initial }()
		now = now.Add(2 * time.Second)
		cutoff := initial.Add(time.Second).UnixMilli()
		store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleepingPrep, ReplayFromMs: &cutoff})
		store.scheduledAt = 0
		if rec := sendSigned(bodyAwake, tsNow, signMattermostWakeTest(secret, tsNow, bodyAwake)); rec.Code != http.StatusAccepted || waker.count() != wakesBefore {
			t.Errorf("repeat delivery crossed into new preparation: %d %d", rec.Code, waker.count())
		}
		if store.lastAttempt != initial.UnixMilli()+store.durableOffset || store.scheduledAt != 0 {
			t.Errorf("attempt=%d scheduled=%d", store.lastAttempt, store.scheduledAt)
		}
	})
	wakesBefore = waker.count()
	// A retry still belongs to the previous cycle even with a fresh signature.
	boundary := now.UnixMilli() - 100
	store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleeping, ReplayFromMs: &boundary})
	if rec := sendSigned(retryBody, tsNow, signMattermostWakeTest(secret, tsNow, retryBody)); rec.Code != http.StatusAccepted || waker.count() != wakesBefore {
		t.Fatal("retried webhook woke a later sleep cycle", rec.Code, waker.count())
	}

	t.Run("lookup failure cannot bypass the durable boundary", func(t *testing.T) {
		unavailable := newRecordingWaker()
		handler := NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{Store: &unavailableSleepLookup{store}, SleepWaker: unavailable, Secret: secret, Now: func() time.Time { return now }})
		req := httptest.NewRequest(http.MethodPost, "/internal/sleep/mattermost-webhook", bytes.NewReader(retryBody))
		req.Header.Set(SleepWakeTimestampHeader, tsNow)
		req.Header.Set(SleepWakeSignatureHeader, signMattermostWakeTest(secret, tsNow, retryBody))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted || unavailable.count() != 0 {
			t.Fatalf("unverified dispatch: code=%d count=%d", rec.Code, unavailable.count())
		}
	})
	t.Run("slow producer sends a current event", func(t *testing.T) {
		at := strconv.FormatInt(now.UnixMilli()-1000, 10)
		before := waker.count()
		currentBody := bytes.ReplaceAll(retryBody, []byte("posted"), []byte("post_edited"))
		if rec := sendSigned(currentBody, at, signMattermostWakeTest(secret, at, currentBody)); rec.Code != http.StatusAccepted || waker.count() != before+1 {
			t.Errorf("current event lost to producer clock skew: code=%d count=%d", rec.Code, waker.count())
		}
	})
	wakesBefore = waker.count()
	// 4. Unknown channel returns 202 without waking.
	store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleeping})
	bodyUnknownCh := []byte(`{"channelId":"unknownchannel123456789012","postId":"` + postID + `","event":"posted","occurredAtMs":1798217000456}`)
	recUnknown := sendSigned(bodyUnknownCh, tsNow, signMattermostWakeTest(secret, tsNow, bodyUnknownCh))
	if recUnknown.Code != http.StatusAccepted {
		t.Fatalf("unknown channel status=%d, want 202", recUnknown.Code)
	}

	// 5. Replay window (±5m), bad signature, tampered body, unknown fields, bad event, oversized body.
	validBody := []byte(`{"channelId":"` + chID + `","postId":"` + postID + `","event":"posted","occurredAtMs":1798217000456}`)
	tsExpired := strconv.FormatInt(now.Add(-5*time.Minute-time.Second).UnixMilli(), 10)
	tsFuture := strconv.FormatInt(now.Add(5*time.Minute+time.Second).UnixMilli(), 10)

	if rec := sendSigned(validBody, tsExpired, signMattermostWakeTest(secret, tsExpired, validBody)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired ts status=%d, want 401", rec.Code)
	}
	if rec := sendSigned(validBody, tsFuture, signMattermostWakeTest(secret, tsFuture, validBody)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("future ts status=%d, want 401", rec.Code)
	}
	if rec := sendSigned(validBody, tsNow, signMattermostWakeTest("wrong-secret", tsNow, validBody)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret status=%d, want 401", rec.Code)
	}
	if rec := sendSigned(validBody, tsNow, "md5=deadbeef"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad sig prefix status=%d, want 401", rec.Code)
	}
	if rec := sendSigned([]byte(string(validBody)+" "), tsNow, signMattermostWakeTest(secret, tsNow, validBody)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered body status=%d, want 401", rec.Code)
	}

	// Unknown JSON field (e.g. accidental PII leak) must be rejected with 400.
	piiBody := []byte(`{"channelId":"` + chID + `","postId":"` + postID + `","event":"posted","occurredAtMs":1798217000456,"message":"secret"}`)
	if rec := sendSigned(piiBody, tsNow, signMattermostWakeTest(secret, tsNow, piiBody)); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status=%d, want 400", rec.Code)
	}

	// Disallowed event must be rejected with 400.
	badEvBody := []byte(`{"channelId":"` + chID + `","postId":"` + postID + `","event":"deleted","occurredAtMs":1798217000456}`)
	if rec := sendSigned(badEvBody, tsNow, signMattermostWakeTest(secret, tsNow, badEvBody)); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad event status=%d, want 400", rec.Code)
	}

	// Oversized body must be rejected with 413.
	bigBody := bytes.Repeat([]byte("a"), maxMattermostWebhookBytes+10)
	if rec := sendSigned(bigBody, tsNow, signMattermostWakeTest(secret, tsNow, bigBody)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status=%d, want 413", rec.Code)
	}

	if waker.count() != wakesBefore {
		t.Fatalf("expected no extra wakes from rejected/unknown webhook calls, got %d", waker.count()-wakesBefore)
	}
}

func TestInternalSleepRoutesPassTenantEnforcementSelfAuth(t *testing.T) {
	for _, p := range []string{"/internal/sleep/verify-edge-ticket", "/internal/sleep/mattermost-webhook"} {
		req := httptest.NewRequest(http.MethodPost, p, nil)
		if middleware.ShouldEnforceTenantBinding(req, nil) {
			t.Fatalf("expected %s to bypass gateway tenant binding when self-authenticated without gateway SA header", p)
		}
		// If a gateway pod presents X-Octogee-K8s-SA-Token, tenant enforcement still engages.
		gwReq := httptest.NewRequest(http.MethodPost, p, nil)
		gwReq.Header.Set(k8sauth.K8sSATokenHeader, testSleepSAJWT)
		if !middleware.ShouldEnforceTenantBinding(gwReq, nil) {
			t.Fatalf("expected %s to engage tenant enforcement when gateway SA header is supplied", p)
		}
	}
}
