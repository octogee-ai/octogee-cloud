package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/leader"
)

type mockKubeTransport struct {
	mu    sync.Mutex
	lease *leader.Lease
}

func (m *mockKubeTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.Contains(req.Path, "/leases") {
		switch req.Method {
		case http.MethodGet:
			if m.lease == nil {
				return &kube.HTTPResponse{Status: 404, Body: []byte(`{"reason":"NotFound"}`)}, nil
			}
			raw, _ := json.Marshal(m.lease)
			return &kube.HTTPResponse{Status: 200, Body: raw}, nil
		case http.MethodPost:
			var l leader.Lease
			_ = json.Unmarshal(req.Body, &l)
			l.Metadata.ResourceVersion = "1"
			m.lease = &l
			raw, _ := json.Marshal(l)
			return &kube.HTTPResponse{Status: 201, Body: raw}, nil
		case http.MethodPut:
			var l leader.Lease
			_ = json.Unmarshal(req.Body, &l)
			l.Metadata.ResourceVersion = "2"
			m.lease = &l
			raw, _ := json.Marshal(l)
			return &kube.HTTPResponse{Status: 200, Body: raw}, nil
		}
	}
	return &kube.HTTPResponse{Status: 404, Body: []byte(`{"reason":"NotFound"}`)}, nil
}

func TestEdgeDefaultBackendHandler(t *testing.T) {
	h := EdgeDefaultBackendHandler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != 200 || rec.Body.String() != "ok\n" || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("unexpected /healthz response: %d %q %+v", rec.Code, rec.Body.String(), rec.Header())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/anything-else", nil))
	if rec.Code != 404 || rec.Body.String() != "404 not found\n" || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("unexpected 404 response: %d %q %+v", rec.Code, rec.Body.String(), rec.Header())
	}
}

func TestControllerLifecycleWithLeaderElection(t *testing.T) {
	transport := &mockKubeTransport{}
	k8sClient := kube.NewClient("octogee-ns", transport)
	store := platformstate.NewStore(platformstate.StoreOptions{Schema: "platform"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logs []string
	var logsMu sync.Mutex
	logFn := func(msg string) {
		logsMu.Lock()
		defer logsMu.Unlock()
		logs = append(logs, msg)
	}

	rt, err := Start(ctx, Options{
		Env: map[string]string{
			"NAMESPACE":                       "octogee-ns",
			"POD_NAME":                        "ctrl-pod-0",
			"LEADER_ELECTION_ENABLED":         "true",
			"LEADER_ELECTION_RETRY_PERIOD_MS": "20",
			"LEADER_ELECTION_LEASE_NAME":      "glm-controller-leader",
			"INTERNAL_SERVICE_KEY":            "test-internal-key",
			"BUILD_SHA":                       "abc1234",
		},
		Store:            store,
		K8sClient:        k8sClient,
		DisableListening: true,
		Log:              logFn,
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	becameLeader := false
	for time.Now().Before(deadline) {
		rec := httptest.NewRecorder()
		rt.Server().Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code == 200 && strings.Contains(rec.Body.String(), `"role":"leader"`) {
			becameLeader = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !becameLeader {
		t.Fatalf("controller did not acquire leader lease in time")
	}

	cancel()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()
	done := make(chan struct{})
	go func() {
		rt.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-waitCtx.Done():
		t.Fatal("timed out waiting for controller shutdown")
	}

	transport.mu.Lock()
	holderAfterStop := transport.lease.Spec.HolderIdentity
	transport.mu.Unlock()
	if holderAfterStop != "" {
		t.Fatalf("expected lease released on shutdown, got %q", holderAfterStop)
	}
}

func TestSweepExpiredRequiresSettings(t *testing.T) {
	var buf bytes.Buffer
	_, err := RunSweepExpired(context.Background(), map[string]string{}, nil, time.Now, &buf)
	if err == nil || !strings.Contains(err.Error(), "PLATFORM_DB_HOST") {
		t.Fatalf("expected PLATFORM_DB_HOST error when env is empty, got %v", err)
	}
}

func TestControllerGCEVmClientWiresWithVMClaim(t *testing.T) {
	store := platformstate.NewStore(platformstate.StoreOptions{Schema: "platform"})
	client := newControllerGCEVmClient("proj-fixture", store)
	if client.Claim == nil {
		t.Fatal("expected newControllerGCEVmClient to wire client.Claim to store.WithVMClaim")
	}
	httpCalls := 0
	client.HTTP = compute.NewComputeHTTPClient("proj-fixture", compute.StaticTokenProvider{Token: "tok"}, registryTransport(func(*http.Request) (*http.Response, error) {
		httpCalls++
		return nil, errors.New("unexpected GCE HTTP call before WithVMClaim")
	}))
	err := client.Start(t.Context(), "us-central1-a", "")
	if err == nil || !strings.Contains(err.Error(), "VM claim requires project, zone and name") {
		t.Fatalf("expected Start to route through store.WithVMClaim validation, got %v", err)
	}
	if httpCalls != 0 {
		t.Fatalf("VM mutation bypassed store.WithVMClaim and issued %d GCE HTTP request(s)", httpCalls)
	}

	dsn := strings.TrimSpace(os.Getenv("OCTOGEE_TEST_POSTGRES_DSN"))
	if dsn == "" {
		return
	}
	ctx := t.Context()
	db, err := openStoreFromEnv(ctx, map[string]string{
		"PLATFORM_STATE_POSTGRES_DSN": dsn,
		"PLATFORM_STATE_SCHEMA":       "platform",
	}, "test-vm-claim")
	if err != nil {
		t.Fatalf("openStoreFromEnv: %v", err)
	}
	defer db.Close()

	pgClient := newControllerGCEVmClient("proj-fixture", db)
	pgClient.HTTP = compute.NewComputeHTTPClient("proj-fixture", compute.StaticTokenProvider{Token: "tok"}, registryTransport(func(*http.Request) (*http.Response, error) {
		httpCalls++
		return nil, errors.New("unexpected GCE HTTP call while claim held")
	}))

	locked := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- db.WithVMClaim(ctx, "proj-fixture", "us-central1-a", "vm-serial-1", func(context.Context, *platformstate.Store) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	err = pgClient.Start(ctx, "us-central1-a", "vm-serial-1")
	close(release)
	if holdErr := <-holderDone; holdErr != nil {
		t.Fatalf("claim holder failed: %v", holdErr)
	}
	if !errors.Is(err, platformstate.ErrVMClaimed) {
		t.Fatalf("expected ErrVMClaimed for serialized stale writer, got %v", err)
	}
	if httpCalls != 0 {
		t.Fatalf("stale writer bypassed VM claim lock with %d GCE HTTP call(s)", httpCalls)
	}
}
