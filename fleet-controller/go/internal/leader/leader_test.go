package leader

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type fakeLeaseTransport struct {
	mu            sync.Mutex
	lease         *Lease
	forceConflict bool
	forceError    error
	requests      []string
	podLabels     map[string]map[string]string
}

func (t *fakeLeaseTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.requests = append(t.requests, req.Method+" "+req.Path)
	if t.forceError != nil {
		return nil, t.forceError
	}
	if req.Method == http.MethodPatch && strings.Contains(req.Path, "/pods/") {
		var patch podLabelPatch
		if err := json.Unmarshal(req.Body, &patch); err != nil {
			return &kube.HTTPResponse{Status: 400}, nil
		}
		if t.podLabels == nil {
			t.podLabels = map[string]map[string]string{}
		}
		labels := t.podLabels[req.Path]
		if labels == nil {
			labels = map[string]string{}
			t.podLabels[req.Path] = labels
		}
		for k, v := range patch.Metadata.Labels {
			if v == nil {
				delete(labels, k)
			} else {
				labels[k] = *v
			}
		}
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{}`)}, nil
	}
	switch req.Method {
	case http.MethodGet:
		if t.lease == nil {
			return &kube.HTTPResponse{Status: 404, Body: []byte(`{"reason":"NotFound"}`)}, nil
		}
		raw, _ := json.Marshal(t.lease)
		return &kube.HTTPResponse{Status: 200, Body: raw}, nil
	case http.MethodPost:
		if t.lease != nil || t.forceConflict {
			return &kube.HTTPResponse{Status: 409, Body: []byte(`{"reason":"AlreadyExists"}`)}, nil
		}
		var incoming Lease
		if err := json.Unmarshal(req.Body, &incoming); err != nil {
			return &kube.HTTPResponse{Status: 400}, nil
		}
		incoming.Metadata.ResourceVersion = "1"
		t.lease = &incoming
		raw, _ := json.Marshal(incoming)
		return &kube.HTTPResponse{Status: 201, Body: raw}, nil
	case http.MethodPut:
		if t.lease == nil {
			return &kube.HTTPResponse{Status: 404, Body: []byte(`{"reason":"NotFound"}`)}, nil
		}
		if t.forceConflict {
			return &kube.HTTPResponse{Status: 409, Body: []byte(`{"reason":"Conflict"}`)}, nil
		}
		var incoming Lease
		if err := json.Unmarshal(req.Body, &incoming); err != nil {
			return &kube.HTTPResponse{Status: 400}, nil
		}
		if incoming.Metadata.ResourceVersion != "" && incoming.Metadata.ResourceVersion != t.lease.Metadata.ResourceVersion {
			return &kube.HTTPResponse{Status: 409, Body: []byte(`{"reason":"Conflict"}`)}, nil
		}
		incoming.Metadata.ResourceVersion = t.lease.Metadata.ResourceVersion + "1"
		t.lease = &incoming
		raw, _ := json.Marshal(incoming)
		return &kube.HTTPResponse{Status: 200, Body: raw}, nil
	default:
		return &kube.HTTPResponse{Status: 405}, nil
	}
}

func TestConfigFromEnv(t *testing.T) {
	cfg := ConfigFromEnv(map[string]string{
		"LEADER_ELECTION_ENABLED":                "true",
		"POD_NAME":                               "controller-pod-a",
		"LEADER_ELECTION_LEASE_NAME":             "custom-lease",
		"LEADER_ELECTION_LEASE_DURATION_SECONDS": "30",
		"LEADER_ELECTION_RENEW_DEADLINE_SECONDS": "20",
		"LEADER_ELECTION_RETRY_PERIOD_MS":        "500",
	}, "octogee")

	if !cfg.Enabled || cfg.Namespace != "octogee" || cfg.LeaseName != "custom-lease" || cfg.Identity != "controller-pod-a" || cfg.PodName != "controller-pod-a" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.LeaseDurationSeconds != 30 || cfg.RenewDeadlineSeconds != 20 || cfg.RetryPeriod != 500*time.Millisecond {
		t.Fatalf("unexpected timings: %+v", cfg)
	}

	disabled := ConfigFromEnv(map[string]string{"LEADER_ELECTION_ENABLED": "false"}, "octogee")
	if disabled.Enabled || disabled.LeaseName != DefaultLeaseName || disabled.Identity == "" || disabled.PodName != "" {
		t.Fatalf("unexpected disabled config: %+v", disabled)
	}

	defaults := ConfigFromEnv(map[string]string{"POD_NAME": "glm-controller-abc"}, "octogee")
	if !defaults.Enabled || defaults.LeaseName != DefaultLeaseName || defaults.Identity != "glm-controller-abc" ||
		defaults.LeaseDurationSeconds != 15 || defaults.RenewDeadlineSeconds != 10 || defaults.RetryPeriod != 2*time.Second {
		t.Fatalf("unexpected HA defaults: %+v", defaults)
	}
}

func TestElectorAcquireRenewTakeoverAndStop(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		defer nowMu.Unlock()
		now = now.Add(d)
	}

	transport := &fakeLeaseTransport{}
	client := kube.NewClient("octogee", transport)

	started := make(chan context.Context, 2)
	stopped := make(chan struct{}, 2)

	elector := NewElector(ElectorDeps{
		Client:               client,
		Namespace:            "octogee",
		LeaseName:            "glm-controller-leader",
		Identity:             "pod-a",
		LeaseDurationSeconds: 15,
		RenewDeadlineSeconds: 10,
		RetryPeriod:          20 * time.Millisecond,
		Now:                  getNow,
		OnStartedLeading: func(ctx context.Context) {
			started <- ctx
		},
		OnStoppedLeading: func() {
			stopped <- struct{}{}
		},
	})

	elector.RunOnce(context.Background())

	var leaderCtx context.Context
	select {
	case leaderCtx = <-started:
	case <-time.After(time.Second):
		t.Fatal("expected pod-a to acquire lease")
	}

	status := elector.Status()
	if !status.IsLeader || status.HolderIdentity != "pod-a" || status.Transitions != 0 {
		t.Fatalf("unexpected leader status: %+v", status)
	}

	advance(3 * time.Second)
	elector.RunOnce(context.Background())
	if !elector.Status().IsLeader {
		t.Fatal("expected pod-a to stay leader after renew")
	}

	transport.mu.Lock()
	transport.lease.Spec.HolderIdentity = "pod-b"
	transport.lease.Metadata.ResourceVersion = "99"
	transport.mu.Unlock()

	advance(2 * time.Second)
	elector.RunOnce(context.Background())

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("expected step down when pod-b took lease")
	}
	select {
	case <-leaderCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected leader context cancellation on step down")
	}
	if elector.Status().IsLeader || elector.Status().HolderIdentity != "pod-b" {
		t.Fatalf("unexpected standby status: %+v", elector.Status())
	}

	advance(20 * time.Second)
	elector.RunOnce(context.Background())
	select {
	case leaderCtx = <-started:
	case <-time.After(time.Second):
		t.Fatal("expected pod-a to re-acquire expired lease")
	}
	if elector.Status().Transitions != 1 {
		t.Fatalf("expected transitions=1 on takeover, got %+v", elector.Status())
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	elector.Start(context.Background())
	if err := elector.Stop(stopCtx); err != nil {
		t.Fatalf("stop failed: %v", err)
	}

	transport.mu.Lock()
	releasedHolder := transport.lease.Spec.HolderIdentity
	transport.mu.Unlock()
	if releasedHolder != "" {
		t.Fatalf("expected Stop to clear holderIdentity, got %q", releasedHolder)
	}
}

func TestElectorDeadlineStepDown(t *testing.T) {
	var nowUnix atomic.Int64
	nowUnix.Store(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Unix())

	transport := &fakeLeaseTransport{}
	client := kube.NewClient("octogee", transport)
	stopped := make(chan struct{}, 1)

	elector := NewElector(ElectorDeps{
		Client:               client,
		Namespace:            "octogee",
		LeaseName:            "glm-controller-leader",
		Identity:             "pod-a",
		LeaseDurationSeconds: 15,
		RenewDeadlineSeconds: 5,
		Now:                  func() time.Time { return time.Unix(nowUnix.Load(), 0).UTC() },
		OnStoppedLeading:     func() { stopped <- struct{}{} },
	})

	elector.RunOnce(context.Background())
	if !elector.Status().IsLeader {
		t.Fatal("expected leadership")
	}

	nowUnix.Add(6)
	elector.RunOnce(context.Background())

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("expected deadline step down")
	}
	if elector.Status().IsLeader {
		t.Fatal("expected IsLeader=false after deadline")
	}
}

func TestElectorTwoContendersGracefulTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &fakeLeaseTransport{}
		client := kube.NewClient("octogee", transport)
		var ctxA, ctxB context.Context
		var stopA, stopB atomic.Int32

		electorA := NewElector(ElectorDeps{
			Client:               client,
			Namespace:            "octogee",
			LeaseName:            DefaultLeaseName,
			Identity:             "pod-a",
			LeaseDurationSeconds: 15,
			RenewDeadlineSeconds: 10,
			RetryPeriod:          2 * time.Second,
			OnStartedLeading:     func(ctx context.Context) { ctxA = ctx },
			OnStoppedLeading:     func() { stopA.Add(1) },
		})
		electorB := NewElector(ElectorDeps{
			Client:               client,
			Namespace:            "octogee",
			LeaseName:            DefaultLeaseName,
			Identity:             "pod-b",
			LeaseDurationSeconds: 15,
			RenewDeadlineSeconds: 10,
			RetryPeriod:          2 * time.Second,
			OnStartedLeading:     func(ctx context.Context) { ctxB = ctx },
			OnStoppedLeading:     func() { stopB.Add(1) },
		})

		electorA.Start(t.Context())
		synctest.Wait()
		if !electorA.Status().IsLeader || electorA.Status().HolderIdentity != "pod-a" || ctxA == nil || ctxA.Err() != nil {
			t.Fatalf("expected pod-a to lead: %+v", electorA.Status())
		}

		electorB.Start(t.Context())
		synctest.Wait()
		if electorB.Status().IsLeader || electorB.Status().HolderIdentity != "pod-a" || ctxB != nil {
			t.Fatalf("expected pod-b to stand by: %+v", electorB.Status())
		}

		if err := electorA.Stop(t.Context()); err != nil {
			t.Fatalf("stop pod-a failed: %v", err)
		}
		if electorA.Status().IsLeader || ctxA.Err() == nil || stopA.Load() != 1 {
			t.Fatalf("expected pod-a step down on stop: status=%+v stops=%d", electorA.Status(), stopA.Load())
		}

		time.Sleep(2 * time.Second)
		synctest.Wait()
		if !electorB.Status().IsLeader || electorB.Status().HolderIdentity != "pod-b" || ctxB == nil || ctxB.Err() != nil {
			t.Fatalf("expected pod-b takeover after release: %+v", electorB.Status())
		}

		if err := electorB.Stop(t.Context()); err != nil {
			t.Fatalf("stop pod-b failed: %v", err)
		}
		if electorB.Status().IsLeader || ctxB.Err() == nil || stopB.Load() != 1 {
			t.Fatalf("expected pod-b step down on stop: status=%+v stops=%d", electorB.Status(), stopB.Load())
		}
	})
}

func TestElectorTransientFailureRecoveryAndStalledRenew(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		defer nowMu.Unlock()
		now = now.Add(d)
	}

	transport := &fakeLeaseTransport{}
	client := kube.NewClient("octogee", transport)
	started := make(chan struct{}, 4)
	stopped := make(chan struct{}, 4)

	elector := NewElector(ElectorDeps{
		Client:               client,
		Namespace:            "octogee",
		LeaseName:            DefaultLeaseName,
		Identity:             "pod-a",
		LeaseDurationSeconds: 15,
		RenewDeadlineSeconds: 10,
		RetryPeriod:          2 * time.Second,
		Now:                  getNow,
		OnStartedLeading:     func(context.Context) { started <- struct{}{} },
		OnStoppedLeading:     func() { stopped <- struct{}{} },
	})

	elector.RunOnce(context.Background())
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("expected initial OnStartedLeading")
	}
	if !elector.Status().IsLeader {
		t.Fatalf("expected initial leadership: status=%+v", elector.Status())
	}

	transport.mu.Lock()
	transport.forceError = errors.New("apiserver unavailable")
	transport.mu.Unlock()
	for range 4 {
		advance(2 * time.Second)
		elector.RunOnce(context.Background())
		if !elector.Status().IsLeader {
			t.Fatalf("unexpected step down before renewDeadlineSeconds: %+v", elector.Status())
		}
	}

	advance(2 * time.Second)
	elector.RunOnce(context.Background())
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("expected OnStoppedLeading at renewDeadlineSeconds")
	}
	if elector.Status().IsLeader {
		t.Fatalf("expected step down at renewDeadlineSeconds: status=%+v", elector.Status())
	}

	transport.mu.Lock()
	transport.forceError = nil
	transport.mu.Unlock()
	advance(2 * time.Second)
	elector.RunOnce(context.Background())
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("expected OnStartedLeading after recovery")
	}
	if !elector.Status().IsLeader {
		t.Fatalf("expected re-acquisition after recovery: status=%+v", elector.Status())
	}

	synctest.Test(t, func(t *testing.T) {
		paused := &pausedLeaseTransport{
			fakeLeaseTransport: &fakeLeaseTransport{},
			method:             http.MethodPut,
			resume:             make(chan struct{}),
		}
		var starts, stops atomic.Int32
		stalledElector := NewElector(ElectorDeps{
			Client:               kube.NewClient("octogee", paused),
			Namespace:            "octogee",
			LeaseName:            DefaultLeaseName,
			Identity:             "pod-a",
			LeaseDurationSeconds: 15,
			RenewDeadlineSeconds: 10,
			RetryPeriod:          2 * time.Second,
			OnStartedLeading:     func(context.Context) { starts.Add(1) },
			OnStoppedLeading:     func() { stops.Add(1) },
		})
		defer func() {
			_ = stalledElector.Stop(t.Context())
		}()

		stalledElector.Start(t.Context())
		synctest.Wait()
		if !stalledElector.Status().IsLeader || starts.Load() != 1 {
			t.Fatalf("expected initial leadership: %+v starts=%d", stalledElector.Status(), starts.Load())
		}

		time.Sleep(11 * time.Second)
		synctest.Wait()
		close(paused.resume)
		synctest.Wait()
		if stalledElector.Status().IsLeader || stops.Load() != 1 || starts.Load() != 1 {
			t.Fatalf("stalled renew PUT must step down and not re-enter leadership: %+v starts=%d stops=%d", stalledElector.Status(), starts.Load(), stops.Load())
		}
	})
}
