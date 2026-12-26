package leader

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type recordedPodPatch struct {
	Path        string
	ContentType string
	RawBody     string
	CtxErr      error
}

type podLabelTestTransport struct {
	*fakeLeaseTransport
	mu           sync.Mutex
	patches      []recordedPodPatch
	failSetCount int
	patchHook    func(ctx context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error)
}

func (t *podLabelTestTransport) Request(ctx context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Method == http.MethodPatch && strings.Contains(req.Path, "/pods/") {
		t.mu.Lock()
		t.patches = append(t.patches, recordedPodPatch{
			Path:        req.Path,
			ContentType: req.Headers["Content-Type"],
			RawBody:     string(req.Body),
			CtxErr:      ctx.Err(),
		})
		hook := t.patchHook
		failSet := false
		if t.failSetCount > 0 && strings.Contains(string(req.Body), `"`+LeaderPodLabelValue+`"`) {
			t.failSetCount--
			failSet = true
		}
		t.mu.Unlock()

		if hook != nil {
			return hook(ctx, req)
		}
		if failSet {
			return &kube.HTTPResponse{Status: 500, Body: []byte(`{"reason":"InternalError","message":"transient"}`)}, nil
		}
	}
	return t.fakeLeaseTransport.Request(ctx, req)
}

func (t *podLabelTestTransport) recordedPatches() []recordedPodPatch {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]recordedPodPatch, len(t.patches))
	copy(out, t.patches)
	return out
}

type handlerRoundTripper struct {
	handler http.Handler
}

func (h handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func TestLeaderPodLabelLifecycleHTTP(t *testing.T) {
	var mu sync.Mutex
	var lease *Lease
	podLabels := map[string]string{
		LeaderPodLabelKey: "stale",
	}
	var patchHistory []recordedPodPatch

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/namespaces/octogee/pods/glm-controller-0":
			patchHistory = append(patchHistory, recordedPodPatch{
				Path:        r.URL.Path,
				ContentType: r.Header.Get("Content-Type"),
				RawBody:     string(body),
				CtxErr:      r.Context().Err(),
			})
			var patch podLabelPatch
			if err := json.Unmarshal(body, &patch); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for k, v := range patch.Metadata.Labels {
				if v == nil {
					delete(podLabels, k)
				} else {
					podLabels[k] = *v
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/apis/coordination.k8s.io/v1/namespaces/octogee/leases/glm-controller-leader":
			if lease == nil {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"reason":"NotFound"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(lease)
		case r.Method == http.MethodPost && r.URL.Path == "/apis/coordination.k8s.io/v1/namespaces/octogee/leases":
			var incoming Lease
			_ = json.Unmarshal(body, &incoming)
			incoming.Metadata.ResourceVersion = "1"
			lease = &incoming
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(incoming)
		case r.Method == http.MethodPut && r.URL.Path == "/apis/coordination.k8s.io/v1/namespaces/octogee/leases/glm-controller-leader":
			var incoming Lease
			_ = json.Unmarshal(body, &incoming)
			if lease == nil || (incoming.Metadata.ResourceVersion != "" && incoming.Metadata.ResourceVersion != lease.Metadata.ResourceVersion) {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
				return
			}
			incoming.Metadata.ResourceVersion = lease.Metadata.ResourceVersion + "1"
			lease = &incoming
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(incoming)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	rt, err := kube.NewRoundTripperTransport("https://kubernetes.default.svc", "test-token", handlerRoundTripper{handler: handler}, nil)
	if err != nil {
		t.Fatalf("build round-tripper transport: %v", err)
	}
	client := kube.NewClient("octogee", rt)

	started := make(chan struct{}, 2)
	stopped := make(chan struct{}, 2)
	var labelAtStart string

	elector := NewElector(ElectorDeps{
		Client:               client,
		Namespace:            "octogee",
		LeaseName:            DefaultLeaseName,
		Identity:             "glm-controller-0",
		LeaseDurationSeconds: 15,
		RenewDeadlineSeconds: 10,
		RetryPeriod:          20 * time.Millisecond,
		OnStartedLeading: func(context.Context) {
			mu.Lock()
			labelAtStart = podLabels[LeaderPodLabelKey]
			mu.Unlock()
			started <- struct{}{}
		},
		OnStoppedLeading: func() {
			stopped <- struct{}{}
		},
	})

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer func() {
		cancelRun()
		_ = elector.Stop(context.Background())
	}()
	elector.Start(runCtx)

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for leadership acquisition")
	}

	if labelAtStart != LeaderPodLabelValue {
		t.Fatalf("expected leader pod label %q before OnStartedLeading, got %q", LeaderPodLabelValue, labelAtStart)
	}

	// Context shutdown must still clear the label using context.WithoutCancel.
	cancelRun()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for step-down on context cancel")
	}
	if err := elector.Stop(context.Background()); err != nil {
		t.Fatalf("stop failed: %v", err)
	}

	mu.Lock()
	finalVal, stillPresent := podLabels[LeaderPodLabelKey]
	history := append([]recordedPodPatch(nil), patchHistory...)
	mu.Unlock()

	if stillPresent {
		t.Fatalf("expected leader pod label cleared on shutdown, still present: %q", finalVal)
	}
	if len(history) != 3 {
		t.Fatalf("expected 3 pod patches (startup clear, acquire set, shutdown clear), got %d: %+v", len(history), history)
	}
	wantBodies := []string{
		`{"metadata":{"labels":{"octogee.ai/leader":null}}}`,
		`{"metadata":{"labels":{"octogee.ai/leader":"true"}}}`,
		`{"metadata":{"labels":{"octogee.ai/leader":null}}}`,
	}
	for i, want := range wantBodies {
		if history[i].ContentType != "application/merge-patch+json" {
			t.Errorf("patch[%d] content-type = %q, want application/merge-patch+json", i, history[i].ContentType)
		}
		if history[i].RawBody != want {
			t.Errorf("patch[%d] body = %s, want %s", i, history[i].RawBody, want)
		}
	}
}

func TestLeaderPodLabelRetryAfterTransientFailureAndStepDown(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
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

	tr := &podLabelTestTransport{
		fakeLeaseTransport: &fakeLeaseTransport{},
		failSetCount:       1,
	}
	client := kube.NewClient("octogee", tr)

	var logsMu sync.Mutex
	var logs []string
	started := make(chan struct{}, 2)
	stopped := make(chan struct{}, 2)

	elector := NewElector(ElectorDeps{
		Client:               client,
		Namespace:            "octogee",
		LeaseName:            DefaultLeaseName,
		Identity:             "controller-identity",
		PodName:              "glm-controller-pod-1",
		LeaseDurationSeconds: 15,
		RenewDeadlineSeconds: 10,
		RetryPeriod:          2 * time.Second,
		Now:                  getNow,
		Log: func(msg string) {
			logsMu.Lock()
			logs = append(logs, msg)
			logsMu.Unlock()
		},
		OnStartedLeading: func(context.Context) { started <- struct{}{} },
		OnStoppedLeading: func() { stopped <- struct{}{} },
	})

	// Initial acquire: pod label patch fails transiently, but leadership still starts.
	elector.RunOnce(context.Background())
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("expected leadership to start despite transient pod label patch failure")
	}
	if !elector.Status().IsLeader {
		t.Fatal("expected IsLeader=true despite transient pod label failure")
	}
	tr.fakeLeaseTransport.mu.Lock()
	valAfterFirst := tr.podLabels["/api/v1/namespaces/octogee/pods/glm-controller-pod-1"][LeaderPodLabelKey]
	tr.fakeLeaseTransport.mu.Unlock()
	if valAfterFirst != "" {
		t.Fatalf("expected label unset after failed initial patch, got %q", valAfterFirst)
	}

	// Next renew tick retries the pod label patch and succeeds.
	advance(2 * time.Second)
	elector.RunOnce(context.Background())
	tr.fakeLeaseTransport.mu.Lock()
	valAfterRetry := tr.podLabels["/api/v1/namespaces/octogee/pods/glm-controller-pod-1"][LeaderPodLabelKey]
	tr.fakeLeaseTransport.mu.Unlock()
	if valAfterRetry != LeaderPodLabelValue {
		t.Fatalf("expected label %q after renew retry, got %q", LeaderPodLabelValue, valAfterRetry)
	}

	// Subsequent renew tick does NOT re-patch once labeled.
	advance(2 * time.Second)
	elector.RunOnce(context.Background())
	patches := tr.recordedPatches()
	if len(patches) != 2 {
		t.Fatalf("expected exactly 2 set patches (1 failed + 1 retry), got %d: %+v", len(patches), patches)
	}

	// Losing the lease steps down and clears the label.
	tr.fakeLeaseTransport.mu.Lock()
	tr.lease.Spec.HolderIdentity = "glm-controller-pod-2"
	tr.lease.Metadata.ResourceVersion = "99"
	tr.fakeLeaseTransport.mu.Unlock()

	advance(2 * time.Second)
	elector.RunOnce(context.Background())
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("expected step down when lease taken over")
	}

	tr.fakeLeaseTransport.mu.Lock()
	valAfterStepDown, existsAfterStepDown := tr.podLabels["/api/v1/namespaces/octogee/pods/glm-controller-pod-1"][LeaderPodLabelKey]
	tr.fakeLeaseTransport.mu.Unlock()
	if existsAfterStepDown {
		t.Fatalf("expected leader pod label cleared on step-down, still %q", valAfterStepDown)
	}

	patches = tr.recordedPatches()
	if len(patches) != 3 {
		t.Fatalf("expected 3 total pod patches, got %d: %+v", len(patches), patches)
	}
	if patches[0].Path != "/api/v1/namespaces/octogee/pods/glm-controller-pod-1" {
		t.Errorf("expected explicit PodName path, got %q", patches[0].Path)
	}
	if patches[2].RawBody != `{"metadata":{"labels":{"octogee.ai/leader":null}}}` {
		t.Errorf("expected clear patch on step-down, got %s", patches[2].RawBody)
	}

	logsMu.Lock()
	loggedWarning := false
	for _, line := range logs {
		if strings.Contains(line, "failed to set leader pod label") {
			loggedWarning = true
			break
		}
	}
	logsMu.Unlock()
	if !loggedWarning {
		t.Fatalf("expected warning log for transient pod label patch failure, got %v", logs)
	}
}

func TestLeaderPodLabelSkippedWhenUnconfiguredOrInvalid(t *testing.T) {
	t.Run("nil client", func(t *testing.T) {
		elector := NewElector(ElectorDeps{
			Client:    nil,
			Namespace: "octogee",
			Identity:  "glm-controller-0",
		})
		if elector.podObjectPath != "" {
			t.Fatalf("expected pod labeling disabled with nil client, got path %q", elector.podObjectPath)
		}
		elector.RunOnce(context.Background())
		elector.clearLeaderPodLabel(context.Background())
		if err := elector.Stop(context.Background()); err != nil {
			t.Fatalf("stop with nil client failed: %v", err)
		}
	})

	for _, tc := range []struct {
		name      string
		namespace string
		identity  string
		podName   string
	}{
		{name: "empty namespace", namespace: "", identity: "glm-controller-0"},
		{name: "invalid uppercase identity", namespace: "octogee", identity: "MacBook-Pro.local-abcd"},
		{name: "invalid slash podName", namespace: "octogee", identity: "glm-controller-0", podName: "../bad"},
		{name: "invalid underscore podName", namespace: "octogee", identity: "glm-controller-0", podName: "pod_0"},
		{name: "empty identity and podName", namespace: "octogee", identity: "", podName: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &podLabelTestTransport{fakeLeaseTransport: &fakeLeaseTransport{}}
			elector := NewElector(ElectorDeps{
				Client:    kube.NewClient("octogee", tr),
				Namespace: tc.namespace,
				Identity:  tc.identity,
				PodName:   tc.podName,
			})
			elector.RunOnce(context.Background())
			if err := elector.Stop(context.Background()); err != nil {
				t.Fatalf("stop failed: %v", err)
			}
			if got := tr.recordedPatches(); len(got) != 0 {
				t.Fatalf("expected 0 pod label patches for %s, got %+v", tc.name, got)
			}
		})
	}
}

func TestLeaderPodLabelClearUsesWithoutCancelAndBoundedTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := &podLabelTestTransport{
			fakeLeaseTransport: &fakeLeaseTransport{},
		}
		tr.patchHook = func(ctx context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
			if strings.Contains(string(req.Body), `:null`) {
				// Simulate an unresponsive apiserver on shutdown clear.
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &kube.HTTPResponse{Status: 200, Body: []byte(`{}`)}, nil
		}

		elector := NewElector(ElectorDeps{
			Client:               kube.NewClient("octogee", tr),
			Namespace:            "octogee",
			LeaseName:            DefaultLeaseName,
			Identity:             "glm-controller-0",
			LeaseDurationSeconds: 15,
			RenewDeadlineSeconds: 10,
			RetryPeriod:          2 * time.Second,
		})

		// Acquire without Start so the first clear happens on canceled-context shutdown.
		elector.RunOnce(t.Context())
		if !elector.Status().IsLeader {
			t.Fatal("expected leadership")
		}

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		start := time.Now()
		elector.tickMu.Lock()
		elector.stepDown(canceledCtx, "controller context closed")
		elector.tickMu.Unlock()
		elapsed := time.Since(start)

		if elapsed < podLabelPatchTimeout {
			t.Fatalf("expected clear patch to ignore canceled parent and wait bounded timeout (%v), elapsed=%v", podLabelPatchTimeout, elapsed)
		}
		patches := tr.recordedPatches()
		if len(patches) != 2 {
			t.Fatalf("expected 2 patches (acquire set + shutdown clear), got %d", len(patches))
		}
		if patches[1].CtxErr != nil {
			t.Fatalf("expected shutdown clear request to start with non-canceled context, got %v", patches[1].CtxErr)
		}
	})
}
