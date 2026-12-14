package rollroster

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeFakeJWT(uid string) string {
	payload, _ := json.Marshal(map[string]string{"user_id": uid})
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestRollRosterFailClosedAndQuiescing(t *testing.T) {
	var deliverDocs func([]RosterEntry)
	var deliverErr func(error)
	reconnects := 0

	store := NewStore(StoreOptions{
		Subscribe: func(onDocs func([]RosterEntry), onError func(error)) func() {
			deliverDocs = onDocs
			deliverErr = onError
			return func() {}
		},
		ScheduleReconnect: func(attempt int, retry func()) {
			reconnects++
		},
	})
	defer store.Stop()

	handler := HTTPMiddleware(GateOptions{
		Store:          store,
		GatewayID:      "gw-1",
		SelfRevisionID: "gw-1",
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/g/gw-1/workspace/git", nil)
	req.Header.Set("Authorization", "Bearer "+makeFakeJWT("u1"))
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("expected 503 while roster loading, got %d", rec.Code)
	}

	deliverDocs([]RosterEntry{
		{UID: "u1", State: StateServing, Epoch: 1},
		{UID: "u2", State: StateQuiescing, Epoch: 2},
	})

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for serving user, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req2 := httptest.NewRequest("GET", "/api/g/gw-1/workspace/git", nil)
	req2.Header.Set("Authorization", "Bearer "+makeFakeJWT("u2"))
	handler.ServeHTTP(rec, req2)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), WorkspaceMovingCode) {
		t.Fatalf("expected 503 workspace-moving for quiescing user, got %d body=%s", rec.Code, rec.Body.String())
	}

	deliverErr(errors.New("poll failed"))
	if store.Loaded() || reconnects != 1 {
		t.Fatalf("expected store detached and reconnect scheduled, loaded=%v reconnects=%d", store.Loaded(), reconnects)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected fail-closed 503 after error, got %d", rec.Code)
	}
}

type fakeFleetBroker struct {
	t            *testing.T
	roster       atomic.Value
	rosterHits   atomic.Int32
	watchOpens   atomic.Int32
	streamsEnded atomic.Int32
	frames       chan string
	initial      string
	closeStream  chan struct{}
}

func newFakeFleetBroker(t *testing.T, assignments string) (*fakeFleetBroker, BrokerOptions) {
	t.Helper()
	b := &fakeFleetBroker{t: t, frames: make(chan string, 8), closeStream: make(chan struct{}, 1)}
	b.roster.Store(assignments)
	srv := httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	credential := dir + "/gateway-credential"
	if err := os.WriteFile(credential, []byte("gateway-credential-fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": credential, "OCTOGEE_API_SA_TOKEN_PATH": dir + "/api-token"}
	return b, BrokerOptions{
		BrokerURL:  strings.Replace(srv.URL, "127.0.0.1", "localhost", 1),
		GatewayID:  "gw-1",
		RevisionID: "gw-1",
		Getenv:     func(k string) string { return env[k] },
	}
}

func (b *fakeFleetBroker) serve(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil || body["gatewayId"] != "gw-1" || body["revisionId"] != "gw-1" {
		b.t.Errorf("unexpected broker call %s %s %v", r.Method, r.URL.Path, body)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch r.URL.Path {
	case "/internal/fleet/assignment-roster":
		b.rosterHits.Add(1)
		_, _ = io.WriteString(w, `{"assignments":`+b.roster.Load().(string)+`}`)
	case "/internal/fleet/assignment-watch":
		if r.Header.Get("x-octogee-gateway-credential-token") != "gateway-credential-fixture" {
			b.t.Errorf("assignment watch without gateway credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		b.watchOpens.Add(1)
		defer b.streamsEnded.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, b.initial)
		w.(http.Flusher).Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-b.closeStream:
				return
			case frame := <-b.frames:
				_, _ = io.WriteString(w, frame)
				w.(http.Flusher).Flush()
			}
		}
	default:
		b.t.Errorf("unexpected broker path %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func waitFor(t *testing.T, within time.Duration, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !cond() {
		if time.Since(start) > within {
			t.Fatalf("condition not met within %s", within)
		}
		time.Sleep(2 * time.Millisecond)
	}
	return time.Since(start)
}

func TestBrokerSubscriptionReadsRosterOnlyWhenTheWatchSignalsAChange(t *testing.T) {
	broker, opts := newFakeFleetBroker(t, `[{"uid":"u1","state":"serving","epoch":1}]`)
	store := NewStore(StoreOptions{Subscribe: CreateBrokerSubscription(opts)})
	defer store.Stop()

	waitFor(t, time.Second, store.Loaded)
	time.Sleep(1500 * time.Millisecond)
	broker.frames <- ": keepalive\n\n"
	time.Sleep(50 * time.Millisecond)
	if hits := broker.rosterHits.Load(); hits != 1 {
		t.Fatalf("idle roster reads = %d, want only the initial read", hits)
	}

	broker.roster.Store(`[{"uid":"u1","state":"quiescing","epoch":2}]`)
	broker.frames <- "data: changed\n\n"
	waitFor(t, time.Second, func() bool {
		e, ok := store.Get("u1")
		return ok && e.State == StateQuiescing && e.Epoch == 2
	})
	if hits, opens := broker.rosterHits.Load(), broker.watchOpens.Load(); hits != 2 || opens != 1 {
		t.Fatalf("roster reads = %d, watch opens = %d, want 2 and 1", hits, opens)
	}
}

func TestBrokerSubscriptionReadsOnceWhenTheWatchOpensWithAChangeFrame(t *testing.T) {
	broker, opts := newFakeFleetBroker(t, `[{"uid":"u1","state":"serving","epoch":1}]`)
	broker.initial = "data: changed\n\n"
	store := NewStore(StoreOptions{Subscribe: CreateBrokerSubscription(opts)})
	defer store.Stop()
	waitFor(t, time.Second, func() bool { return broker.rosterHits.Load() == 2 })
	time.Sleep(1200 * time.Millisecond)
	if hits := broker.rosterHits.Load(); hits != 2 || !store.Loaded() {
		t.Fatalf("roster reads = %d, loaded = %v, want 2 reads and loaded", hits, store.Loaded())
	}
}

func TestBrokerSubscriptionLoadsWithoutAChangeFrame(t *testing.T) {
	broker, opts := newFakeFleetBroker(t, `[{"uid":"u1","state":"quiescing","epoch":1}]`)
	store := NewStore(StoreOptions{Subscribe: CreateBrokerSubscription(opts)})
	defer store.Stop()
	broker.frames <- ": keepalive\n\n"
	waitFor(t, time.Second, func() bool {
		e, ok := store.Get("u1")
		return store.Loaded() && ok && e.State == StateQuiescing
	})
}

func TestBrokerSubscriptionSeesAChangeMadeBetweenStreams(t *testing.T) {
	broker, opts := newFakeFleetBroker(t, `[{"uid":"u1","state":"serving","epoch":1}]`)
	opts.ReconnectDelay = 200 * time.Millisecond
	store := NewStore(StoreOptions{Subscribe: CreateBrokerSubscription(opts)})
	defer store.Stop()
	waitFor(t, time.Second, store.Loaded)

	broker.closeStream <- struct{}{}
	waitFor(t, time.Second, func() bool { return broker.streamsEnded.Load() == 1 })
	broker.roster.Store(`[{"uid":"u1","state":"migrating","epoch":3}]`)
	waitFor(t, time.Second, func() bool {
		e, ok := store.Get("u1")
		return ok && e.State == StateMigrating && e.Epoch == 3
	})
	if !store.Loaded() || broker.watchOpens.Load() != 2 {
		t.Fatalf("loaded = %v, watch opens = %d, want loaded after one resubscribe", store.Loaded(), broker.watchOpens.Load())
	}
}

func TestBrokerSubscriptionRereadsAfterEachServerClose(t *testing.T) {
	broker, opts := newFakeFleetBroker(t, `[{"uid":"u1","state":"serving","epoch":1}]`)
	opts.ReconnectDelay = 10 * time.Millisecond
	store := NewStore(StoreOptions{Subscribe: CreateBrokerSubscription(opts)})
	defer store.Stop()
	waitFor(t, time.Second, store.Loaded)
	for i := int32(2); i <= 3; i++ {
		broker.closeStream <- struct{}{}
		waitFor(t, time.Second, func() bool { return broker.watchOpens.Load() == i && broker.rosterHits.Load() == i })
	}
	if !store.Loaded() {
		t.Fatal("roster detached across server-side closes")
	}
}

func TestBrokerSubscriptionDetachesWhenTheWatchGoesSilent(t *testing.T) {
	_, opts := newFakeFleetBroker(t, `[{"uid":"u1","state":"serving","epoch":1}]`)
	opts.IdleTimeout = 100 * time.Millisecond
	errs := make(chan error, 4)
	store := NewStore(StoreOptions{
		Subscribe:         CreateBrokerSubscription(opts),
		ScheduleReconnect: func(int, func()) {},
		Log:               func(msg string) { errs <- errors.New(msg) },
	})
	defer store.Stop()
	waitFor(t, time.Second, store.Loaded)
	select {
	case err := <-errs:
		if !strings.Contains(err.Error(), "silent") || store.Loaded() {
			t.Fatalf("loaded = %v after %v, want detached on a silent watch", store.Loaded(), err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("silent watch was not detected")
	}
}

func TestBrokerSubscriptionDetachesWhenTheWatchIsRefused(t *testing.T) {
	_, opts := newFakeFleetBroker(t, `[]`)
	opts.Getenv = func(string) string { return "" }
	errs := make(chan string, 4)
	store := NewStore(StoreOptions{
		Subscribe:         CreateBrokerSubscription(opts),
		ScheduleReconnect: func(int, func()) {},
		Log:               func(msg string) { errs <- msg },
	})
	defer store.Stop()
	select {
	case <-errs:
		if store.Loaded() {
			t.Fatal("roster loaded without a watch")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing gateway credential was not reported")
	}
}

func TestMMRosterVerdictForBrokerRoster(t *testing.T) {
	_, opts := newFakeFleetBroker(t, `[{"uid":"u1","state":"serving","epoch":1},{"uid":"u2","state":"migrating","epoch":3}]`)
	store := NewStore(StoreOptions{Subscribe: CreateBrokerSubscription(opts)})
	defer store.Stop()
	waitFor(t, 2*time.Second, store.Loaded)

	gate := NewUpgradeGate(GateOptions{
		Store:          store,
		GatewayID:      "gw-1",
		SelfRevisionID: "gw-1",
	})
	v, err := MMRosterVerdictFor(context.Background(), gate, "mm-u2", func(ctx context.Context, mmID string) (string, bool, error) {
		return "u2", true, nil
	})
	if err != nil || v.Allow || v.Reason != "customer-quiescing" {
		t.Fatalf("expected refusal for migrating user, got v=%+v err=%v", v, err)
	}
	v, err = MMRosterVerdictFor(context.Background(), gate, "mm-missing", func(ctx context.Context, mmID string) (string, bool, error) {
		return "", false, nil
	})
	if err != nil || v.Allow || v.Reason != "identity-unmapped" {
		t.Fatalf("expected identity-unmapped refusal, got v=%+v err=%v", v, err)
	}
}
