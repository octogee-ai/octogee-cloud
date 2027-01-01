package publicroutes

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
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

func TestSleepEdgeTicketVerify(t *testing.T) {
	now := time.UnixMilli(1_798_220_000_000).UTC()
	redeemed := now.Add(-time.Second).UnixMilli()
	live, expired := now.UnixMilli()+1, now.UnixMilli()
	gatewayTicket := func(expires int64, grant map[string]any) *platformstate.GatewayTicket {
		return &platformstate.GatewayTicket{UID: "u1", GatewayID: "gw-1", ExpiresAt: expires, Grant: grant}
	}
	launchTicket := func(expires int64, redeemedAt *int64) *platformstate.ControlTicket {
		return &platformstate.ControlTicket{UID: "u1", GatewayID: "gw-1", ExpiresAt: expires, RedeemedAt: redeemedAt}
	}
	tickets := map[string]*platformstate.GatewayTicket{
		"ws":       gatewayTicket(live, map[string]any{"purpose": "openclaw-ws"}),
		"voice":    gatewayTicket(live, map[string]any{"purpose": "voice-ws"}),
		"expired":  gatewayTicket(expired, map[string]any{"purpose": "openclaw-ws"}),
		"consumed": gatewayTicket(live, map[string]any{"purpose": "openclaw-ws", "consumedAt": redeemed}),
		"schedule": gatewayTicket(live, map[string]any{"registeredAt": now.UnixMilli(), "version": 1}),
	}
	launches := map[string]*platformstate.ControlTicket{
		sha256HexString("launch"):          launchTicket(live, nil),
		sha256HexString("launch-redeemed"): launchTicket(live, &redeemed),
		sha256HexString("launch-expired"):  launchTicket(expired, nil),
	}
	reviewed := func(change func(*k8sauth.ReviewResult)) func() (k8sauth.ReviewResult, error) {
		res := k8sauth.ReviewResult{Authenticated: true, SAName: "gateway-router", Namespace: "octogee", Audiences: []string{sleepwake.Audience}}
		if change != nil {
			change(&res)
		}
		return func() (k8sauth.ReviewResult, error) { return res, nil }
	}
	ask := func(gateway, ticket string) string {
		return `{"gatewayId":"` + gateway + `","ticket":"` + ticket + `"}`
	}

	for _, tc := range []struct {
		name               string
		method, auth, body string
		review             func() (k8sauth.ReviewResult, error)
		gwErr, ctrlErr     error
		want               int
	}{
		{name: "workspace socket ticket", want: 200},
		{name: "voice ticket", body: ask("gw-1", "voice"), want: 200},
		{name: "launch ticket", body: ask("gw-1", "launch"), want: 200},
		{name: "unknown ticket", body: ask("gw-1", "does-not-exist"), want: 401},
		{name: "ticket for another gateway", body: ask("gw-2", "ws"), want: 401},
		{name: "launch ticket for another gateway", body: ask("gw-2", "launch"), want: 401},
		{name: "ticket at its expiry", body: ask("gw-1", "expired"), want: 401},
		{name: "consumed ticket", body: ask("gw-1", "consumed"), want: 401},
		{name: "schedule ledger record", body: ask("gw-1", "schedule"), want: 401},
		{name: "redeemed launch ticket", body: ask("gw-1", "launch-redeemed"), want: 401},
		{name: "launch ticket at its expiry", body: ask("gw-1", "launch-expired"), want: 401},

		{name: "no caller token", auth: "none", want: 401},
		{name: "caller token is not a JWT", auth: "Bearer not-a-jwt", want: 401},
		{name: "unauthenticated caller", review: reviewed(func(r *k8sauth.ReviewResult) { r.Authenticated = false }), want: 401},
		{name: "another audience", review: reviewed(func(r *k8sauth.ReviewResult) { r.Audiences = []string{"wrong-aud"} }), want: 403},
		{name: "another account", review: reviewed(func(r *k8sauth.ReviewResult) { r.SAName = "octogee-gateway" }), want: 403},
		{name: "another namespace", review: reviewed(func(r *k8sauth.ReviewResult) { r.Namespace = "other-ns" }), want: 403},
		{name: "review unavailable", review: func() (k8sauth.ReviewResult, error) {
			return k8sauth.ReviewResult{}, errors.New("apiserver unavailable")
		}, want: 503},

		{name: "GET", method: http.MethodGet, want: 405},
		{name: "unknown field", body: `{"gatewayId":"gw-1","ticket":"ws","extra":true}`, want: 400},
		{name: "malformed gateway", body: ask("../bad", "ws"), want: 400},
		{name: "oversized body", body: ask("gw-1", strings.Repeat("a", maxVerifyEdgeTicketBodyBytes)), want: 413},
		{name: "gateway tickets unavailable", gwErr: errors.New("postgres down"), want: 503},
		{name: "launch tickets unavailable", body: ask("gw-1", "launch"), ctrlErr: errors.New("postgres down"), want: 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.review == nil {
				tc.review = reviewed(nil)
			}
			h := NewSleepEdgeTicketVerifyHandler(SleepEdgeTicketVerifyDeps{
				Store:      &fakeSleepTicketStore{gwTickets: tickets, ctrlTickets: launches, gwErr: tc.gwErr, ctrlErr: tc.ctrlErr},
				Review:     func(context.Context, string) (k8sauth.ReviewResult, error) { return tc.review() },
				Namespace:  "octogee",
				AllowedSAs: []string{"gateway-router"},
				Now:        func() time.Time { return now },
			})
			for attempt := range 2 {
				req := httptest.NewRequest(cmp.Or(tc.method, http.MethodPost), "/internal/sleep/verify-edge-ticket", strings.NewReader(cmp.Or(tc.body, ask("gw-1", "ws"))))
				if tc.auth != "none" {
					req.Header.Set("Authorization", cmp.Or(tc.auth, "Bearer "+testSleepSAJWT))
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				var out map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != tc.want || out["valid"] != (tc.want == http.StatusOK) {
					t.Fatalf("attempt %d: %d %s, want %d", attempt+1, rec.Code, rec.Body.String(), tc.want)
				}
			}
		})
	}
	if launches[sha256HexString("launch")].RedeemedAt != nil {
		t.Fatal("checking a launch ticket redeemed it")
	}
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

const (
	webhookSecret  = "octogee-wake-hmac-test-secret-0123456789"
	webhookChannel = "chan1234567890123456789012"
	webhookGateway = "gw-builder-1"
	// The database clock runs ahead of this replica by this many milliseconds.
	webhookDatabaseOffset = 17
)

// webhookFixture is one sleeping gateway whose owner's channel the webhook names.
type webhookFixture struct {
	store *sleepWakeProxyFakeStore
	waker *recordingWaker
	now   time.Time
}

func newWebhookFixture() *webhookFixture {
	slug, channel := "alice", webhookChannel
	base := newFakePublicStore()
	base.users["u1"] = &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: webhookGateway}}
	base.workspaces[slug] = &platformstate.WorkspaceRecord{Slug: slug, OwnerUID: "u1"}
	f := &webhookFixture{now: time.UnixMilli(1_798_217_000_456).UTC(), waker: newRecordingWaker(), store: &sleepWakeProxyFakeStore{
		fakePublicStore: base, durableOffset: webhookDatabaseOffset, sleepStates: map[string]*platformstate.GatewaySleepState{},
		channelsByMMID: map[string]*platformstate.WorkspaceChannel{
			channel: {Scope: platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}, ChannelID: "coach-dm", MattermostChannelID: &channel},
		},
	}}
	f.setState(platformstate.SleepStateSleeping, time.Time{})
	return f
}

// setState puts the gateway in a sleep state whose replay boundary is from, if set.
func (f *webhookFixture) setState(state string, from time.Time) {
	record := &platformstate.GatewaySleepState{GatewayID: webhookGateway, SleepState: state}
	if !from.IsZero() {
		ms := from.UnixMilli()
		record.ReplayFromMs = &ms
	}
	f.store.setSleepState(webhookGateway, record)
}

func (f *webhookFixture) replica(change func(*SleepMattermostWebhookDeps)) http.Handler {
	deps := SleepMattermostWebhookDeps{Store: f.store, SleepWaker: f.waker, Secret: webhookSecret, Now: func() time.Time { return f.now }}
	if change != nil {
		change(&deps)
	}
	return NewSleepMattermostWebhookHandler(deps)
}

func (f *webhookFixture) event() mattermostWakeWebhookPayload {
	return mattermostWakeWebhookPayload{ChannelID: webhookChannel, PostID: "post1234567890123456789012", Event: "posted", OccurredAtMs: f.now.UnixMilli()}
}

func webhookBody(t *testing.T, event mattermostWakeWebhookPayload) []byte {
	t.Helper()
	body, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func sendWebhook(h http.Handler, body []byte, signedAt time.Time) *httptest.ResponseRecorder {
	ts := strconv.FormatInt(signedAt.UnixMilli(), 10)
	return sendSignedWebhook(h, body, ts, signMattermostWakeTest(webhookSecret, ts, body))
}

func sendSignedWebhook(h http.Handler, body []byte, ts, signature string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/internal/sleep/mattermost-webhook", bytes.NewReader(body))
	req.Header.Set(SleepWakeTimestampHeader, ts)
	req.Header.Set(SleepWakeSignatureHeader, signature)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSleepMattermostWebhookRefusals(t *testing.T) {
	f := newWebhookFixture()
	h := f.replica(nil)
	event := f.event()
	valid := webhookBody(t, event)
	unknownChannel := event
	unknownChannel.ChannelID = "unknownchannel123456789012"
	deleted := event
	deleted.Event = "deleted"
	at := func(skew time.Duration) string { return strconv.FormatInt(f.now.Add(skew).UnixMilli(), 10) }

	for _, tc := range []struct {
		name         string
		body, signed []byte
		ts, secret   string
		signature    string
		handler      http.Handler
		want         int
	}{
		{name: "no secret configured", handler: f.replica(func(d *SleepMattermostWebhookDeps) { d.Secret = "   " }), want: 503},
		{name: "unknown channel", body: webhookBody(t, unknownChannel), want: 202},
		{name: "signed five minutes ago", body: webhookBody(t, unknownChannel), ts: at(-5 * time.Minute), want: 202},
		{name: "signed over five minutes ago", ts: at(-5*time.Minute - time.Millisecond), want: 401},
		{name: "signed five minutes ahead", body: webhookBody(t, unknownChannel), ts: at(5 * time.Minute), want: 202},
		{name: "signed over five minutes ahead", ts: at(5*time.Minute + time.Millisecond), want: 401},
		{name: "another secret", secret: "wrong-secret", want: 401},
		{name: "another signature scheme", signature: "md5=deadbeef", want: 401},
		{name: "body changed after signing", body: append(slices.Clone(valid), ' '), signed: valid, want: 401},
		{name: "a field that could carry the message", body: append(valid[:len(valid)-1:len(valid)-1], `,"message":"secret"}`...), want: 400},
		{name: "another event", body: webhookBody(t, deleted), want: 400},
		{name: "oversized body", body: bytes.Repeat([]byte("a"), maxMattermostWebhookBytes+1), want: 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.handler == nil {
				tc.handler = h
			}
			if tc.body == nil {
				tc.body = valid
			}
			if tc.signed == nil {
				tc.signed = tc.body
			}
			ts := cmp.Or(tc.ts, at(0))
			signature := cmp.Or(tc.signature, signMattermostWakeTest(cmp.Or(tc.secret, webhookSecret), ts, tc.signed))
			if rec := sendSignedWebhook(tc.handler, tc.body, ts, signature); rec.Code != tc.want || f.waker.count() != 0 {
				t.Fatalf("status %d with %d wakes, want %d with none: %s", rec.Code, f.waker.count(), tc.want, rec.Body.String())
			}
		})
	}
}

func TestSleepMattermostWebhookWakesOnlyASleepingGateway(t *testing.T) {
	type obj = mattermostWakeWebhookPayload
	older := func(e *obj) { e.OccurredAtMs -= 1000 }
	for _, tc := range []struct {
		name    string
		change  func(*obj)
		setup   func(*webhookFixture)
		deps    func(*webhookFixture, *SleepMattermostWebhookDeps)
		skew    time.Duration
		want    int
		wakes   int
		wakeAge time.Duration
	}{
		{name: "post", want: 202, wakes: 1},
		{name: "edit", change: func(e *obj) { e.Event = "post_edited" }, want: 202, wakes: 1},
		{name: "reaction", change: func(e *obj) { e.Event = "reaction_added" }, want: 202, wakes: 1},
		{name: "secret with surrounding space", deps: func(_ *webhookFixture, d *SleepMattermostWebhookDeps) { d.Secret = "  " + webhookSecret + "\n" }, want: 202, wakes: 1},
		{name: "a second old", change: older, want: 202, wakes: 1, wakeAge: time.Second},
		{name: "awake gateway", setup: func(f *webhookFixture) { f.setState(platformstate.SleepStateAwake, time.Time{}) }, want: 202},
		{name: "sleep state unavailable", deps: func(f *webhookFixture, d *SleepMattermostWebhookDeps) { d.Store = &unavailableSleepLookup{f.store} }, want: 202},
		{name: "wake not recorded but its receipt is", setup: func(f *webhookFixture) { f.store.recordErr = context.DeadlineExceeded }, want: 503, wakes: 1},
		{name: "older than this sleep", change: older, setup: func(f *webhookFixture) {
			f.setState(platformstate.SleepStateSleeping, f.now.Add(-100*time.Millisecond))
		}, want: 202},
		{name: "producer clock one second behind", change: older, skew: -time.Second, setup: func(f *webhookFixture) {
			f.setState(platformstate.SleepStateSleeping, f.now.Add(-100*time.Millisecond))
		}, want: 202, wakes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWebhookFixture()
			if tc.setup != nil {
				tc.setup(f)
			}
			event := f.event()
			if tc.change != nil {
				tc.change(&event)
			}
			h := f.replica(func(d *SleepMattermostWebhookDeps) {
				if tc.deps != nil {
					tc.deps(f, d)
				}
			})
			rec := sendWebhook(h, webhookBody(t, event), f.now.Add(tc.skew))
			var want []wakeCall
			if tc.wakes == 1 {
				want = []wakeCall{{GatewayID: webhookGateway, Reason: sleepwake.ReasonMattermostPost, OccurredAtMs: f.now.Add(-tc.wakeAge).UnixMilli() + webhookDatabaseOffset}}
			}
			if rec.Code != tc.want || !reflect.DeepEqual(f.waker.calls, want) {
				t.Fatalf("status %d, wakes %+v, want %d, %+v: %s", rec.Code, f.waker.calls, tc.want, want, rec.Body.String())
			}
			if !slices.Equal(f.store.recorded, []string{webhookGateway}) {
				t.Fatalf("recorded wakes for %v", f.store.recorded)
			}
		})
	}
}

// A delivery that is retried after the gateway began another sleep still belongs to the first one.
func TestSleepMattermostWebhookRetriesKeepTheirFirstObservation(t *testing.T) {
	outage := context.DeadlineExceeded
	for _, tc := range []struct {
		name                  string
		recordErr, receiptErr error
		lookup                string
		observationsFull      bool
		otherReplica, resign  bool
		first                 int
	}{
		{name: "accepted the first time", first: 202},
		{name: "nothing saved", recordErr: outage, receiptErr: outage, first: 503},
		{name: "nothing saved, freshly signed for another replica", recordErr: outage, receiptErr: outage, otherReplica: true, resign: true, first: 503},
		{name: "receipt saved, another replica", recordErr: outage, otherReplica: true, first: 503},
		{name: "channel lookup failed", lookup: "channel", first: 503},
		{name: "channel lookup failed while the replica tracks no more posts", lookup: "channel", observationsFull: true, first: 503},
		{name: "workspace lookup failed", lookup: "workspace", first: 503},
		{name: "user lookup failed", lookup: "user", first: 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWebhookFixture()
			lookup := &failingWakeLookup{f.store, tc.lookup}
			observations := &MattermostWakeObservations{}
			if tc.observationsFull {
				for i := range 1024 {
					_, finish := observations.reserve(sha256.Sum256([]byte(strconv.Itoa(i))), f.now, f.now)
					finish(time.Time{}, true)
				}
			}
			h := f.replica(func(d *SleepMattermostWebhookDeps) { d.Store, d.WakeObservations = lookup, observations })
			initial, body := f.now, webhookBody(t, f.event())

			f.setState(platformstate.SleepStateAwake, time.Time{})
			f.store.recordErr, f.store.receiptErr = tc.recordErr, tc.receiptErr
			first := sendWebhook(h, body, initial)
			if first.Code != tc.first || (first.Header().Get("Retry-After") != "") != (tc.first == http.StatusServiceUnavailable) {
				t.Fatalf("first delivery: %d, Retry-After %q, want %d", first.Code, first.Header().Get("Retry-After"), tc.first)
			}

			f.store.recordErr, f.store.receiptErr, lookup.fail = nil, nil, ""
			f.now = initial.Add(2 * time.Second)
			f.setState(platformstate.SleepStateSleepingPrep, initial.Add(time.Second))
			signedAt := initial
			if tc.resign {
				signedAt = f.now
			}
			if tc.otherReplica {
				h = f.replica(nil)
			}
			f.store.lastAttempt = 0
			retry := sendWebhook(h, body, signedAt)
			if want := initial.UnixMilli() + webhookDatabaseOffset; retry.Code != http.StatusAccepted || f.waker.count() != 0 || f.store.lastAttempt != want || f.store.scheduledAt != 0 {
				t.Fatalf("retry: %d with %d wakes, recorded at %d and scheduled at %d, want 202 with none, %d and 0", retry.Code, f.waker.count(), f.store.lastAttempt, f.store.scheduledAt, want)
			}
		})
	}
}

func TestSleepMattermostWebhookWakesForAnotherEventAfterARepeatedOne(t *testing.T) {
	for name, change := range map[string]func(*mattermostWakeWebhookPayload){
		"edit of the same post": func(e *mattermostWakeWebhookPayload) { e.Event = "post_edited" },
		"another post":          func(e *mattermostWakeWebhookPayload) { e.PostID = "post1234567890123456789013" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newWebhookFixture()
			h, initial, event := f.replica(nil), f.now, f.event()
			send := func(wakes int) {
				t.Helper()
				if rec := sendWebhook(h, webhookBody(t, event), initial); rec.Code != http.StatusAccepted || f.waker.count() != wakes {
					t.Fatalf("%s: %d with %d wakes, want 202 with %d", event.Event, rec.Code, f.waker.count(), wakes)
				}
			}
			f.setState(platformstate.SleepStateAwake, time.Time{})
			send(0)
			f.now = initial.Add(2 * time.Second)
			f.setState(platformstate.SleepStateSleeping, initial.Add(time.Second))
			send(0)
			change(&event)
			send(1)
		})
	}
}

func TestSleepMattermostWebhookOverlappingDeliveriesShareTheEarliestObservation(t *testing.T) {
	// start sends a delivery that stops in the channel lookup until release is closed.
	start := func(t *testing.T, f *webhookFixture, h http.Handler, blocked *blockedChannelStore, body []byte) <-chan int {
		t.Helper()
		done, signedAt := make(chan int, 1), f.now
		go func() { done <- sendWebhook(h, body, signedAt).Code }()
		select {
		case <-blocked.entered:
		case code := <-done:
			t.Fatalf("lookup skipped: %d", code)
		}
		return done
	}
	blockedReplica := func(f *webhookFixture, observations *MattermostWakeObservations) (*blockedChannelStore, http.Handler) {
		blocked := &blockedChannelStore{sleepWakeProxyFakeStore: f.store, entered: make(chan struct{}), release: make(chan struct{})}
		return blocked, f.replica(func(d *SleepMattermostWebhookDeps) { d.Store, d.WakeObservations = blocked, observations })
	}

	for name, sleepWaker := range map[string]sleepwake.Waker{"neither is saved": newRecordingWaker(), "neither is saved and nothing can wake": nil} {
		t.Run(name, func(t *testing.T) {
			f := newWebhookFixture()
			blocked := &overlappingWebhookStore{f.store, make(chan time.Time, 2), make(chan struct{})}
			h := f.replica(func(d *SleepMattermostWebhookDeps) { d.Store, d.SleepWaker = blocked, sleepWaker })
			initial, body := f.now, webhookBody(t, f.event())
			done := make(chan int, 2)
			send := func() { done <- sendWebhook(h, body, initial).Code }
			go send()
			first := <-blocked.observations
			f.now = initial.Add(time.Second)
			go send()
			second := <-blocked.observations
			close(blocked.release)
			for range 2 {
				if code := <-done; code != http.StatusServiceUnavailable {
					t.Errorf("status %d", code)
				}
			}
			if !first.Equal(initial) || !second.Equal(initial) {
				t.Errorf("observations %v and %v, want %v", first, second, initial)
			}
		})
	}
	t.Run("the later one reports an earlier post and only the first receipt is saved", func(t *testing.T) {
		f := newWebhookFixture()
		blocked, h := blockedReplica(f, nil)
		body, earlier := webhookBody(t, f.event()), f.now.Add(-2*time.Second)
		f.setState(platformstate.SleepStateSleepingPrep, f.now.Add(-time.Second))
		done := start(t, f, h, blocked, body)
		f.store.receiptErr = context.DeadlineExceeded
		second := sendWebhook(h, body, f.now.Add(2*time.Second))
		close(blocked.release)
		if code := <-done; code != http.StatusServiceUnavailable || second.Code != http.StatusServiceUnavailable {
			t.Fatalf("outage responses = %d, %d", code, second.Code)
		}
		f.store.receiptErr = nil
		rec := sendWebhook(h, body, f.now)
		if want := earlier.UnixMilli() + webhookDatabaseOffset; rec.Code != http.StatusAccepted || f.waker.count() != 0 || f.store.lastAttempt != want {
			t.Errorf("retry: %d with %d wakes, recorded at %d, want %d", rec.Code, f.waker.count(), f.store.lastAttempt, want)
		}
	})
	t.Run("a REST response reports an earlier post during the lookup", func(t *testing.T) {
		f := newWebhookFixture()
		observations := &MattermostWakeObservations{}
		blocked, h := blockedReplica(f, observations)
		event, earlier := f.event(), f.now.Add(-2*time.Second)
		f.setState(platformstate.SleepStateSleepingPrep, f.now.Add(-time.Second))
		done := start(t, f, h, blocked, webhookBody(t, event))
		_, finish := observations.reserve(event.fingerprint(), earlier, earlier)
		close(blocked.release)
		code := <-done
		finish(time.Time{}, false)
		if want := earlier.UnixMilli() + webhookDatabaseOffset; code != http.StatusAccepted || f.waker.count() != 0 || f.store.lastAttempt != want {
			t.Errorf("%d with %d wakes, recorded at %d, want %d", code, f.waker.count(), f.store.lastAttempt, want)
		}
	})
	t.Run("a retry overtakes the lookup after 1,024 posts in unknown channels", func(t *testing.T) {
		f := newWebhookFixture()
		blocked, h := blockedReplica(f, nil)
		blocked.first.Store(true)
		unknown := f.event()
		unknown.ChannelID = "unknownchannel123456789012"
		for i := range 1024 {
			unknown.PostID = "post" + strconv.Itoa(i)
			if rec := sendWebhook(h, webhookBody(t, unknown), f.now); rec.Code != http.StatusAccepted {
				t.Fatal(rec.Code)
			}
		}
		blocked.first.Store(false)
		initial, body := f.now, webhookBody(t, f.event())
		f.setState(platformstate.SleepStateSleepingPrep, initial.Add(time.Second))
		done := start(t, f, h, blocked, body)
		f.now = initial.Add(2 * time.Second)
		retry := sendWebhook(h, body, initial)
		close(blocked.release)
		if code := <-done; code != http.StatusAccepted || retry.Code != http.StatusAccepted || f.waker.count() != 0 {
			t.Errorf("lookup race: %d %d with %d wakes", code, retry.Code, f.waker.count())
		}
	})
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
