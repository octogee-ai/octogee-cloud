package publicroutes

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/sleepwake"
)

type sleepWakeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f sleepWakeRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type wakeCall struct {
	GatewayID    string
	Reason       string
	OccurredAtMs int64
}

type recordingWaker struct {
	mu    sync.Mutex
	calls []wakeCall
	ch    chan wakeCall
}

func newRecordingWaker() *recordingWaker {
	return &recordingWaker{ch: make(chan wakeCall, 16)}
}

func (w *recordingWaker) WakeAsync(gatewayID, reason string) {
	w.WakeAsyncForEvent(gatewayID, reason, 0)
}

func (w *recordingWaker) WakeAsyncForEvent(gatewayID, reason string, at int64) {
	call := wakeCall{GatewayID: gatewayID, Reason: reason, OccurredAtMs: at}
	w.mu.Lock()
	w.calls = append(w.calls, call)
	w.mu.Unlock()
	w.ch <- call
}

func (w *recordingWaker) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.calls)
}

type sleepWakeProxyFakeStore struct {
	*fakePublicStore
	mu             sync.RWMutex
	channelsByMMID map[string]*platformstate.WorkspaceChannel
	sleepStates    map[string]*platformstate.GatewaySleepState
	recorded       []string
	scheduledAt    int64
	lastAttempt    int64
	recordErr      error
	receiptErr     error
	durableOffset  int64
	events         map[[32]byte]int64
	started        chan int64
	release        chan struct{}
}

func (s *sleepWakeProxyFakeStore) RecordMattermostWake(_ context.Context, gatewayID string, observedAt time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started != nil {
		s.started <- observedAt.UnixMilli() + s.durableOffset
		<-s.release
	}
	s.recorded = append(s.recorded, gatewayID)
	at := observedAt.UnixMilli() + s.durableOffset
	s.lastAttempt = at
	state := s.sleepStates[gatewayID]
	if s.recordErr == nil && state != nil && state.SleepState != platformstate.SleepStateAwake && (state.ReplayFromMs == nil || *state.ReplayFromMs <= at) && (s.scheduledAt == 0 || s.scheduledAt > at) {
		s.scheduledAt = at
	}
	return at, s.recordErr
}

func (s *sleepWakeProxyFakeStore) RecordMattermostWebhook(ctx context.Context, gatewayID string, observedAt time.Time, key [32]byte) (int64, error) {
	if s.receiptErr != nil {
		return 0, s.receiptErr
	}
	at := s.pin(key, observedAt.UnixMilli()+s.durableOffset)
	return s.RecordMattermostWake(ctx, gatewayID, time.UnixMilli(at-s.durableOffset))
}

func (s *sleepWakeProxyFakeStore) PreserveMattermostReceipt(_ context.Context, _ string, observed time.Time, key [32]byte) error {
	if s.receiptErr != nil {
		return s.receiptErr
	}
	s.pin(key, observed.UnixMilli()+s.durableOffset)
	return nil
}

func (s *sleepWakeProxyFakeStore) pin(key [32]byte, at int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events == nil {
		s.events = make(map[[32]byte]int64)
	}
	if old, ok := s.events[key]; ok && old < at {
		return old
	}
	s.events[key] = at
	return at
}

func (s *sleepWakeProxyFakeStore) FindWorkspaceChannelByMattermostID(_ context.Context, mmChannelID string) (*platformstate.WorkspaceChannel, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.channelsByMMID[mmChannelID], nil
}

func (s *sleepWakeProxyFakeStore) GetGatewaySleepState(_ context.Context, gatewayID string) (*platformstate.GatewaySleepState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sleepStates[gatewayID], nil
}

func (s *sleepWakeProxyFakeStore) setSleepState(gatewayID string, state *platformstate.GatewaySleepState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sleepStates[gatewayID] = state
}

func TestMattermostRestProxySpeculativeWakeOn2xxMutations(t *testing.T) {
	const (
		chID     = "chan1234567890123456789012"
		postID   = "post1234567890123456789012"
		mmUserID = "mmus1234567890123456789012"
		mmToken  = "mm-personal-token-xyz"
		gwID     = "gw-starter-1"
	)
	slug := "alice"
	mmUserCopy := mmUserID
	chIDCopy := chID

	base := newFakePublicStore()
	base.users["u1"] = &platformstate.PlatformUserRecord{
		UID:              "u1",
		Slug:             &slug,
		MattermostUserID: &mmUserCopy,
		Gateway:          &platformstate.IsolatedGatewayMirror{GatewayID: gwID},
	}
	base.workspaces[slug] = &platformstate.WorkspaceRecord{
		Slug:     slug,
		OwnerUID: "u1",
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
	store.started = make(chan int64, 1)
	store.release = make(chan struct{}, 1)
	store.durableOffset = 60000
	credsCache := NewMMCredsCache(nil)
	credsCache.Set("u1", mmToken, mmUserID)

	var (
		upstreamStatus int
		upstreamBody   string
	)
	mmClient := &http.Client{
		Transport: sleepWakeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: upstreamStatus,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(bytes.NewBufferString(upstreamBody)),
			}, nil
		}),
	}

	waker := newRecordingWaker()
	var onPostCreatedCalls int
	observations := &MattermostWakeObservations{}
	proxy := NewMattermostRestProxyHandler(MattermostProxyDeps{
		WakeObservations: observations,
		Store:            store,
		SleepWakeStore:   store,
		SleepWaker:       waker,
		MMInternalURL:    "http://mattermost.octogee.svc.cluster.local:8065",
		HTTPClient:       mmClient,
		CredsCache:       credsCache,
		OnPostCreated: func(status int, body []byte) {
			if status == http.StatusCreated && len(body) > 0 {
				onPostCreatedCalls++
			}
		},
	})

	cases := []struct {
		name       string
		method     string
		path       string
		status     int
		respBody   string
		authHeader string
		wantReason string
	}{
		{
			name:       "POST /api/v4/posts 201 wakes via channel_id",
			method:     http.MethodPost,
			path:       "/api/v4/posts",
			status:     http.StatusCreated,
			respBody:   `{"id":"` + postID + `","channel_id":"` + chID + `","user_id":"` + mmUserID + `","message":"hi"}`,
			wantReason: sleepwake.ReasonMattermostPost,
		},
		{
			name:       "POST /api/v4/reactions 200 wakes via user_id",
			method:     http.MethodPost,
			path:       "/api/v4/reactions",
			status:     http.StatusOK,
			respBody:   `{"user_id":"` + mmUserID + `","post_id":"` + postID + `","emoji_name":"thumbsup"}`,
			wantReason: sleepwake.ReasonMattermostPost,
		},
		{
			name:       "PUT /api/v4/posts/{id}/patch 200 wakes via channel_id",
			method:     http.MethodPut,
			path:       "/api/v4/posts/" + postID + "/patch",
			status:     http.StatusOK,
			respBody:   `{"id":"` + postID + `","channel_id":"` + chID + `","user_id":"` + mmUserID + `","message":"edited"}`,
			wantReason: sleepwake.ReasonMattermostPost,
		},
		{
			name:       "POST /api/v4/posts/{id}/actions/{action} 200 wakes via creds cache fallback",
			method:     http.MethodPost,
			path:       "/api/v4/posts/" + postID + "/actions/approve",
			status:     http.StatusOK,
			respBody:   `{"status":"OK"}`,
			authHeader: "Bearer " + mmToken,
			wantReason: sleepwake.ReasonMattermostCallback,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstreamStatus = tc.status
			upstreamBody = tc.respBody
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			proxy.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			var durableAt int64
			select {
			case durableAt = <-store.started:
			case <-time.After(2 * time.Second):
				t.Fatal("durable write never started")
			}
			select {
			case early := <-waker.ch:
				store.release <- struct{}{}
				t.Fatalf("wake before persistence: %+v", early)
			default:
			}
			store.release <- struct{}{}
			select {
			case got := <-waker.ch:
				if got.GatewayID != gwID || got.Reason != tc.wantReason || got.OccurredAtMs != durableAt {
					t.Fatalf("wake = %+v, want {%s %s}", got, gwID, tc.wantReason)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for speculative wake")
			}
		})
	}
	store.mu.RLock()
	if len(store.recorded) != len(cases) || store.recorded[0] != gwID {
		t.Errorf("durable wake requests before async dispatch = %v", store.recorded)
	}
	store.mu.RUnlock()
	if onPostCreatedCalls != 1 {
		t.Fatalf("OnPostCreated calls = %d, want 1", onPostCreatedCalls)
	}

	// The signed webhook was accepted before a new preparation. Late
	// upstream headers must dispatch with the same original timestamp.
	store.mu.Lock()
	store.started = nil
	store.release = nil
	store.mu.Unlock()
	original := time.UnixMilli(1234)
	event := mattermostWakeWebhookPayload{ChannelID: chID, PostID: postID, Event: "posted", OccurredAtMs: original.UnixMilli()}
	canonical, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	durable, err := store.RecordMattermostWebhook(t.Context(), gwID, original, sha256.Sum256(canonical))
	if err != nil {
		t.Fatal(err)
	}
	upstreamStatus = http.StatusCreated
	upstreamBody = `{"id":"` + postID + `","channel_id":"` + chID + `","create_at":1234}`
	proxy.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v4/posts", strings.NewReader("{}")))
	select {
	case got := <-waker.ch:
		if got.OccurredAtMs != durable {
			t.Errorf("delayed response advanced post time from %d to %d", durable, got.OccurredAtMs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing correlated dispatch")
	}

	// Mattermost's clock trails the API. A fresh create_at appears
	// inside the request but before preparation. The first proxy receipt
	// must admit the post and keep its original identity for webhooks.
	t.Run("slow upstream with delayed headers before webhook", func(t *testing.T) {
		original := mmClient.Transport
		defer func() { mmClient.Transport = original }()
		var posted, cutoff int64
		mmClient.Transport = sleepWakeRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			posted = time.Now().UnixMilli()
			cutoff = posted + store.durableOffset + 1
			store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleepingPrep, ReplayFromMs: &cutoff})
			<-time.After(5 * time.Millisecond)
			body := `{"id":"` + postID + `","channel_id":"` + chID + `","create_at":` + strconv.FormatInt(posted, 10) + `}`
			return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		started, release := make(chan int64, 1), make(chan struct{})
		store.mu.Lock()
		store.started, store.release = started, release
		store.mu.Unlock()
		proxy.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v4/posts", strings.NewReader("{}")))
		durableAt := <-started
		close(release)
		store.mu.Lock()
		store.started, store.release = nil, nil
		store.mu.Unlock()
		if durableAt < cutoff {
			t.Fatalf("slow upstream suppressed current post: %d < %d", durableAt, cutoff)
		}
		select {
		case got := <-waker.ch:
			event.OccurredAtMs = posted
			retry, err := store.RecordMattermostWebhook(t.Context(), gwID, time.Now().Add(time.Minute), event.fingerprint())
			if err != nil || got.OccurredAtMs < cutoff || retry != got.OccurredAtMs {
				t.Errorf("cutoff=%d proxy=%d webhook=%d err=%v", cutoff, got.OccurredAtMs, retry, err)
			}
		case <-time.After(2 * time.Second):
			t.Error("slow upstream suppressed current post")
		}
		store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleeping})
	})

	t.Run("proxy on another replica overtakes initial webhook lookup", func(t *testing.T) {
		const secret = "test-only-webhook-key"
		initial := time.Now().Add(-time.Second)
		id := "post1234567890123456789020"
		at := strconv.FormatInt(initial.UnixMilli(), 10)
		body := []byte(`{"channelId":"` + chID + `","postId":"` + id + `","event":"posted","occurredAtMs":` + at + `}`)
		blocked := &blockedChannelStore{sleepWakeProxyFakeStore: store, entered: make(chan struct{}), release: make(chan struct{})}
		h := NewSleepMattermostWebhookHandler(SleepMattermostWebhookDeps{Store: blocked, Secret: secret, Now: func() time.Time { return initial }})
		req := httptest.NewRequest(http.MethodPost, "/internal/sleep/mattermost-webhook", bytes.NewReader(body))
		req.Header.Set(SleepWakeTimestampHeader, at)
		req.Header.Set(SleepWakeSignatureHeader, signMattermostWakeTest(secret, at, body))
		done := make(chan int, 1)
		go func() { rec := httptest.NewRecorder(); h.ServeHTTP(rec, req); done <- rec.Code }()
		select {
		case <-blocked.entered:
		case code := <-done:
			t.Fatalf("lookup skipped: %d", code)
		}
		upstreamBody = `{"id":"` + id + `","channel_id":"` + chID + `","create_at":` + at + `}`
		proxy.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v4/posts", strings.NewReader("{}")))
		select {
		case got := <-waker.ch:
			if got.OccurredAtMs != initial.UnixMilli()+store.durableOffset {
				t.Errorf("proxy skipped pending receipt: %d", got.OccurredAtMs)
			}
		case <-time.After(2 * time.Second):
			t.Error("missing proxy observation")
		}
		close(blocked.release)
		if code := <-done; code != http.StatusAccepted {
			t.Errorf("webhook status %d", code)
		}
	})

	// Non-2xx responses MUST NOT fire speculative wake.
	before := waker.count()
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusInternalServerError} {
		upstreamStatus = status
		upstreamBody = `{"id":"` + postID + `","channel_id":"` + chID + `","user_id":"` + mmUserID + `"}`
		for _, r := range [][2]string{
			{http.MethodPost, "/api/v4/posts"},
			{http.MethodPost, "/api/v4/reactions"},
			{http.MethodPut, "/api/v4/posts/" + postID + "/patch"},
			{http.MethodPost, "/api/v4/posts/" + postID + "/actions/approve"},
		} {
			req := httptest.NewRequest(r[0], r[1], strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+mmToken)
			rec := httptest.NewRecorder()
			proxy.ServeHTTP(rec, req)
			if rec.Code != status {
				t.Fatalf("%s %s status = %d, want %d", r[0], r[1], rec.Code, status)
			}
		}
	}

	// Read-only GET must not fire wake even on 200.
	upstreamStatus = http.StatusOK
	upstreamBody = `{"order":[]}`
	recGet := httptest.NewRecorder()
	proxy.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/api/v4/channels/"+chID+"/posts", nil))
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET posts status = %d, want 200", recGet.Code)
	}

	// Awake gateway must not fire wake on 201 post.
	store.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateAwake})
	upstreamStatus = http.StatusCreated
	upstreamBody = `{"id":"` + postID + `","channel_id":"` + chID + `","user_id":"` + mmUserID + `"}`
	recAwake := httptest.NewRecorder()
	proxy.ServeHTTP(recAwake, httptest.NewRequest(http.MethodPost, "/api/v4/posts", strings.NewReader(`{}`)))
	if recAwake.Code != http.StatusCreated {
		t.Fatalf("awake POST status = %d, want 201", recAwake.Code)
	}

	// Allow any stray goroutine to run and assert zero extra wakes.
	time.Sleep(50 * time.Millisecond)
	if waker.count() != before {
		t.Fatalf("expected no additional wakes for non-2xx / GET / awake gateway, got %d extra", waker.count()-before)
	}
}

func TestMattermostControlUICommandSpeculativeWake(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	now := time.UnixMilli(1_700_000_000_000)
	teamID := "team1234567890123456789012"
	mmUserID := "mmuid123456789012345678901"
	slug := "alice"
	ownerUID := "u1"
	gwID := "gw-iso-1"
	liveRel := 1

	store := newFakePublicStore()
	store.users[ownerUID] = &platformstate.PlatformUserRecord{
		UID:              ownerUID,
		Slug:             &slug,
		MattermostUserID: &mmUserID,
		Gateway:          &platformstate.IsolatedGatewayMirror{GatewayID: gwID},
	}
	store.workspaces[slug] = &platformstate.WorkspaceRecord{
		Slug:             slug,
		OwnerUID:         ownerUID,
		MattermostTeamID: &teamID,
	}
	store.gateways[gwID] = &platformstate.GatewayRoot{
		GatewayID:      gwID,
		GatewayClass:   "isolated",
		DesiredStatus:  "running",
		OwnerUID:       &ownerUID,
		BuilderSlug:    &slug,
		LiveRelease:    &liveRel,
		DesiredRelease: liveRel,
		BuilderAccess:  map[string]any{"controlUiEnabled": true},
	}
	store.releases[gwID] = []platformstate.GatewayRelease{
		{
			GatewayID: gwID,
			Release:   liveRel,
			Payload:   map[string]any{"revisionId": "rev-1"},
		},
	}
	// Stale heartbeat (as expected while frozen/sleeping) should still allow /ui launch + wake.
	store.registry[gwID] = controlTestRegistry(gwID, now.UnixMilli()-300_000)

	var (
		mu         sync.Mutex
		sleepState = &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleeping}
	)
	wrappedStore := &sleepWakeProxyFakeStore{
		fakePublicStore: store,
		sleepStates: map[string]*platformstate.GatewaySleepState{
			gwID: sleepState,
		},
	}
	waker := newRecordingWaker()
	sleepChecked := make(chan struct{}, 8)
	h := NewMattermostCommandsHandler(MattermostCommandsDeps{
		Store:               wrappedStore,
		RouterPublicKey:     pubPEM,
		CommandTokenMatches: func(context.Context, string, string, string) (bool, error) { return true, nil },
		APIPublicURL:        "https://api.example.com",
		SleepWaker:          waker,
		GetGatewaySleepState: func(_ context.Context, id string) (*platformstate.GatewaySleepState, error) {
			mu.Lock()
			s := sleepState
			mu.Unlock()
			select {
			case sleepChecked <- struct{}{}:
			default:
			}
			if id == gwID {
				return s, nil
			}
			return nil, nil
		},
		Now: func() time.Time { return now },
	})

	invokeUI := func() *httptest.ResponseRecorder {
		req := commandFrom("10.0.0.9:40000", "203.0.113.7")
		ts := strconv.FormatInt(now.UnixMilli(), 10)
		sum := sha256.Sum256([]byte(limitedCommandBody))
		sig := ed25519.Sign(priv, []byte("v1-mattermost-command\ncontrol-ui\n"+ts+"\n"+hex.EncodeToString(sum[:])))
		req.Header.Set("X-Octogee-Mattermost-Command", "control-ui")
		req.Header.Set("X-Octogee-Mattermost-Command-Timestamp", ts)
		req.Header.Set("X-Octogee-Mattermost-Command-Signature", hex.EncodeToString(sig))
		return serveCommand(h, req)
	}

	rec := invokeUI()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/g/"+gwID+"/openclaw/launch/") {
		t.Fatalf("expected Control UI launch link, got status=%d body=%s", rec.Code, rec.Body.String())
	}
	<-sleepChecked
	select {
	case got := <-waker.ch:
		if got.GatewayID != gwID || got.Reason != sleepwake.ReasonHTTP {
			t.Fatalf("wake = %+v, want {%s %s}", got, gwID, sleepwake.ReasonHTTP)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for /ui speculative wake")
	}

	// Awake gateway with fresh heartbeat should mint launch without firing another wake.
	mu.Lock()
	sleepState = &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateAwake}
	mu.Unlock()
	wrappedStore.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateAwake})
	store.registry[gwID] = controlTestRegistry(gwID, now.UnixMilli())
	rec2 := invokeUI()
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "/g/"+gwID+"/openclaw/launch/") {
		t.Fatalf("awake /ui status = %d body=%s, want launch link", rec2.Code, rec2.Body.String())
	}
	select {
	case <-sleepChecked:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for awake /ui sleep-state check")
	}

	// Refused /ui (controlUiEnabled=false) on sleeping gateway must NOT wake.
	mu.Lock()
	sleepState = &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleeping}
	mu.Unlock()
	wrappedStore.setSleepState(gwID, &platformstate.GatewaySleepState{GatewayID: gwID, SleepState: platformstate.SleepStateSleeping})
	store.gateways[gwID].BuilderAccess = map[string]any{"controlUiEnabled": false}
	rec3 := invokeUI()
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), "turned off") {
		t.Fatalf("disabled /ui status=%d body=%s", rec3.Code, rec3.Body.String())
	}

	time.Sleep(50 * time.Millisecond)
	if waker.count() != 1 {
		t.Fatalf("expected exactly 1 wake call, got %d", waker.count())
	}
}
