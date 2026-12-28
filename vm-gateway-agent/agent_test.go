package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const (
	agentTestSHA = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

var (
	agentTestDisk       = GatewayVmDiskSample{SizeBytes: 85_899_345_920, FreeBytes: 32_212_254_720}
	agentTestCheckpoint = map[string]any{
		"name":        "20260905T101500Z.tar.gz",
		"size":        2048,
		"sha256":      agentTestSHA,
		"completedAt": 5,
		"download":    map[string]any{"url": "https://storage.example/download", "method": "GET", "gcsPath": "p", "expiresAt": "e"},
	}
)

type recordedHTTPCall struct {
	URL     string
	Method  string
	Headers http.Header
	Body    string
}

type agentTestHarness struct {
	d          *VmAgentDeps
	docker     *fakeDocker
	afs        *fakeAgentFs
	logs       *logCapture
	errs       *logCapture
	callsMu    sync.Mutex
	calls      []recordedHTTPCall
	homeState  *agentHomeMockState
	routes     map[string]func(*http.Request, string) (int, any, map[string]string)
	meta       *fakeMetadata
	clock      *atomicClock
	bundleFn   func(*http.Request, string) (int, any, map[string]string)
	extraFetch func(*http.Request, string) (*http.Response, bool, error)
}

type agentHomeMockState struct {
	mu      sync.Mutex
	entries []string
	dirty   bool
	gate    bool
	marks   map[string]bool
}

func newAgentHarness(
	bundleFn func() (int, any),
	clock *atomicClock,
	routes map[string]func() (int, any),
	homeOpts *struct {
		entries []string
		dirty   bool
		gate    bool
	},
	diskUsage func(string) (GatewayVmDiskSample, error),
	regCreds string,
) *agentTestHarness {
	if clock == nil {
		clock = newAtomicClock(1_000)
	}
	docker := newFakeDocker()
	if diskUsage == nil {
		diskUsage = func(string) (GatewayVmDiskSample, error) { return agentTestDisk, nil }
	}
	afs := newFakeAgentFs(diskUsage)
	logs := &logCapture{}
	errs := &logCapture{}
	homeState := &agentHomeMockState{
		entries: []string{"README.md"},
		marks:   map[string]bool{},
	}
	if homeOpts != nil {
		if homeOpts.entries != nil {
			homeState.entries = append([]string{}, homeOpts.entries...)
		}
		homeState.dirty = homeOpts.dirty
		homeState.gate = homeOpts.gate
	}

	h := &agentTestHarness{
		docker:    docker,
		afs:       afs,
		logs:      logs,
		errs:      errs,
		homeState: homeState,
		clock:     clock,
		routes:    map[string]func(*http.Request, string) (int, any, map[string]string){},
	}
	h.bundleFn = func(_ *http.Request, _ string) (int, any, map[string]string) {
		st, body := bundleFn()
		return st, body, nil
	}

	h.routes["/internal/fleet/computer-home/download-url"] = func(_ *http.Request, _ string) (int, any, map[string]string) {
		return 404, map[string]any{"error": "no_checkpoint"}, nil
	}
	h.routes["/internal/fleet/computer-home/checkpoint-url"] = func(_ *http.Request, _ string) (int, any, map[string]string) {
		return 200, map[string]any{
			"name": "20260905T101500Z.tar.gz",
			"upload": map[string]any{
				"url": "https://storage.example/upload", "method": "PUT", "gcsPath": "p", "expiresAt": "e",
			},
		}, nil
	}
	h.routes["/internal/fleet/computer-home/commit"] = func(_ *http.Request, _ string) (int, any, map[string]string) {
		return 200, map[string]any{
			"name": "20260905T101500Z.tar.gz", "size": 2048, "sha256": agentTestSHA, "completedAt": clock.Now(),
		}, nil
	}
	h.routes["/internal/fleet/computer-home/prune"] = func(_ *http.Request, _ string) (int, any, map[string]string) {
		return 200, map[string]any{"deleted": 0}, nil
	}
	for k, fn := range routes {
		fnCopy := fn
		h.routes[k] = func(_ *http.Request, _ string) (int, any, map[string]string) {
			st, b := fnCopy()
			return st, b, nil
		}
	}

	meta := &fakeMetadata{}
	mfs := newMockHomeFs()
	mfs.listDirFn = func(string) ([]string, error) {
		homeState.mu.Lock()
		defer homeState.mu.Unlock()
		return append([]string{}, homeState.entries...), nil
	}
	mfs.existsFn = func(p string) (bool, error) {
		homeState.mu.Lock()
		defer homeState.mu.Unlock()
		if strings.HasSuffix(p, "home-restore.gate") {
			return homeState.gate, nil
		}
		if strings.HasSuffix(p, "home-restore.pending") || strings.Contains(p, "home-restored-") {
			return homeState.marks[p], nil
		}
		return true, nil
	}
	mfs.mkdtempFn = func(prefix string) (string, error) { return "/tmp/" + prefix + "1", nil }
	mfs.sha256Fn = func(string) (string, error) { return agentTestSHA, nil }
	mfs.rmFn = func(p string) error {
		homeState.mu.Lock()
		delete(homeState.marks, p)
		isGate := strings.HasSuffix(p, "home-restore.gate")
		if isGate {
			homeState.gate = false
		}
		homeState.mu.Unlock()
		if isGate {
			docker.mu.Lock()
			docker.log = append(docker.log, "rm home-restore.gate")
			docker.mu.Unlock()
		}
		return nil
	}
	mfs.touchFn = func(p string, _ int64) error {
		homeState.mu.Lock()
		homeState.marks[p] = true
		homeState.dirty = false
		homeState.mu.Unlock()
		return nil
	}
	mfs.uploadBodyFn = func(string) (io.ReadCloser, int64, error) {
		return io.NopCloser(strings.NewReader("bytes")), 5, nil
	}

	parsedCreds, _ := ParseRegistryCredentials(regCreds)
	h.meta = meta
	h.d = &VmAgentDeps{
		CheckOpenShell: func(context.Context) error { return nil },
		GatewayID:      "b-x",
		APIUrl:         "http://10.128.9.9:3001",
		StateRoot:      "/srv/octogee",
		Engine:         docker,
		HoldOpenClaw: func(context.Context, string) error {
			return nil
		},
		Metadata: meta,
		HTTPClient: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var bodyStr string
			if req.Body != nil {
				b, _ := io.ReadAll(req.Body)
				bodyStr = string(b)
			}
			h.callsMu.Lock()
			h.calls = append(h.calls, recordedHTTPCall{
				URL:     req.URL.String(),
				Method:  req.Method,
				Headers: req.Header.Clone(),
				Body:    bodyStr,
			})
			h.callsMu.Unlock()

			if h.extraFetch != nil {
				if resp, handled, err := h.extraFetch(req, bodyStr); handled || err != nil {
					return resp, err
				}
			}
			if strings.HasPrefix(req.URL.Path, "/internal/fleet/vm-runtime") {
				st, b, hdrs := h.bundleFn(req, bodyStr)
				return jsonResponse(st, b, hdrs), nil
			}
			if fn, ok := h.routes[req.URL.Path]; ok {
				st, b, hdrs := fn(req, bodyStr)
				return jsonResponse(st, b, hdrs), nil
			}
			return textResponse(200, ""), nil
		}),
		RegistryCredentials: parsedCreds,
		Fs:                  afs,
		Home: HomeBundle{
			Desktop: DesktopControl{
				Run: func(_ context.Context, action string) error {
					docker.mu.Lock()
					docker.log = append(docker.log, "desktop "+action)
					docker.mu.Unlock()
					return nil
				},
				Tools: func(context.Context) (*DesktopToolsStatus, error) {
					return &DesktopToolsStatus{Rebuildable: true}, nil
				},
			},
			Shell: &mockShell{fn: func(cmd string, args ...string) (ShellResult, error) {
				docker.mu.Lock()
				first := ""
				if len(args) > 0 {
					first = args[0]
				}
				docker.log = append(docker.log, cmd+" "+first)
				docker.mu.Unlock()
				if cmd == "find" {
					homeState.mu.Lock()
					d := homeState.dirty
					homeState.mu.Unlock()
					if d {
						return ShellResult{Stdout: "changed\n"}, nil
					}
					return ShellResult{}, nil
				}
				if len(args) > 0 && args[0] == "--extract" {
					homeState.mu.Lock()
					homeState.entries = []string{"restored"}
					homeState.mu.Unlock()
				}
				return ShellResult{}, nil
			}},
			Fs: mfs,
		},
		Now:                        clock.Now,
		Log:                        logs.fn(),
		LogError:                   errs.fn(),
		CheckpointImageReportEvery: 20 * time.Millisecond,
	}
	return h
}

func (h *agentTestHarness) callsBySuffix(suffix string) []recordedHTTPCall {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	var out []recordedHTTPCall
	for _, c := range h.calls {
		if strings.HasSuffix(c.URL, suffix) {
			out = append(out, c)
		}
	}
	return out
}

func runtimeReplyBody(bundle *GatewayVmRuntimeBundle, hc *HomeCheckpointSignal) (int, any) {
	sig := HomeCheckpointSignal{}
	if hc != nil {
		sig = *hc
	}
	return 200, map[string]any{"bundle": bundle, "homeCheckpoint": sig}
}

func TestAgentColdBootEmptyHeldHome(t *testing.T) {
	stateRoot := t.TempDir()
	bundle := homeBundleFixture()
	h := newAgentHarness(
		func() (int, any) {
			return runtimeReplyBody(bundle, &HomeCheckpointSignal{DeferScheduled: true})
		},
		newAtomicClock(1_000),
		map[string]func() (int, any){
			"/internal/fleet/configured-builder-bootstrap": func() (int, any) {
				return 404, map[string]any{"error": "configured_builder_bootstrap_unavailable"}
			},
		},
		nil, nil, "",
	)
	h.d.StateRoot = stateRoot
	h.d.Home.Fs = CreateHomeFs(stateRoot)

	state, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
	if err != nil {
		t.Fatalf("ConvergeOnce: %v", err)
	}
	if state.AppliedVersion == nil || *state.AppliedVersion != bundle.Version {
		t.Fatalf("AppliedVersion = %v", state.AppliedVersion)
	}
	if !h.docker.containers["octogee-gateway"].Running {
		t.Fatal("expected octogee-gateway running")
	}
	var homeURLs []string
	var bootstrapCalled bool
	var storageCalled bool
	for _, c := range h.calls {
		if strings.Contains(c.URL, "/computer-home/") {
			homeURLs = append(homeURLs, c.URL)
		}
		if strings.Contains(c.URL, "/configured-builder-bootstrap") {
			bootstrapCalled = true
		}
		if strings.Contains(c.URL, "storage.example") {
			storageCalled = true
		}
	}
	if len(homeURLs) != 1 || !strings.HasSuffix(homeURLs[0], "/computer-home/download-url") {
		t.Fatalf("homeURLs = %v", homeURLs)
	}
	if !bootstrapCalled || storageCalled {
		t.Fatalf("bootstrapCalled=%v storageCalled=%v", bootstrapCalled, storageCalled)
	}
	entries, _ := os.ReadDir(stateRoot)
	if len(entries) != 0 {
		t.Fatalf("expected empty stateRoot, got %v", entries)
	}
}

func TestAgentRetainsOldAndOrphanScratchCaches(t *testing.T) {
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundleFixture(), nil) }, newAtomicClock(0), nil, nil, nil, "")
	oldVol, _ := ScratchVolumeName("b-old", "builder-cache")
	currVol, _ := ScratchVolumeName("4242", "builder-cache")
	for _, pair := range [][2]string{{oldVol, "b-old"}, {currVol, "4242"}} {
		h.docker.volumes[pair[0]] = map[string]any{
			"Name":       pair[0],
			"Driver":     "local",
			"Mountpoint": "/var/lib/docker/volumes/" + pair[0] + "/_data",
			"Options":    map[string]any{},
			"Labels":     map[string]string{"ai.octogee.computer-id": pair[1], "ai.octogee.storage": "ephemeral"},
		}
	}
	h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
		Running: true,
		Config: map[string]any{
			"Image":      "old-image",
			"Labels":     map[string]string{"ai.octogee.bundle-version": "old", "ai.octogee.gateway-id": "b-old"},
			"HostConfig": map[string]any{"Binds": []string{oldVol + ":/work/cache"}},
		},
	}

	state, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
	if err != nil {
		t.Fatalf("ConvergeOnce 1: %v", err)
	}
	if h.docker.volumes[oldVol] == nil || h.docker.volumes[currVol] == nil {
		t.Fatal("expected old and current volumes retained")
	}
	if !h.logs.contains("exclusive writer custody unavailable") {
		t.Fatalf("expected exclusive custody log, got %+v", h.logs.entries)
	}

	orphan, _ := ScratchVolumeName("b-retired", "builder-cache")
	h.docker.volumes[orphan] = map[string]any{
		"Name":       orphan,
		"Driver":     "local",
		"Mountpoint": "/var/lib/docker/volumes/" + orphan + "/_data",
		"Options":    map[string]any{},
		"Labels":     map[string]string{"ai.octogee.computer-id": "b-retired", "ai.octogee.storage": "ephemeral"},
	}
	state, err = ConvergeOnce(context.Background(), h.d, state, nil, nil)
	if err != nil {
		t.Fatalf("ConvergeOnce 2: %v", err)
	}
	if h.docker.volumes[orphan] == nil || *state.AppliedVersion != bundleFixture().Version {
		t.Fatal("expected orphan volume retained and steady state")
	}
}

func TestAgentRuntimeReplacementHoldNormal(t *testing.T) {
	for _, kind := range []string{"bundle", "services"} {
		t.Run(kind, func(t *testing.T) {
			setup := func() (*agentTestHarness, *GatewayVmRuntimeBundle, BundlePlan, func() error) {
				bundle := homeBundleFixture()
				h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundle, nil) }, newAtomicClock(0), nil, nil, nil, "")
				h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
					Running: true,
					Config:  map[string]any{"Image": "old", "HostConfig": map[string]any{}},
				}
				plan, err := PlanBundle(bundle, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
				if err != nil {
					t.Fatal(err)
				}
				applyFn := func() error {
					if kind == "bundle" {
						return ApplyBundle(context.Background(), h.d, bundle, plan)
					}
					return ApplyServices(context.Background(), h.d, bundle, plan.Services)
				}
				return h, bundle, plan, applyFn
			}

			h, _, _, applyFn := setup()
			holdCalled := make(chan string, 1)
			ack := make(chan struct{})
			h.d.HoldOpenClaw = func(_ context.Context, dir string) error {
				holdCalled <- dir
				<-ack
				return nil
			}
			done := make(chan error, 1)
			go func() { done <- applyFn() }()
			var dir string
			select {
			case dir = <-holdCalled:
			case err := <-done:
				t.Fatalf("apply exited early: %v", err)
			}
			if dir != "/srv/octogee/volumes/data/.openclaw" {
				t.Fatalf("hold dir = %q", dir)
			}
			h.docker.mu.Lock()
			img := h.docker.containers["octogee-gateway"].Config["Image"]
			h.docker.mu.Unlock()
			if img != "old" {
				t.Fatalf("expected old container intact while holding, got %v", img)
			}
			close(ack)
			if err := <-done; err != nil {
				t.Fatalf("apply error: %v", err)
			}
			if h.docker.containers["octogee-gateway"].Config["Image"] == "old" {
				t.Fatal("expected container replaced after hold ack")
			}

			hRefuse, _, _, applyRefuse := setup()
			hRefuse.d.HoldOpenClaw = func(context.Context, string) error {
				return errors.New("migration owns Native process")
			}
			if err := applyRefuse(); err == nil || !strings.Contains(err.Error(), "migration owns Native process") {
				t.Fatalf("expected refusal error, got %v", err)
			}
			if hRefuse.docker.containers["octogee-gateway"].Config["Image"] != "old" {
				t.Fatal("expected old container preserved on refusal")
			}

			hStop, bStop, pStop, applyStop := setup()
			holdCount := 0
			hStop.d.HoldOpenClaw = func(context.Context, string) error {
				holdCount++
				return nil
			}
			var edgeOnly []DockerContainerSpec
			for _, s := range pStop.Services {
				if s.Name != "octogee-gateway" {
					edgeOnly = append(edgeOnly, s)
				}
			}
			if err := ApplyServices(context.Background(), hStop.d, bStop, edgeOnly); err != nil {
				t.Fatal(err)
			}
			if holdCount != 0 {
				t.Fatal("expected edge-only replacement not to hold openclaw")
			}
			hStop.docker.containers["octogee-gateway"].Running = false
			if err := applyStop(); err != nil {
				t.Fatal(err)
			}
			if holdCount != 0 {
				t.Fatal("expected stopped gateway not to hold openclaw")
			}

			hPaused, _, _, applyPaused := setup()
			hPaused.docker.containers["octogee-gateway"].Paused = true
			if err := applyPaused(); err == nil || !strings.Contains(err.Error(), "paused Native gateway") {
				t.Fatalf("expected paused gateway refusal, got %v", err)
			}

			reqSeen := make(chan string, 1)
			answer := make(chan struct{})
			dirRoot := t.TempDir()
			openclawDir := filepath.Join(dirRoot, "volumes", "data", ".openclaw")
			_ = os.MkdirAll(openclawDir, 0o755)
			client, _ := newPipeHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				reqSeen <- string(b)
				<-answer
				_, _ = w.Write([]byte(`{"version":1,"podUid":"vm-4242","role":"normal","mode":"held","phase":"held"}`))
			}))
			hSock, bSock, _, _ := setup()
			hSock.d.StateRoot = dirRoot
			hSock.d.HoldOpenClaw = func(ctx context.Context, _ string) error {
				return holdNormalOpenClawWithClient(ctx, client)
			}
			pSock, err := PlanBundle(bSock, PlanContext{StateRoot: dirRoot, InstanceID: "4242", DesktopAuth: true})
			if err != nil {
				t.Fatal(err)
			}
			sockDone := make(chan error, 1)
			go func() {
				if kind == "bundle" {
					sockDone <- ApplyBundle(context.Background(), hSock.d, bSock, pSock)
				} else {
					sockDone <- ApplyServices(context.Background(), hSock.d, bSock, pSock.Services)
				}
			}()
			var gotBody string
			select {
			case gotBody = <-reqSeen:
			case err := <-sockDone:
				t.Fatalf("sock apply exited early before request: %v", err)
			}
			if !strings.Contains(gotBody, `"hold-normal"`) {
				t.Fatalf("unexpected supervisor request: %s", gotBody)
			}
			close(answer)
			if err := <-sockDone; err != nil {
				t.Fatalf("sock apply failed: %v", err)
			}
			if !hSock.docker.containers["octogee-gateway"].Running {
				t.Fatal("expected running gateway after unix hold")
			}
		})
	}
}

func TestAgentRunLoopWatchersAndStandby(t *testing.T) {
	t.Run("checkpoint watch hints with supporting vs unsupported broker", func(t *testing.T) {
		for _, supporting := range []bool{true, false} {
			cursor := strings.Repeat("a", 64)
			var mu sync.Mutex
			var events []string
			var converges atomic.Int32
			releasePeriodic := make(chan struct{})
			var releaseOnce sync.Once
			watchSeen := make(chan struct{})
			var watchSignal sync.Once

			h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundleFixture(), nil) }, newAtomicClock(1_000), nil, nil, nil, "")
			h.meta.preemptedFn = func(ctx context.Context, _ bool) (bool, error) { <-ctx.Done(); return false, ctx.Err() }
			h.extraFetch = func(req *http.Request, bodyStr string) (*http.Response, bool, error) {
				if !strings.HasSuffix(req.URL.Path, "/vm-runtime") || strings.Contains(bodyStr, `"preempted"`) {
					return nil, false, nil
				}
				if req.Header.Get(checkpointCursorHeader) != "" {
					mu.Lock()
					events = append(events, "watch")
					mu.Unlock()
					watchSignal.Do(func() { close(watchSeen) })
					hdrs := map[string]string{}
					if supporting {
						hdrs[checkpointCursorHeader] = cursor
					}
					return textResponse(200, "", hdrs), true, nil
				}
				n := converges.Add(1)
				mu.Lock()
				events = append(events, "read")
				mu.Unlock()
				_, b, _ := h.bundleFn(req, bodyStr)
				hdrs := map[string]string{}
				if n == 1 {
					hdrs[checkpointCursorHeader] = cursor
				}
				return jsonResponse(200, b, hdrs), true, nil
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				RunVmGatewayAgent(context.Background(), h.d, RunAgentOptions{
					Interval: 30 * time.Second,
					Sleep: func(ctx context.Context, _ time.Duration) {
						if converges.Load() == 1 {
							select {
							case <-releasePeriodic:
							case <-ctx.Done():
							}
						}
					},
					Stop: func() bool { return converges.Load() >= 2 },
				})
			}()

			<-watchSeen
			if !supporting {
				releaseOnce.Do(func() { close(releasePeriodic) })
			}
			<-done
			mu.Lock()
			got := append([]string{}, events...)
			mu.Unlock()
			if !reflect.DeepEqual(got, []string{"read", "watch", "read"}) {
				t.Fatalf("supporting=%v events=%v", supporting, got)
			}
		}
	})

	t.Run("forwards host journal even without bundle and handles missing agent image", func(t *testing.T) {
		runOnce := func(status int, problem string, missingImage bool) *agentTestHarness {
			var requested atomic.Bool
			h := newAgentHarness(func() (int, any) {
				requested.Store(true)
				return status, map[string]any{"error": problem}
			}, newAtomicClock(1_000), nil, nil, nil, "")
			if missingImage {
				h.docker.agentImage = nil
			}
			h.meta.preemptedFn = func(ctx context.Context, _ bool) (bool, error) { <-ctx.Done(); return false, ctx.Err() }
			RunVmGatewayAgent(context.Background(), h.d, RunAgentOptions{
				Sleep: func(context.Context, time.Duration) {},
				Stop:  requested.Load,
			})
			return h
		}
		h := runOnce(500, "unavailable", false)
		if journal := h.docker.containers["octo-journal-forward"]; journal == nil || !journal.Running || journal.Config["Image"] != *h.docker.agentImage {
			t.Fatalf("expected running journal forwarder, got %+v", journal)
		}
		h2 := runOnce(404, "not_rendered", true)
		if h2.docker.containers["octo-journal-forward"] != nil || !h2.logs.contains("journal forwarding unavailable") || !h2.logs.contains("runtime bundle not rendered yet") {
			t.Fatalf("expected graceful degradation logs, got %+v", h2.logs.entries)
		}
	})

	t.Run("refreshes tokens on wall-clock jump and queues overlapping bundle refreshes", func(t *testing.T) {
		clock := newAtomicClock(1_000)
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundleFixture(), nil) }, clock, nil, nil, nil, "")
		h.meta.preemptedFn = func(ctx context.Context, _ bool) (bool, error) { <-ctx.Done(); return false, ctx.Err() }
		var seq atomic.Int32
		h.meta.identityTokenFn = func(_ context.Context, aud string) (string, error) {
			n := seq.Add(1)
			return aud + "-" + string(rune('0'+n)), nil
		}

		sleeping := make(chan struct{})
		var sleepOnce sync.Once
		releaseMain := make(chan struct{})
		releaseWatch := make(chan struct{})
		var watchTicks atomic.Int32
		var stopFlag atomic.Bool

		done := make(chan struct{})
		go func() {
			defer close(done)
			RunVmGatewayAgent(context.Background(), h.d, RunAgentOptions{
				Interval: 60 * time.Second,
				Sleep: func(ctx context.Context, _ time.Duration) {
					stopFlag.Store(true)
					sleepOnce.Do(func() { close(sleeping) })
					select {
					case <-releaseMain:
					case <-ctx.Done():
					}
				},
				Stop: func() bool { return stopFlag.Load() },
				TokenWatchSleep: func(ctx context.Context, _ time.Duration) {
					if watchTicks.Add(1) == 1 {
						select {
						case <-releaseWatch:
						case <-ctx.Done():
						}
						return
					}
					<-ctx.Done()
				},
			})
		}()

		<-sleeping
		beforeJump := seq.Load()
		clock.Add(TokenClockJumpMs + 60_000)
		close(releaseWatch)
		waitUntil(t, 2*time.Second, func() bool { return seq.Load() > beforeJump })
		waitUntil(t, 2*time.Second, func() bool { return h.logs.contains("wall-clock jump") })
		close(releaseMain)
		<-done

		hQ := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundleFixture(), nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		var audMu sync.Mutex
		var audiences []string
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		hQ.meta.identityTokenFn = func(_ context.Context, aud string) (string, error) {
			audMu.Lock()
			audiences = append(audiences, aud)
			n := len(audiences)
			audMu.Unlock()
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
			}
			return "token-" + aud, nil
		}
		bundleA := bundleFixture()
		bundleB := bundleFixture()
		bundleB.Version = "v2"
		bundleB.Volumes = append(bundleB.Volumes[:len(bundleB.Volumes)-2],
			GatewayVmRuntimeVolume{Name: "gateway-broker-sa-token", Kind: "identityToken", Audience: "new-audience"},
		)
		refresher := CreateTokenRefresher(hQ.d)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = refresher.Refresh(context.Background(), bundleA)
		}()
		<-firstStarted
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = refresher.Refresh(context.Background(), bundleB)
		}()
		time.Sleep(10 * time.Millisecond)
		close(releaseFirst)
		wg.Wait()
		if got := hQ.afs.files["/srv/octogee/tokens/gateway-broker-sa-token/token"].content; got != "token-new-audience" {
			t.Fatalf("token file = %q, audiences=%v", got, audiences)
		}
	})
}

func TestAgentConvergenceBehaviors(t *testing.T) {
	t.Run("syncs desk identity, handles missing namespace, reports images and disk", func(t *testing.T) {
		desk := map[string]any{
			"builderName": "Bob Builder", "agentName": "Scout",
			"look":     map[string]any{"style": "kit", "color": "#0ea5e9"},
			"timeZone": nil,
		}
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(homeBundleFixture(), nil) }, newAtomicClock(1_000), map[string]func() (int, any){
			"/internal/fleet/configured-builder-bootstrap": func() (int, any) {
				return 200, map[string]any{"bootstrap": map[string]any{"coachToken": "x", "desk": desk}}
			},
		}, nil, nil, "")
		state, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(h.afs.files["/srv/octogee/desktop-home/.config/octogee/desk.svg"].content, "<svg") {
			t.Fatal("expected desk.svg")
		}
		_, _ = ConvergeOnce(context.Background(), h.d, state, nil, nil)
		if len(h.callsBySuffix("/internal/fleet/configured-builder-bootstrap")) != 2 {
			t.Fatal("expected bootstrap called again on converge")
		}

		noNS := homeBundleFixture()
		noNS.Namespace = nil
		hNoNS := newAgentHarness(func() (int, any) { return runtimeReplyBody(noNS, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		if _, err := ConvergeOnce(context.Background(), hNoNS.d, InitialAgentState(), nil, nil); err != nil {
			t.Fatal(err)
		}
		if !hNoNS.logs.contains("carries no namespace") {
			t.Fatalf("expected missing namespace log")
		}

		hImg := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundleFixture(), nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		hImg.docker.containers["octogee-gateway"] = &fakeContainerEntry{
			Running: true,
			Config:  map[string]any{"Image": "registry.example/actual:older", "Env": []string{"SECRET=hidden"}},
		}
		if _, err := FetchRuntimeBundle(context.Background(), hImg.d, false); err != nil {
			t.Fatal(err)
		}
		body := hImg.callsBySuffix("/internal/fleet/vm-runtime")[0].Body
		if strings.Contains(body, "hidden") || !strings.Contains(body, `"running":true`) {
			t.Fatalf("unexpected vm-runtime body: %s", body)
		}

		hDiskErr := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundleFixture(), nil) }, newAtomicClock(1_000), nil, nil, func(p string) (GatewayVmDiskSample, error) {
			if p == "/" {
				return agentTestDisk, nil
			}
			return GatewayVmDiskSample{}, errors.New("ENOENT: statfs")
		}, "")
		if _, err := ConvergeOnce(context.Background(), hDiskErr.d, InitialAgentState(), nil, nil); err != nil {
			t.Fatal(err)
		}
		if !hDiskErr.logs.contains("disk usage unavailable for /srv/octogee: ENOENT: statfs") {
			t.Fatal("expected disk usage unavailable log")
		}
	})

	t.Run("headroom checks, preloaded images, per-registry credentials, and secret-ref 404", func(t *testing.T) {
		imgRef := "registry.example/actual:deadbee@sha256:" + strings.Repeat("a", 64)
		lowBundle := bundleFixture()
		lowBundle.Init.Image = imgRef
		for i := range lowBundle.Containers {
			lowBundle.Containers[i].Image = imgRef
		}
		lowBundle.Volumes = append(lowBundle.Volumes, GatewayVmRuntimeVolume{Name: "builder-cache", Kind: "ephemeral"})
		hLow := newAgentHarness(func() (int, any) { return runtimeReplyBody(lowBundle, nil) }, newAtomicClock(1_000), nil, nil, func(string) (GatewayVmDiskSample, error) {
			return GatewayVmDiskSample{SizeBytes: agentTestDisk.SizeBytes, FreeBytes: 1024 * 1024 * 1024}, nil
		}, "")
		if _, err := ConvergeOnce(context.Background(), hLow.d, InitialAgentState(), nil, nil); err == nil || !strings.Contains(err.Error(), "boot headroom") {
			t.Fatalf("expected boot headroom refusal, got %v", err)
		}

		preBundle := bundleFixture()
		preBundle.Init.Image = imgRef
		for i := range preBundle.Containers {
			preBundle.Containers[i].Image = imgRef
		}
		hPre := newAgentHarness(func() (int, any) { return runtimeReplyBody(preBundle, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		hPre.meta.accessTokenFn = func(context.Context) (string, error) { return "", errors.New("registry token unavailable") }
		plan, _ := PlanBundle(preBundle, PlanContext{StateRoot: hPre.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
		if err := ApplyBundle(context.Background(), hPre.d, preBundle, plan); err != nil {
			t.Fatalf("preloaded image failed: %v", err)
		}

		secretPath := "projects/fixture/secrets/registry-pull/versions/3"
		credBundle := bundleFixture()
		credBundle.Init.Image = "registry.example:5000/operator/fix-perms:v1"
		credBundle.Containers[0].Image = "us-central1-docker.pkg.dev/octogee/octogee/gateway:main.abc"
		credBundle.Containers[1].Image = "ghcr.io/operator/gateway-edge:main.abc"
		hCred := newAgentHarness(func() (int, any) { return runtimeReplyBody(credBundle, nil) }, newAtomicClock(1_000), nil, nil, nil, "registry.example:5000 secret-ref "+secretPath+"\n")
		hCred.d.SecretManagerBase = "https://secretmanager.googleapis.com"
		pulls := map[string]string{}
		var pullsMu sync.Mutex
		hCred.docker.override = func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (*DockerResponse, bool, error) {
			if strings.HasPrefix(reqPath, "/images/create") {
				pullsMu.Lock()
				pulls[reqPath] = headers["X-Registry-Auth"]
				pullsMu.Unlock()
			}
			return nil, false, nil
		}
		hCred.extraFetch = func(req *http.Request, _ string) (*http.Response, bool, error) {
			if strings.HasPrefix(req.URL.String(), "https://secretmanager.googleapis.com/") {
				return jsonResponse(200, map[string]any{
					"payload": map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("robot:s3cret"))},
				}), true, nil
			}
			return nil, false, nil
		}
		planCred, _ := PlanBundle(credBundle, PlanContext{StateRoot: hCred.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
		if err := ApplyBundle(context.Background(), hCred.d, credBundle, planCred); err != nil {
			t.Fatalf("ApplyBundle with credentials: %v", err)
		}
		if len(pulls) != 3 {
			t.Fatalf("expected 3 pulls, got %d", len(pulls))
		}

		h404 := newAgentHarness(func() (int, any) { return runtimeReplyBody(credBundle, nil) }, newAtomicClock(1_000), nil, nil, nil, "registry.example:5000 secret-ref "+secretPath+"\n")
		h404.d.SecretManagerBase = "https://secretmanager.googleapis.com"
		for i := range credBundle.Containers {
			credBundle.Containers[i].Image = "registry.example:5000/operator/gateway:v1"
		}
		h404.extraFetch = func(req *http.Request, _ string) (*http.Response, bool, error) {
			if strings.HasPrefix(req.URL.String(), "https://secretmanager.googleapis.com/") {
				return jsonResponse(404, map[string]any{}), true, nil
			}
			return nil, false, nil
		}
		plan404, _ := PlanBundle(credBundle, PlanContext{StateRoot: h404.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
		if err := ApplyBundle(context.Background(), h404.d, credBundle, plan404); err == nil || !strings.Contains(err.Error(), "was not found") {
			t.Fatalf("expected missing secret error, got %v", err)
		}
	})

	t.Run("user claim create, rebind, reject, VNC probe, selective service update, and deferred image prune", func(t *testing.T) {
		clock := newAtomicClock(1_000)
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(homeBundleFixture(), nil) }, clock, nil, nil, nil, "")
		state, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		claimRaw := h.afs.files["/srv/octogee/volumes/data/.openclaw/builder-claim.json"].content
		if !strings.Contains(claimRaw, `"ownerUid":"uid-bob"`) {
			t.Fatalf("unexpected claim: %s", claimRaw)
		}
		if state.PendingImagePrune == nil || state.PendingImagePrune.DueAt != 1_000+ImagePruneDeferMs {
			t.Fatalf("unexpected PendingImagePrune: %+v", state.PendingImagePrune)
		}
		clock.Set(1_000 + ImagePruneDeferMs)
		state, err = ConvergeOnce(context.Background(), h.d, state, nil, nil)
		if err != nil || state.PendingImagePrune != nil {
			t.Fatalf("expected prune executed, got %+v, %v", state.PendingImagePrune, err)
		}

		claimPath := "/srv/octogee/volumes/data/.openclaw/builder-claim.json"
		for _, tc := range []struct {
			name     string
			override string
			wantErr  string
		}{
			{"another owner", `{"schemaVersion":1,"gatewayId":"b-x","ownerUid":"uid-mallory","builderSlug":"bob","leaseId":null,"generation":null,"claimedAt":500,"overlayAppliedAt":null}`, "uid-mallory"},
			{"another slug", `{"schemaVersion":1,"gatewayId":"b-x","ownerUid":"uid-bob","builderSlug":"mallory","leaseId":null,"generation":null,"claimedAt":500,"overlayAppliedAt":null}`, "mallory"},
			{"malformed", `{"schemaVersion":7,"gatewayId":"b-x","ownerUid":"uid-bob","builderSlug":"bob","leaseId":null,"generation":null,"claimedAt":500,"overlayAppliedAt":null}`, "malformed"},
		} {
			hBad := newAgentHarness(func() (int, any) { return runtimeReplyBody(homeBundleFixture(), nil) }, newAtomicClock(1_000), nil, nil, nil, "")
			hBad.afs.files[claimPath] = fakeAgentFile{content: tc.override, mode: 0o600}
			if _, err := ConvergeOnce(context.Background(), hBad.d, InitialAgentState(), nil, nil); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s: expected error %q, got %v", tc.name, tc.wantErr, err)
			}
		}

		hNoVNC := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundleFixture(), nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		delete(hNoVNC.docker.hostBin, "octo-desktop-openclaw-vnc")
		sNoVNC, err := ConvergeOnce(context.Background(), hNoVNC.d, InitialAgentState(), nil, nil)
		if err != nil || sNoVNC.HostDesktopAuth == nil || *sNoVNC.HostDesktopAuth {
			t.Fatalf("expected HostDesktopAuth=false, got %+v, %v", sNoVNC.HostDesktopAuth, err)
		}
		if !hNoVNC.logs.contains("OpenClaw desktop panel is unavailable on this computer") {
			t.Fatal("expected unavailable VNC panel log")
		}

		hNoAgent := newAgentHarness(func() (int, any) { return runtimeReplyBody(bundleFixture(), nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		hNoAgent.docker.agentImage = nil
		if _, err := ConvergeOnce(context.Background(), hNoAgent.d, InitialAgentState(), nil, nil); err == nil || !strings.Contains(err.Error(), "octo-gateway-agent container not found") {
			t.Fatalf("expected missing agent container error, got %v", err)
		}
	})

	t.Run("fresh checkpoint restore backoff, checkpoint scheduling, writer holds, and preemption", func(t *testing.T) {
		clock := newAtomicClock(1_000)
		required := &GatewayVmHomeCheckpoint{
			Name: "20260905T101500Z.tar.gz", Size: 2048, SHA256: agentTestSHA,
			InstanceID: strPtr("previous"), Generation: strPtr("9007199254740995"), CompletedAt: 1000,
			Coverage: strPtr("builder-home-v2"), WriterProtocol: intPtr(2),
		}
		bReq := homeBundleFixture()
		bReq.HomeRestoreCheckpoint = required
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bReq, nil) }, clock, map[string]func() (int, any){
			"/internal/fleet/computer-home/download-url": func() (int, any) {
				return 200, map[string]any{
					"name": required.Name, "size": required.Size, "sha256": required.SHA256,
					"instanceId": required.InstanceID, "generation": required.Generation, "completedAt": required.CompletedAt,
					"coverage": "builder-home-v2", "writerProtocol": 2,
					"download": agentTestCheckpoint["download"],
				}
			},
		}, &struct {
			entries []string
			dirty   bool
			gate    bool
		}{entries: []string{}, gate: true}, nil, "")
		h.d.Home.Fs.(*mockHomeFs).sha256Fn = func(string) (string, error) { return strings.Repeat("d", 64), nil }
		if _, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
			t.Fatalf("expected sha256 mismatch, got %v", err)
		}
		clock.Add(HomeRestoreRetryMs - 1)
		if _, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil); err == nil || !strings.Contains(err.Error(), "retrying after") {
			t.Fatalf("expected backoff error, got %v", err)
		}
		h.d.Home.Fs.(*mockHomeFs).sha256Fn = func(string) (string, error) { return agentTestSHA, nil }
		clock.Add(1)
		if _, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil); err != nil {
			t.Fatalf("retry after backoff failed: %v", err)
		}
		if h.homeState.gate {
			t.Fatal("expected restore gate opened")
		}

		clock2 := newAtomicClock(1_000)
		var sigMu sync.Mutex
		sig := HomeCheckpointSignal{}
		hHold := newAgentHarness(func() (int, any) {
			sigMu.Lock()
			s := sig
			sigMu.Unlock()
			return runtimeReplyBody(homeBundleFixture(), &s)
		}, clock2, nil, &struct {
			entries []string
			dirty   bool
			gate    bool
		}{entries: []string{"README.md"}, dirty: true}, nil, "")
		st, err := ConvergeOnce(context.Background(), hHold.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		reqAt := int64(1_000)
		sigMu.Lock()
		sig = HomeCheckpointSignal{RequestedAt: &reqAt}
		sigMu.Unlock()
		st, err = ConvergeOnce(context.Background(), hHold.d, st, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range hHold.docker.containers {
			if !c.Paused {
				t.Fatal("expected all containers paused for final requested checkpoint")
			}
		}
		sigMu.Lock()
		sig = HomeCheckpointSignal{RequestedAt: nil, CompletedAt: &reqAt}
		sigMu.Unlock()
		_, err = ConvergeOnce(context.Background(), hHold.d, st, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range hHold.docker.containers {
			if c.Paused {
				t.Fatal("expected containers released when controller clears requestedAt")
			}
		}

		hPreempt := newAgentHarness(func() (int, any) { return 200, map[string]any{} }, newAtomicClock(0), nil, nil, nil, "")
		answers := []bool{false, true}
		var asks []bool
		hPreempt.meta.preemptedFn = func(_ context.Context, wait bool) (bool, error) {
			asks = append(asks, wait)
			a := answers[0]
			answers = answers[1:]
			return a, nil
		}
		WatchPreemption(context.Background(), hPreempt.d, WatchPreemptionOptions{
			Sleep: func(context.Context, time.Duration) {},
		})
		if !reflect.DeepEqual(asks, []bool{false, true}) || len(hPreempt.callsBySuffix("/internal/fleet/vm-runtime")) != 1 {
			t.Fatalf("preemption watch mismatch: asks=%v", asks)
		}
	})

	t.Run("warm standby prefetches unbound images and transitions cleanly upon binding", func(t *testing.T) {
		prefetchImg := "ghcr.io/octogee/gateway@sha256:" + strings.Repeat("a", 64)
		h := newAgentHarness(func() (int, any) { return 404, map[string]any{} }, newAtomicClock(0), nil, nil, nil, "")
		pulled := map[string]bool{}
		var pullMu sync.Mutex
		h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodGet && strings.HasPrefix(reqPath, "/images/") {
				img := strings.TrimSuffix(strings.TrimPrefix(reqPath, "/images/"), "/json")
				pullMu.Lock()
				has := pulled[img] || pulled[strings.ReplaceAll(img, "%3A", ":")]
				pullMu.Unlock()
				if has {
					return &DockerResponse{Status: 200, Body: map[string]any{"RepoDigests": []string{prefetchImg}}}, true, nil
				}
				return &DockerResponse{Status: 404, Body: map[string]any{"message": "No such image"}}, true, nil
			}
			if method == http.MethodPost && strings.HasPrefix(reqPath, "/images/create?") {
				pullMu.Lock()
				pulled[prefetchImg] = true
				pullMu.Unlock()
			}
			return nil, false, nil
		}
		h.d.GatewayID = ""
		h.d.APIUrl = ""
		h.d.PrefetchImages = []string{prefetchImg}
		if !IsAgentUnbound(h.d) {
			t.Fatal("expected IsAgentUnbound=true")
		}
		st, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !pulled[prefetchImg] || len(h.calls) != 0 || len(h.docker.containers) != 0 {
			t.Fatalf("unexpected standby behavior: pulled=%v calls=%d containers=%d", pulled, len(h.calls), len(h.docker.containers))
		}
		_ = st

		poll := 0
		var stopped atomic.Bool
		h.meta.preemptedFn = func(context.Context, bool) (bool, error) {
			time.Sleep(5 * time.Millisecond)
			return false, nil
		}
		h.d.WaitForBinding = func(context.Context) (*WarmStandbyBinding, error) {
			poll++
			if poll == 1 {
				return &WarmStandbyBinding{GatewayImage: prefetchImg}, nil
			}
			return &WarmStandbyBinding{GatewayID: "b-claimed", APIUrl: "http://172.20.7.7:3001", GatewayImage: prefetchImg}, nil
		}
		RunVmGatewayAgent(context.Background(), h.d, RunAgentOptions{
			Interval: 30 * time.Second,
			Sleep: func(_ context.Context, d time.Duration) {
				if d >= 30*time.Second {
					stopped.Store(true)
				}
			},
			Stop: func() bool { return stopped.Load() },
		})
		if poll != 2 || len(h.callsBySuffix("/internal/fleet/vm-runtime")) < 1 {
			t.Fatalf("expected transition to bound convergence, poll=%d", poll)
		}
	})
}

func TestWatchPreemptionReportsAndTriggersFlushAndWakesLoop(t *testing.T) {
	t.Run("invokes OnPreempted in parallel with reportPreemption", func(t *testing.T) {
		reportStarted := make(chan struct{})
		releaseReport := make(chan struct{})
		flushStarted := make(chan struct{})
		h := newAgentHarness(func() (int, any) { return 200, map[string]any{} }, newAtomicClock(0), nil, nil, nil, "")
		h.extraFetch = func(req *http.Request, bodyStr string) (*http.Response, bool, error) {
			if strings.Contains(bodyStr, `"preempted":true`) {
				close(reportStarted)
				<-releaseReport
				return jsonResponse(200, map[string]any{}), true, nil
			}
			return nil, false, nil
		}
		h.meta.preemptedFn = func(_ context.Context, wait bool) (bool, error) {
			return wait, nil
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			WatchPreemption(context.Background(), h.d, WatchPreemptionOptions{
				Sleep: func(context.Context, time.Duration) {},
				OnPreempted: func(context.Context) {
					close(flushStarted)
				},
			})
		}()
		select {
		case <-flushStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("OnPreempted did not fire in parallel with reportPreemption")
		}
		<-reportStarted
		close(releaseReport)
		<-done
		if len(h.callsBySuffix("/internal/fleet/vm-runtime")) != 1 {
			t.Fatalf("expected 1 preemption report, got %d", len(h.callsBySuffix("/internal/fleet/vm-runtime")))
		}
	})

	t.Run("wakes waitForAgentTick and runs preemptionFlush in RunVmGatewayAgent", func(t *testing.T) {
		var converges atomic.Int32
		sleeping := make(chan struct{})
		var sleepOnce sync.Once
		triggerPreempt := make(chan struct{})
		flushHookCalled := make(chan struct{})
		var flushHookOnce sync.Once

		h := newAgentHarness(func() (int, any) {
			return runtimeReplyBody(bundleFixture(), nil)
		}, newAtomicClock(1_000), nil, nil, nil, "")
		h.extraFetch = func(req *http.Request, bodyStr string) (*http.Response, bool, error) {
			if strings.HasSuffix(req.URL.Path, "/vm-runtime") && !strings.Contains(bodyStr, `"preempted"`) {
				converges.Add(1)
			}
			return nil, false, nil
		}
		h.d.OnPreempted = func(context.Context) {
			flushHookOnce.Do(func() { close(flushHookCalled) })
		}
		h.meta.preemptedFn = func(ctx context.Context, wait bool) (bool, error) {
			if !wait {
				return false, nil
			}
			select {
			case <-triggerPreempt:
				return true, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			RunVmGatewayAgent(context.Background(), h.d, RunAgentOptions{
				Interval: time.Hour,
				Sleep: func(ctx context.Context, _ time.Duration) {
					if converges.Load() == 1 {
						sleepOnce.Do(func() { close(sleeping) })
						<-ctx.Done()
					}
				},
				Stop: func() bool { return converges.Load() >= 2 },
			})
		}()

		<-sleeping
		close(triggerPreempt)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("RunVmGatewayAgent did not wake immediately on preemption")
		}
		select {
		case <-flushHookCalled:
		case <-time.After(time.Second):
			t.Fatal("OnPreempted flush hook was not called")
		}
		h.docker.mu.Lock()
		logCopy := append([]string(nil), h.docker.log...)
		h.docker.mu.Unlock()
		synced := false
		for _, entry := range logCopy {
			if entry == "sync -f" {
				synced = true
				break
			}
		}
		if !synced {
			t.Fatalf("expected sync -f during preemption flush, got %v", logCopy)
		}
	})
}

func TestBrokerPostCachesIdentityTokensAndInvalidatesOn401(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	var tokenSeq atomic.Int32
	meta := &fakeMetadata{
		identityTokenFn: func(_ context.Context, aud string) (string, error) {
			n := tokenSeq.Add(1)
			return aud + "-" + string(rune('0'+n)), nil
		},
	}
	var status atomic.Int32
	status.Store(200)
	var httpCalls atomic.Int32
	client := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := httpCalls.Add(1)
		if status.Load() == 401 && n == 3 {
			return textResponse(401, "expired"), nil
		}
		return textResponse(200, "ok"), nil
	})
	cache := &BrokerTokenCache{}
	deps := BrokerClientDeps{
		GatewayID:  "b-x",
		APIUrl:     "http://api.invalid",
		Metadata:   meta,
		HTTPClient: client,
		TokenCache: cache,
		Now:        func() time.Time { return now },
	}

	resp, err := BrokerPost(context.Background(), deps, "vm-runtime", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if tokenSeq.Load() != 2 {
		t.Fatalf("expected 2 initial token fetches, got %d", tokenSeq.Load())
	}

	now = now.Add(30 * time.Minute)
	resp, err = BrokerPost(context.Background(), deps, "vm-runtime", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if tokenSeq.Load() != 2 {
		t.Fatalf("expected cached tokens reused within 45m TTL, got %d fetches", tokenSeq.Load())
	}

	status.Store(401)
	resp, err = BrokerPost(context.Background(), deps, "vm-runtime", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected retry after 401 to succeed, got %d", resp.StatusCode)
	}
	if tokenSeq.Load() != 4 {
		t.Fatalf("expected 401 to invalidate cache and re-fetch 2 tokens, got %d", tokenSeq.Load())
	}

	now = now.Add(46 * time.Minute)
	resp, err = BrokerPost(context.Background(), deps, "vm-runtime", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if tokenSeq.Load() != 6 {
		t.Fatalf("expected TTL expiry to refresh 2 tokens, got %d", tokenSeq.Load())
	}
}

func TestConvergeOnceCachesInstanceIdentityAndSkipsDeskBeforeForcedCheckpoint(t *testing.T) {
	clock := newAtomicClock(1_000)
	var sigMu sync.Mutex
	sig := HomeCheckpointSignal{}
	h := newAgentHarness(func() (int, any) {
		sigMu.Lock()
		s := sig
		sigMu.Unlock()
		return runtimeReplyBody(homeBundleFixture(), &s)
	}, clock, map[string]func() (int, any){
		"/internal/fleet/configured-builder-bootstrap": func() (int, any) {
			return 200, map[string]any{"bootstrap": map[string]any{"coachToken": "x", "desk": map[string]any{"builderName": "Bob", "agentName": "Scout", "look": map[string]any{"style": "kit", "color": "#0ea5e9"}}}}
		},
	}, &struct {
		entries []string
		dirty   bool
		gate    bool
	}{entries: []string{"README.md"}, dirty: true}, nil, "")

	var identityCalls atomic.Int32
	h.meta.identityFn = func(context.Context) (InstanceIdentity, error) {
		identityCalls.Add(1)
		return InstanceIdentity{InstanceID: "4242", InstanceName: "octogee-gw-b-x", Zone: "us-central1-a"}, nil
	}

	st, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if identityCalls.Load() != 1 {
		t.Fatalf("expected 1 identity call, got %d", identityCalls.Load())
	}
	bootCallsBefore := len(h.callsBySuffix("/internal/fleet/configured-builder-bootstrap"))

	reqAt := int64(2_000)
	sigMu.Lock()
	sig = HomeCheckpointSignal{RequestedAt: &reqAt}
	sigMu.Unlock()
	if _, err := ConvergeOnce(context.Background(), h.d, st, nil, nil); err != nil {
		t.Fatal(err)
	}
	if identityCalls.Load() != 1 {
		t.Fatalf("expected InstanceIdentity cached across ticks, got %d calls", identityCalls.Load())
	}
	if got := len(h.callsBySuffix("/internal/fleet/configured-builder-bootstrap")); got != bootCallsBefore {
		t.Fatalf("expected SyncUserDesk skipped before forced checkpoint, bootstrap calls went from %d to %d", bootCallsBefore, got)
	}
}

func TestWriteBundleUserClaimPreservesClaimedAtAcrossSameLeaseRollout(t *testing.T) {
	clock := newAtomicClock(1_000)
	gen26 := int64(26)
	b := homeBundleFixture()
	b.BuilderIdentity = &RuntimeUserIdentity{
		OwnerUID:    "uid-bob",
		BuilderSlug: "bob",
		LeaseID:     "lease-26",
		Generation:  &gen26,
	}
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, clock, nil, nil, nil, "")
	claimPath := "/srv/octogee/volumes/data/.openclaw/builder-claim.json"

	if err := WriteBundleUserClaim(h.d, b); err != nil {
		t.Fatal(err)
	}
	rec1 := ParseUserClaimRecord([]byte(h.afs.files[claimPath].content))
	if rec1 == nil || rec1.ClaimedAt != 1_000 || rec1.OverlayAppliedAt != nil {
		t.Fatalf("unexpected initial claim: %+v", rec1)
	}

	// Simulate gateway-boot marking overlayAppliedAt on the first container boot,
	// then rolling to a new release bundle on the exact same lease & generation.
	appliedAt := int64(1_200)
	rec1.OverlayAppliedAt = &appliedAt
	rawApplied, err := json.Marshal(rec1)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.d.Fs.WriteFile(claimPath, string(rawApplied)+"\n", 0o600); err != nil {
		t.Fatal(err)
	}
	if persisted := ParseUserClaimRecord([]byte(h.afs.files[claimPath].content)); persisted == nil || persisted.OverlayAppliedAt == nil {
		t.Fatalf("expected persisted overlayAppliedAt before rollout, got %+v", persisted)
	}
	clock.Set(5_000)
	bRoll := homeBundleFixture()
	bRoll.Version = "v-25"
	bRoll.BuilderIdentity = &RuntimeUserIdentity{
		OwnerUID:    "uid-bob",
		BuilderSlug: "bob",
		LeaseID:     "lease-26",
		Generation:  &gen26,
	}
	if err := WriteBundleUserClaim(h.d, bRoll); err != nil {
		t.Fatal(err)
	}
	recRolled := ParseUserClaimRecord([]byte(h.afs.files[claimPath].content))
	if recRolled == nil || recRolled.ClaimedAt != 1_000 || recRolled.OverlayAppliedAt != nil {
		t.Fatalf("expected same-lease rollout to preserve ClaimedAt=1000 and reset OverlayAppliedAt=nil, got %+v", recRolled)
	}

	// A new generation must stamp a fresh ClaimedAt.
	clock.Set(8_000)
	gen27 := int64(27)
	bNextGen := homeBundleFixture()
	bNextGen.BuilderIdentity = &RuntimeUserIdentity{
		OwnerUID:    "uid-bob",
		BuilderSlug: "bob",
		LeaseID:     "lease-26",
		Generation:  &gen27,
	}
	if err := WriteBundleUserClaim(h.d, bNextGen); err != nil {
		t.Fatal(err)
	}
	recGen27 := ParseUserClaimRecord([]byte(h.afs.files[claimPath].content))
	if recGen27 == nil || recGen27.ClaimedAt != 8_000 {
		t.Fatalf("expected generation change to write ClaimedAt=8000, got %+v", recGen27)
	}

	// A new lease ID must also stamp a fresh ClaimedAt.
	clock.Set(9_500)
	bNextLease := homeBundleFixture()
	bNextLease.BuilderIdentity = &RuntimeUserIdentity{
		OwnerUID:    "uid-bob",
		BuilderSlug: "bob",
		LeaseID:     "lease-27",
		Generation:  &gen27,
	}
	if err := WriteBundleUserClaim(h.d, bNextLease); err != nil {
		t.Fatal(err)
	}
	recLease27 := ParseUserClaimRecord([]byte(h.afs.files[claimPath].content))
	if recLease27 == nil || recLease27.ClaimedAt != 9_500 {
		t.Fatalf("expected lease change to write ClaimedAt=9500, got %+v", recLease27)
	}

	// Unleased legacy claims (nil/empty LeaseID or Generation) must stamp a fresh ClaimedAt.
	clock.Set(11_000)
	bLegacy1 := homeBundleFixture()
	bLegacy1.BuilderIdentity = &RuntimeUserIdentity{
		OwnerUID:    "uid-bob",
		BuilderSlug: "bob",
	}
	if err := WriteBundleUserClaim(h.d, bLegacy1); err != nil {
		t.Fatal(err)
	}
	clock.Set(12_500)
	if err := WriteBundleUserClaim(h.d, bLegacy1); err != nil {
		t.Fatal(err)
	}
	recLegacy := ParseUserClaimRecord([]byte(h.afs.files[claimPath].content))
	if recLegacy == nil || recLegacy.ClaimedAt != 12_500 {
		t.Fatalf("expected unleased legacy claim to refresh ClaimedAt=12500, got %+v", recLegacy)
	}
}

func TestHoldNormalOpenClawAllowsHeldMigrationTarget(t *testing.T) {
	cases := []struct {
		name       string
		holdStatus int
		holdBody   string
		statusCode int
		statusBody string
		wantErr    string
	}{
		{
			name:       "held pre-cutover target with completionStarted=false is allowed",
			holdStatus: http.StatusConflict,
			holdBody:   `{"error":"surge OpenClaw process gate is owned by a migration"}`,
			statusCode: http.StatusOK,
			statusBody: `{"version":1,"podUid":"vm-4242","role":"target","mode":"held","phase":"held","migrationId":"mig-builder-activate-gw-g26","slug":"alice","targetPodUid":"vm-4242","completionStarted":false}`,
		},
		{
			name:       "held pre-cutover target without completionStarted field is allowed",
			holdStatus: http.StatusConflict,
			holdBody:   `{"error":"surge OpenClaw process gate is owned by a migration"}`,
			statusCode: http.StatusOK,
			statusBody: `{"version":1,"podUid":"vm-4242","role":"target","mode":"held","phase":"held","migrationId":"mig-builder-activate-gw-g26","slug":"alice","targetPodUid":"vm-4242"}`,
		},
		{
			name:       "permitted running target is rejected",
			holdStatus: http.StatusConflict,
			holdBody:   `{"error":"surge OpenClaw process gate is owned by a migration"}`,
			statusCode: http.StatusOK,
			statusBody: `{"version":1,"podUid":"vm-4242","role":"target","mode":"permitted","phase":"running","migrationId":"mig-builder-activate-gw-g26","slug":"alice","targetPodUid":"vm-4242","completionStarted":true}`,
			wantErr:    "surge OpenClaw process gate is owned by a migration",
		},
		{
			name:       "completing target is rejected",
			holdStatus: http.StatusConflict,
			holdBody:   `{"error":"surge OpenClaw process gate is owned by a migration"}`,
			statusCode: http.StatusOK,
			statusBody: `{"version":1,"podUid":"vm-4242","role":"target","mode":"held","phase":"completing","migrationId":"mig-builder-activate-gw-g26","slug":"alice","targetPodUid":"vm-4242","completionStarted":true}`,
			wantErr:    "surge OpenClaw process gate is owned by a migration",
		},
		{
			name:       "target with completionStarted=true is rejected",
			holdStatus: http.StatusConflict,
			holdBody:   `{"error":"surge OpenClaw process gate is owned by a migration"}`,
			statusCode: http.StatusOK,
			statusBody: `{"version":1,"podUid":"vm-4242","role":"target","mode":"held","phase":"held","migrationId":"mig-builder-activate-gw-g26","slug":"alice","targetPodUid":"vm-4242","completionStarted":true}`,
			wantErr:    "surge OpenClaw process gate is owned by a migration",
		},
		{
			name:       "held source is rejected",
			holdStatus: http.StatusConflict,
			holdBody:   `{"error":"surge OpenClaw process gate is owned by a migration"}`,
			statusCode: http.StatusOK,
			statusBody: `{"version":1,"podUid":"vm-4242","role":"source","mode":"held","phase":"held","migrationId":"mig-builder-activate-gw-g26","slug":"alice","targetPodUid":"vm-other"}`,
			wantErr:    "surge OpenClaw process gate is owned by a migration",
		},
		{
			name:       "other hold-normal error is returned unchanged",
			holdStatus: http.StatusConflict,
			holdBody:   `{"error":"openclaw stop timed out"}`,
			statusCode: http.StatusOK,
			statusBody: `{"version":1,"podUid":"vm-4242","role":"target","mode":"held","phase":"held","migrationId":"mig-builder-activate-gw-g26","slug":"alice","targetPodUid":"vm-4242","completionStarted":false}`,
			wantErr:    "openclaw stop timed out",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var actions []string
			client, _ := newPipeHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				var req struct {
					Action string `json:"action"`
				}
				_ = json.Unmarshal(b, &req)
				actions = append(actions, req.Action)
				w.Header().Set("content-type", "application/json")
				if req.Action == "status" {
					w.WriteHeader(tc.statusCode)
					_, _ = w.Write([]byte(tc.statusBody))
					return
				}
				w.WriteHeader(tc.holdStatus)
				_, _ = w.Write([]byte(tc.holdBody))
			}))
			err := holdNormalOpenClawWithClient(context.Background(), client)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v (actions=%v)", err, actions)
				}
				if !reflect.DeepEqual(actions, []string{"hold-normal", "status"}) {
					t.Fatalf("expected hold-normal then status, got %v", actions)
				}
			} else if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("expected error %q, got %v (actions=%v)", tc.wantErr, err, actions)
			}
		})
	}
}

func TestWriteBundleUserClaimRemovesPrelaunchAnchorsOnGatewayMove(t *testing.T) {
	clock := newAtomicClock(1_000)
	gen9 := int64(9)
	bOld := homeBundleFixture()
	bOld.GatewayID = "bob-m-8a12aca3"
	bOld.BuilderIdentity = &RuntimeUserIdentity{
		OwnerUID:    "uid-bob",
		BuilderSlug: "bob",
		LeaseID:     "lease-9",
		Generation:  &gen9,
	}
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bOld, nil) }, clock, nil, nil, nil, "")
	openclawDir := "/srv/octogee/volumes/data/.openclaw"
	anchorRoot := openclawDir + "/.octogee-prelaunch-anchors"
	staleDir := anchorRoot + "/held-abc123"
	detachedAnchorFile := staleDir + "/octogee-bob-coach.sqlite"
	liveAnchorFile := staleDir + "/octogee-bob-proj-live-coach.sqlite"
	orphanAnchorFile := anchorRoot + "/held-orphan1/octogee-bob-proj-orphan-coach.sqlite"
	junkFile := anchorRoot + "/stray.tmp"

	if err := WriteBundleUserClaim(h.d, bOld); err != nil {
		t.Fatal(err)
	}
	// Detached agent: agents/octogee-bob-coach exists with NO openclaw-agent.sqlite (sole remaining anchor).
	if err := h.d.Fs.Mkdir(openclawDir + "/agents/octogee-bob-coach/agent"); err != nil {
		t.Fatal(err)
	}
	// Live agent: agents/octogee-bob-proj-live-coach/agent/openclaw-agent.sqlite EXISTS (held anchor is stale).
	if err := h.d.Fs.WriteFile(openclawDir+"/agents/octogee-bob-proj-live-coach/agent/openclaw-agent.sqlite", "live-db", 0o600); err != nil {
		t.Fatal(err)
	}
	// Populate held anchors (detached, live, orphan) and non-held junk.
	for _, dir := range []string{staleDir, anchorRoot + "/held-orphan1"} {
		if err := h.d.Fs.Mkdir(dir); err != nil {
			t.Fatal(err)
		}
	}
	for file, content := range map[string]string{
		detachedAnchorFile: "detached-sole-anchor",
		liveAnchorFile:     "stale-live-anchor",
		orphanAnchorFile:   "orphan-anchor",
		junkFile:           "junk",
	} {
		if err := h.d.Fs.WriteFile(file, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Same gateway claim update must keep all prelaunch anchors intact.
	clock.Set(2_000)
	gen10 := int64(10)
	bSameGw := homeBundleFixture()
	bSameGw.GatewayID = "bob-m-8a12aca3"
	bSameGw.BuilderIdentity = &RuntimeUserIdentity{
		OwnerUID:    "uid-bob",
		BuilderSlug: "bob",
		LeaseID:     "lease-10",
		Generation:  &gen10,
	}
	if err := WriteBundleUserClaim(h.d, bSameGw); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{detachedAnchorFile, liveAnchorFile, orphanAnchorFile, junkFile} {
		if got, err := h.d.Fs.ReadFile(f); err != nil || got == nil {
			t.Fatalf("expected same-gateway claim update to keep %s, got (%v, %v)", f, got, err)
		}
	}

	// Moving the home's claim to a new gateway ID must preserve detached sole anchors
	// while pruning stale anchors (live sqlite present / agent dir absent), empty held-* dirs, and junk.
	clock.Set(3_000)
	gen1 := int64(1)
	bNewGw := homeBundleFixture()
	bNewGw.GatewayID = "bob-m-732cd511"
	bNewGw.BuilderIdentity = &RuntimeUserIdentity{
		OwnerUID:    "uid-bob",
		BuilderSlug: "bob",
		LeaseID:     "lease-new-1",
		Generation:  &gen1,
	}
	if err := WriteBundleUserClaim(h.d, bNewGw); err != nil {
		t.Fatal(err)
	}
	if got, err := h.d.Fs.ReadFile(detachedAnchorFile); err != nil || got == nil || *got != "detached-sole-anchor" {
		t.Fatalf("expected gateway move to preserve detached sole anchor %s, got (%v, %v)", detachedAnchorFile, got, err)
	}
	for _, removed := range []string{liveAnchorFile, orphanAnchorFile, junkFile} {
		if got, err := h.d.Fs.ReadFile(removed); err != nil || got != nil {
			t.Fatalf("expected gateway move to remove %s, got (%v, %v)", removed, got, err)
		}
	}
	if entries, err := h.d.Fs.ReadDir(anchorRoot); err != nil || len(entries) != 1 || entries[0] != "held-abc123" {
		t.Fatalf("expected only held-abc123 remaining in %s, got (%v, %v)", anchorRoot, entries, err)
	}

	// Once the detached agent gets a live openclaw-agent.sqlite, the next move prunes everything including .octogee-prelaunch-anchors.
	if err := h.d.Fs.WriteFile(openclawDir+"/agents/octogee-bob-coach/agent/openclaw-agent.sqlite", "live-now", 0o600); err != nil {
		t.Fatal(err)
	}
	clock.Set(4_000)
	bThirdGw := homeBundleFixture()
	bThirdGw.GatewayID = "bob-m-9999aaaa"
	bThirdGw.BuilderIdentity = &RuntimeUserIdentity{
		OwnerUID:    "uid-bob",
		BuilderSlug: "bob",
		LeaseID:     "lease-new-2",
		Generation:  &gen1,
	}
	if err := WriteBundleUserClaim(h.d, bThirdGw); err != nil {
		t.Fatal(err)
	}
	if got, err := h.d.Fs.ReadFile(detachedAnchorFile); err != nil || got != nil {
		t.Fatalf("expected move after live sqlite restored to remove %s, got (%v, %v)", detachedAnchorFile, got, err)
	}
	if entries, err := h.d.Fs.ReadDir(anchorRoot); err != nil || len(entries) != 0 {
		t.Fatalf("expected .octogee-prelaunch-anchors removed once empty, got (%v, %v)", entries, err)
	}

	// Verify real osAgentFs pruning preserves detached sole anchors, prunes stale/junk/symlinks,
	// and removes empty directories cleanly.
	tmpDir := t.TempDir()
	realOpenClaw := filepath.Join(tmpDir, ".openclaw")
	realRoot := filepath.Join(realOpenClaw, ".octogee-prelaunch-anchors")
	realHeldKeep := filepath.Join(realRoot, "held-keep01")
	realHeldKeep2 := filepath.Join(realRoot, "held-12345")
	realHeldDrop := filepath.Join(realRoot, "held-drop01")
	realHeldBadName := filepath.Join(realRoot, "held-notnumeric1")
	for _, d := range []string{
		filepath.Join(realOpenClaw, "agents", "octogee-bob-coach", "agent"),
		filepath.Join(realOpenClaw, "agents", "octogee-bob-proj-app-coach", "agent"),
		filepath.Join(realOpenClaw, "agents", "octogee-bob-proj-symlink-coach", "agent"),
		filepath.Join(realOpenClaw, "agents", "octogee-bob-proj-fileagent-coach"),
		realHeldKeep,
		realHeldKeep2,
		realHeldDrop,
		realHeldBadName,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	realKeepFile := filepath.Join(realHeldKeep, "octogee-bob-coach.sqlite")
	realKeepFile2 := filepath.Join(realHeldKeep2, "octogee-bob-coach.sqlite")
	realSymAnchor := filepath.Join(realHeldKeep, "octogee-bob-proj-symlink-coach.sqlite")
	realFileDirAnchor := filepath.Join(realHeldDrop, "octogee-bob-proj-filedir-coach.sqlite")
	realFileAgentAnchor := filepath.Join(realHeldKeep, "octogee-bob-proj-fileagent-coach.sqlite")
	realBadNameAnchor := filepath.Join(realHeldBadName, "octogee-bob-coach.sqlite")
	realLiveDB := filepath.Join(realOpenClaw, "agents", "octogee-bob-proj-app-coach", "agent", "openclaw-agent.sqlite")
	realDropFile := filepath.Join(realHeldDrop, "octogee-bob-proj-app-coach.sqlite")
	realSymLink := filepath.Join(realRoot, "held-symlink")
	realJunk := filepath.Join(realRoot, "junk")
	// Regular file at agents/<id> and at agents/<id>/agent (must NOT fail with ENOTDIR).
	realFileDir := filepath.Join(realOpenClaw, "agents", "octogee-bob-proj-filedir-coach")
	realFileAgent := filepath.Join(realOpenClaw, "agents", "octogee-bob-proj-fileagent-coach", "agent")
	for f, b := range map[string]string{
		realKeepFile:        "keep-1",
		realKeepFile2:       "keep-2",
		realSymAnchor:       "keep-symlink-live",
		realFileDirAnchor:   "drop-file-dir",
		realFileAgentAnchor: "drop-file-agent",
		realBadNameAnchor:   "drop-bad-name",
		realLiveDB:          "live",
		realDropFile:        "drop",
		realJunk:            "junk",
		realFileDir:         "not-a-dir",
		realFileAgent:       "not-a-dir",
	} {
		if err := os.WriteFile(f, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realLiveDB, realSymLink); err != nil {
		t.Fatal(err)
	}
	// Symlink at openclaw-agent.sqlite must NOT count as a live regular DB, so held anchor is preserved.
	if err := os.Symlink(realLiveDB, filepath.Join(realOpenClaw, "agents", "octogee-bob-proj-symlink-coach", "agent", "openclaw-agent.sqlite")); err != nil {
		t.Fatal(err)
	}
	realFs := osAgentFs{}
	if err := prunePrelaunchAnchorsOnGatewayMove(realFs, realOpenClaw); err != nil {
		t.Fatalf("prunePrelaunchAnchorsOnGatewayMove(real) = %v", err)
	}
	for _, kept := range []string{realKeepFile, realKeepFile2, realSymAnchor, realFileAgentAnchor} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s preserved on real fs, stat err = %v", kept, err)
		}
	}
	for _, gone := range []string{realDropFile, realFileDirAnchor, realHeldDrop, realBadNameAnchor, realHeldBadName, realSymLink, realJunk} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s removed on real fs, lstat err = %v", gone, err)
		}
	}
	if _, err := os.Stat(realLiveDB); err != nil {
		t.Fatalf("expected live db %s untouched, stat err = %v", realLiveDB, err)
	}

	// Missing .octogee-prelaunch-anchors on gateway move returns nil cleanly.
	if err := prunePrelaunchAnchorsOnGatewayMove(realFs, filepath.Join(t.TempDir(), ".openclaw")); err != nil {
		t.Fatalf("prunePrelaunchAnchorsOnGatewayMove(missing) = %v", err)
	}
}

func TestObserveVmImagesIncludesAgentContainer(t *testing.T) {
	imgID := "sha256:" + strings.Repeat("a", 64)
	agentID := "sha256:" + strings.Repeat("b", 64)
	gwDigest := "us-central1-docker.pkg.dev/octogee/octogee-gateway-runtime/octogee-gateway-builder@sha256:" + strings.Repeat("1", 64)
	edgeDigest := "us-central1-docker.pkg.dev/octogee/octogee-gateway-runtime/gateway-edge@sha256:" + strings.Repeat("2", 64)
	agentDigest := "us-central1-docker.pkg.dev/octogee/octogee-gateway-runtime/octogee-gateway-builder@sha256:" + strings.Repeat("3", 64)

	includeAgent := true
	eng := newFakeDocker()
	eng.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		switch {
		case method == http.MethodGet && reqPath == "/containers/octogee-gateway/json":
			return &DockerResponse{Status: 200, Body: map[string]any{"Id": "gw", "Image": imgID, "State": map[string]any{"Running": true}, "Config": map[string]any{"Image": gwDigest}}}, true, nil
		case method == http.MethodGet && reqPath == "/containers/octogee-gateway-edge/json":
			return &DockerResponse{Status: 200, Body: map[string]any{"Id": "edge", "Image": imgID, "State": map[string]any{"Running": true}, "Config": map[string]any{"Image": edgeDigest}}}, true, nil
		case method == http.MethodGet && reqPath == "/containers/"+AgentContainer+"/json":
			if !includeAgent {
				return &DockerResponse{Status: 404, Body: map[string]any{"message": "not found"}}, true, nil
			}
			return &DockerResponse{Status: 200, Body: map[string]any{"Id": "agent", "Image": agentID, "State": map[string]any{"Running": true}, "Config": map[string]any{"Image": agentDigest}}}, true, nil
		case method == http.MethodGet && strings.Contains(reqPath, strings.ReplaceAll(imgID, ":", "%3A")):
			return &DockerResponse{Status: 200, Body: map[string]any{"RepoDigests": []string{gwDigest, edgeDigest}}}, true, nil
		case method == http.MethodGet && strings.Contains(reqPath, strings.ReplaceAll(agentID, ":", "%3A")):
			return &DockerResponse{Status: 200, Body: map[string]any{"RepoDigests": []string{agentDigest}}}, true, nil
		}
		return nil, false, nil
	}

	sample, err := ObserveVmImages(context.Background(), eng)
	if err != nil {
		t.Fatalf("ObserveVmImages failed: %v", err)
	}
	if sample.Agent == nil || sample.Agent.Name != "agent" || !sample.Agent.Running || sample.Agent.ImageReference != agentDigest || len(sample.Agent.Digests) != 1 || sample.Agent.Digests[0] != agentDigest {
		t.Fatalf("expected agent image observation, got %+v", sample.Agent)
	}

	includeAgent = false
	withoutAgent, err := ObserveVmImages(context.Background(), eng)
	if err != nil {
		t.Fatalf("ObserveVmImages without agent container failed: %v", err)
	}
	if withoutAgent.Agent != nil {
		t.Fatalf("expected nil agent image when container absent, got %+v", withoutAgent.Agent)
	}

	eng.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		switch {
		case method == http.MethodGet && reqPath == "/containers/octogee-gateway/json":
			return &DockerResponse{Status: 200, Body: map[string]any{"Id": "gw", "Image": imgID, "State": map[string]any{"Running": true}, "Config": map[string]any{"Image": gwDigest}}}, true, nil
		case method == http.MethodGet && reqPath == "/containers/octogee-gateway-edge/json":
			return &DockerResponse{Status: 200, Body: map[string]any{"Id": "edge", "Image": imgID, "State": map[string]any{"Running": true}, "Config": map[string]any{"Image": edgeDigest}}}, true, nil
		case method == http.MethodGet && reqPath == "/containers/"+AgentContainer+"/json":
			return &DockerResponse{Status: 500, Body: map[string]any{"message": "daemon error"}}, true, nil
		case method == http.MethodGet && strings.Contains(reqPath, strings.ReplaceAll(imgID, ":", "%3A")):
			return &DockerResponse{Status: 200, Body: map[string]any{"RepoDigests": []string{gwDigest, edgeDigest}}}, true, nil
		}
		return nil, false, nil
	}
	if _, err := ObserveVmImages(context.Background(), eng); err == nil {
		t.Fatal("expected Docker 500 inspecting agent container to fail ObserveVmImages")
	}
}

func TestWriteTokensSplitsUIDsAndEnsureSudoPrivilegeMode(t *testing.T) {
	h := newAgentHarness(nil, nil, nil, nil, nil, "")
	h.d.SudoModeFile = h.d.StateRoot + "/run-octogee/allow-passwordless-sudo"
	h.d.BuilderIdentityFile = h.d.StateRoot + "/run-octogee/builder-identity.json"
	b := homeBundleFixture()

	if err := WriteTokens(t.Context(), h.d, b); err != nil {
		t.Fatalf("WriteTokens failed: %v", err)
	}
	lastChown := func(p string) (int, int, bool) {
		for i := len(h.afs.chownCalls) - 1; i >= 0; i-- {
			if h.afs.chownCalls[i].path == p {
				return h.afs.chownCalls[i].uid, h.afs.chownCalls[i].gid, true
			}
		}
		return 0, 0, false
	}

	// k8s-api-token is mounted only by gateway-edge (999:998).
	k8sDir := h.d.StateRoot + "/tokens/k8s-api-token"
	k8sFile := k8sDir + "/token"
	if uid, gid, ok := lastChown(k8sFile); !ok || uid != GatewayUID || gid != EdgeGID || h.afs.chmods[k8sFile] != 0o600 {
		t.Fatalf("k8s-api-token file owner/mode = (%d:%d ok=%v mode=%o), want %d:%d 0600", uid, gid, ok, h.afs.chmods[k8sFile], GatewayUID, EdgeGID)
	}
	if uid, gid, ok := lastChown(k8sDir); !ok || uid != GatewayUID || gid != EdgeGID || h.afs.chmods[k8sDir] != 0o700 {
		t.Fatalf("k8s-api-token dir owner/mode = (%d:%d ok=%v mode=%o), want %d:%d 0700", uid, gid, ok, h.afs.chmods[k8sDir], GatewayUID, EdgeGID)
	}
	// gateway-broker-sa-token is mounted only by gateway (UID 999:999).
	gwDir := h.d.StateRoot + "/tokens/gateway-broker-sa-token"
	gwFile := gwDir + "/token"
	if uid, gid, ok := lastChown(gwFile); !ok || uid != GatewayUID || gid != GatewayGID || h.afs.chmods[gwFile] != 0o600 {
		t.Fatalf("gateway-broker-sa-token file owner/mode = (%d:%d ok=%v mode=%o), want %d:%d 0600", uid, gid, ok, h.afs.chmods[gwFile], GatewayUID, GatewayGID)
	}

	// EnsureSudoPrivilegeMode defaults to disabled (step-up required) and writes builder-identity.json.
	if err := EnsureSudoPrivilegeMode(h.d, b); err != nil {
		t.Fatalf("EnsureSudoPrivilegeMode(false): %v", err)
	}
	if got, exists := h.afs.files[h.d.SudoModeFile]; !exists || got.content != "false\n" {
		t.Fatalf("sudo-mode default = (%v, %+v), want false", exists, got)
	}
	identFile, identExists := h.afs.files[h.d.BuilderIdentityFile]
	uid, gid, hasIdentChown := lastChown(h.d.BuilderIdentityFile)
	if !identExists || !hasIdentChown || uid != 0 || gid != 0 || h.afs.chmods[h.d.BuilderIdentityFile] != 0o644 {
		t.Fatalf("builder-identity.json metadata unexpected: exists=%v chown=(%d:%d %v) mode=%o", identExists, uid, gid, hasIdentChown, h.afs.chmods[h.d.BuilderIdentityFile])
	}
	var identDoc map[string]string
	if err := json.Unmarshal([]byte(identFile.content), &identDoc); err != nil {
		t.Fatalf("unmarshal builder-identity.json: %v", err)
	}
	if identDoc["octogeeApiUrl"] != "http://10.128.9.9:3001" || identDoc["gatewayId"] != "b-x" || identDoc["ownerUid"] != "uid-bob" {
		t.Fatalf("builder-identity.json = %+v", identDoc)
	}

	// Opt-in allowPasswordlessSudo=true sets mode=true (0644 root:root).
	b.AllowPasswordlessSudo = true
	if err := EnsureSudoPrivilegeMode(h.d, b); err != nil {
		t.Fatalf("EnsureSudoPrivilegeMode(true): %v", err)
	}
	gotTrue, exists := h.afs.files[h.d.SudoModeFile]
	modeUID, modeGID, hasModeChown := lastChown(h.d.SudoModeFile)
	if !exists || gotTrue.content != "true\n" || !hasModeChown || modeUID != 0 || modeGID != 0 || h.afs.chmods[h.d.SudoModeFile] != 0o644 {
		t.Fatalf("sudo-mode opt-in = (exists=%v uid=%d gid=%d mode=%o content=%q)", exists, modeUID, modeGID, h.afs.chmods[h.d.SudoModeFile], gotTrue.content)
	}

	// Toggling back to false flips mode back to false.
	b.AllowPasswordlessSudo = false
	if err := EnsureSudoPrivilegeMode(h.d, b); err != nil {
		t.Fatalf("EnsureSudoPrivilegeMode(revoked): %v", err)
	}
	if got, exists := h.afs.files[h.d.SudoModeFile]; !exists || got.content != "false\n" {
		t.Fatalf("sudo-mode revoked = (%v, %+v), want false", exists, got)
	}

	// SyncDesktopVNCAuth mirrors host 1000:1000 VNC password into 999:999 0400 gateway auth dir and tracks rotations.
	h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
	h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
	h.afs.files[desktopPasswordFixture] = fakeAgentFile{content: "AbCd1234\n", mode: 0o600}
	if err := SyncDesktopVNCAuth(t.Context(), h.d); err != nil {
		t.Fatalf("SyncDesktopVNCAuth initial: %v", err)
	}
	mirroredPath := gatewayDesktopAuthDir("/srv/octogee") + "/password"
	vncUID, vncGID, hasVNCChown := lastChown(mirroredPath)
	if got, exists := h.afs.files[mirroredPath]; !exists || got.content != "AbCd1234\n" || !hasVNCChown || vncUID != GatewayUID || vncGID != GatewayGID || h.afs.chmods[mirroredPath] != 0o400 {
		t.Fatalf("mirrored VNC password = (exists=%v uid=%d gid=%d mode=%o content=%q)", exists, vncUID, vncGID, h.afs.chmods[mirroredPath], got.content)
	}
	h.afs.files[desktopPasswordFixture] = fakeAgentFile{content: "Rotated99\n", mode: 0o600}
	if err := SyncDesktopVNCAuth(t.Context(), h.d); err != nil {
		t.Fatalf("SyncDesktopVNCAuth rotated: %v", err)
	}
	if got := h.afs.files[mirroredPath]; got.content != "Rotated99\n" {
		t.Fatalf("rotated VNC password = %q, want Rotated99", got.content)
	}

	// Matching content with wrong ownership or looser mode must still be repaired without rewriting.
	h.afs.chmods[mirroredPath] = 0o644
	h.afs.chownCalls = append(h.afs.chownCalls, struct {
		path     string
		uid, gid int
	}{path: mirroredPath, uid: 1000, gid: 1000})
	writes := 0
	h.afs.writeHook = func(p, _ string, _ os.FileMode) {
		if p == mirroredPath {
			writes++
		}
	}
	if err := SyncDesktopVNCAuth(t.Context(), h.d); err != nil {
		t.Fatalf("SyncDesktopVNCAuth repair: %v", err)
	}
	h.afs.writeHook = nil
	if writes != 0 {
		t.Fatalf("expected matching content not to be rewritten, got %d writes", writes)
	}
	if uid, gid, ok := lastChown(mirroredPath); !ok || uid != GatewayUID || gid != GatewayGID || h.afs.chmods[mirroredPath] != 0o400 {
		t.Fatalf("repaired VNC password owner/mode = (%d:%d ok=%v mode=%o), want %d:%d 0400", uid, gid, ok, h.afs.chmods[mirroredPath], GatewayUID, GatewayGID)
	}
}

func TestEnsureVolumesTightensEmptyDirFrom0770To0700(t *testing.T) {
	h := newAgentHarness(nil, nil, nil, nil, nil, "")
	vol := GatewayVmRuntimeVolume{Name: "shared-dir", Kind: "emptyDir"}
	dir, err := VolumeHostPath(h.d.StateRoot, vol)
	if err != nil {
		t.Fatal(err)
	}

	sharedBundle := &GatewayVmRuntimeBundle{
		GatewayID: "b-x",
		Volumes:   []GatewayVmRuntimeVolume{vol},
		Containers: []GatewayVmRuntimeContainer{
			{Name: "gateway", Mounts: []GatewayVmRuntimeMount{{Volume: vol.Name, MountPath: "/shared"}}},
			{Name: "gateway-edge", Mounts: []GatewayVmRuntimeMount{{Volume: vol.Name, MountPath: "/shared"}}},
		},
	}
	if err := EnsureVolumes(t.Context(), h.d, sharedBundle, "vm-1"); err != nil {
		t.Fatalf("EnsureVolumes shared: %v", err)
	}
	if got := h.afs.chmods[dir]; got != os.ModeSetgid|0o770 {
		t.Fatalf("shared emptyDir mode = %v, want %v", got, os.ModeSetgid|0o770)
	}

	singleBundle := &GatewayVmRuntimeBundle{
		GatewayID: "b-x",
		Volumes:   []GatewayVmRuntimeVolume{vol},
		Containers: []GatewayVmRuntimeContainer{
			{Name: "gateway", Mounts: []GatewayVmRuntimeMount{{Volume: vol.Name, MountPath: "/shared"}}},
		},
	}
	if err := EnsureVolumes(t.Context(), h.d, singleBundle, "vm-1"); err != nil {
		t.Fatalf("EnsureVolumes single-owner: %v", err)
	}
	if got := h.afs.chmods[dir]; got != 0o700 {
		t.Fatalf("tightened emptyDir mode = %o, want 0700", got)
	}
	var foundDir bool
	var dirUID, dirGID int
	for i := len(h.afs.chownCalls) - 1; i >= 0; i-- {
		if h.afs.chownCalls[i].path == dir {
			dirUID, dirGID, foundDir = h.afs.chownCalls[i].uid, h.afs.chownCalls[i].gid, true
			break
		}
	}
	if !foundDir || dirUID != GatewayUID || dirGID != GatewayGID {
		t.Fatalf("tightened emptyDir owner = (%d:%d ok=%v), want %s %d:%d", dirUID, dirGID, foundDir, dir, GatewayUID, GatewayGID)
	}
}

type failVolumeMkdirFs struct {
	AgentFs
	fail bool
}

func (f *failVolumeMkdirFs) Mkdir(p string) error {
	if f.fail && strings.Contains(p, "/volumes/") {
		return errors.New("simulated volume mkdir failure")
	}
	return f.AgentFs.Mkdir(p)
}

func TestConvergeOnceRevokesPasswordlessSudoDespiteEnsureVolumesFailure(t *testing.T) {
	b := homeBundleFixture()
	b.AllowPasswordlessSudo = true
	h := newAgentHarness(func() (int, any) {
		return 200, map[string]any{"bundle": b}
	}, nil, nil, nil, nil, "")
	h.d.SudoModeFile = h.d.StateRoot + "/run-octogee/allow-passwordless-sudo"
	h.d.BuilderIdentityFile = h.d.StateRoot + "/run-octogee/builder-identity.json"
	wrappedFs := &failVolumeMkdirFs{AgentFs: h.d.Fs}
	h.d.Fs = wrappedFs

	state, err := ConvergeOnce(t.Context(), h.d, VmAgentState{}, nil, nil)
	if err != nil {
		t.Fatalf("initial ConvergeOnce(allow=true) failed: %v", err)
	}
	if got := h.afs.files[h.d.SudoModeFile].content; got != "true\n" {
		t.Fatalf("initial sudo mode = %q, want true", got)
	}

	// Revoke passwordless sudo while EnsureVolumes fails: revocation must still take effect.
	b.Version = "v2"
	b.AllowPasswordlessSudo = false
	wrappedFs.fail = true
	if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err == nil || !strings.Contains(err.Error(), "simulated volume mkdir failure") {
		t.Fatalf("expected volume mkdir failure, got %v", err)
	}
	if got := h.afs.files[h.d.SudoModeFile].content; got != "false\n" {
		t.Fatalf("revoked sudo mode after EnsureVolumes error = %q, want false", got)
	}

	// Re-enabling while EnsureVolumes is still failing must not prematurely re-grant sudo.
	b.Version = "v3"
	b.AllowPasswordlessSudo = true
	if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err == nil {
		t.Fatal("expected volume mkdir failure on re-enable")
	}
	if got := h.afs.files[h.d.SudoModeFile].content; got != "false\n" {
		t.Fatalf("sudo mode after failed enable = %q, want false", got)
	}
}

func TestVolumeOwnerIDsAllConsumerCombinations(t *testing.T) {
	parsePlannedIdentity := func(t *testing.T, spec DockerContainerSpec) (uid, gid int, groups []int) {
		t.Helper()
		parts := strings.Split(spec.Config.User, ":")
		if len(parts) != 2 {
			t.Fatalf("unexpected User %q for %s", spec.Config.User, spec.Name)
		}
		var err error
		if uid, err = strconv.Atoi(parts[0]); err != nil {
			t.Fatalf("parse uid %q: %v", parts[0], err)
		}
		if gid, err = strconv.Atoi(parts[1]); err != nil {
			t.Fatalf("parse gid %q: %v", parts[1], err)
		}
		for _, g := range spec.Config.HostConfig.GroupAdd {
			parsed, err := strconv.Atoi(g)
			if err != nil {
				t.Fatalf("parse GroupAdd %q: %v", g, err)
			}
			groups = append(groups, parsed)
		}
		return uid, gid, groups
	}
	posixAllows := func(cUID, cGID int, cGroups []int, dirUID, dirGID int, mode, wantBits os.FileMode) bool {
		if cUID == dirUID {
			return (mode>>6)&wantBits == wantBits
		}
		if cGID == dirGID || slices.Contains(cGroups, dirGID) {
			return (mode>>3)&wantBits == wantBits
		}
		return mode&wantBits == wantBits
	}
	posixAnyBits := func(cUID, cGID int, cGroups []int, dirUID, dirGID int, mode, maskBits os.FileMode) bool {
		if cUID == dirUID {
			return (mode>>6)&maskBits != 0
		}
		if cGID == dirGID || slices.Contains(cGroups, dirGID) {
			return (mode>>3)&maskBits != 0
		}
		return mode&maskBits != 0
	}

	consumers := []string{"gateway", "gateway-edge", GatewayDesktopNodeContainer}
	for _, desktop := range []string{"omarchy", "x11"} {
		for mask := 1; mask < 1<<len(consumers); mask++ {
			b := bundleFixture()
			b.Init = nil
			b.Desktop = strPtr(desktop)
			b.Volumes = []GatewayVmRuntimeVolume{
				{Name: "target-vol", Kind: "emptyDir"},
				{Name: "gw-edge-only", Kind: "emptyDir"},
			}
			b.Containers = []GatewayVmRuntimeContainer{
				{Name: "gateway", Image: "img:gw", Env: map[string]string{}, Mounts: []GatewayVmRuntimeMount{{Volume: "gw-edge-only", MountPath: "/ge"}}},
				{Name: "gateway-edge", Image: "img:edge", Env: map[string]string{}, Mounts: []GatewayVmRuntimeMount{{Volume: "gw-edge-only", MountPath: "/ge"}}},
				{Name: GatewayDesktopNodeContainer, Image: "img:desk", Env: map[string]string{}},
			}
			selected := map[string]bool{}
			for i, name := range consumers {
				if mask&(1<<i) != 0 {
					selected[name] = true
					b.Containers[i].Mounts = append(b.Containers[i].Mounts, GatewayVmRuntimeMount{Volume: "target-vol", MountPath: "/target"})
				}
			}

			plan, err := PlanBundle(b, PlanContext{StateRoot: "/srv/octogee", InstanceID: "4242"})
			if err != nil {
				t.Fatalf("desktop=%s mask=%03b PlanBundle: %v", desktop, mask, err)
			}
			vUID, vGID, dirMode, fileMode := volumeOwnerIDs(b, "target-vol")
			if dirMode&0o007 != 0 || fileMode&0o007 != 0 {
				t.Fatalf("desktop=%s mask=%03b world bits set: dir=%04o file=%04o", desktop, mask, dirMode, fileMode)
			}

			selectedUIDs := map[int]bool{}
			for i, name := range consumers {
				cUID, _, _ := parsePlannedIdentity(t, plan.Services[i])
				if selected[name] {
					selectedUIDs[cUID] = true
				}
			}
			for i, name := range consumers {
				cUID, cGID, cGroups := parsePlannedIdentity(t, plan.Services[i])
				canDir := posixAllows(cUID, cGID, cGroups, vUID, vGID, dirMode, 0o7)
				canFile := posixAllows(cUID, cGID, cGroups, vUID, vGID, fileMode, 0o4)
				if selected[name] {
					if !canDir || !canFile {
						t.Fatalf("desktop=%s mask=%03b consumer %s (%d:%d groups=%v) denied on %d:%d dir=%04o file=%04o", desktop, mask, name, cUID, cGID, cGroups, vUID, vGID, dirMode, fileMode)
					}
				} else if !selectedUIDs[cUID] {
					if posixAnyBits(cUID, cGID, cGroups, vUID, vGID, dirMode, 0o7) || posixAnyBits(cUID, cGID, cGroups, vUID, vGID, fileMode, 0o7) {
						t.Fatalf("desktop=%s mask=%03b non-consumer %s (%d:%d groups=%v) granted access on %d:%d dir=%04o file=%04o", desktop, mask, name, cUID, cGID, cGroups, vUID, vGID, dirMode, fileMode)
					}
				}
			}

			// Both services keep owner-only files in their shared home.
			gUID, gGID, gGroups := parsePlannedIdentity(t, plan.Services[0])
			eUID, eGID, eGroups := parsePlannedIdentity(t, plan.Services[1])
			if !posixAllows(eUID, eGID, eGroups, gUID, EdgeGID, 0o600, 0o6) || !posixAllows(gUID, gGID, gGroups, eUID, EdgeGID, 0o600, 0o6) {
				t.Fatalf("desktop=%s gateway (%d:%d) and edge (%d:%d) cannot use each other's 0600 files", desktop, gUID, gGID, eUID, eGID)
			}

			// Even when all three containers join SharedThreeWayVolumeGID (1998) for a 3-way volume on non-X11:
			// - desktop-node must remain excluded from a separate {gateway, edge}-only volume.
			// - gateway-edge must not receive the desktop's Documents.
			if desktop != "x11" {
				geUID, geGID, geDirMode, geFileMode := volumeOwnerIDs(b, "gw-edge-only")
				dUID, dGID, dGroups := parsePlannedIdentity(t, plan.Services[2])
				if posixAnyBits(dUID, dGID, dGroups, geUID, geGID, geDirMode, 0o7) || posixAnyBits(dUID, dGID, dGroups, geUID, geGID, geFileMode, 0o7) {
					t.Fatalf("mask=%03b desktop-node (%d:%d groups=%v) leaked access to gw-edge-only (%d:%d)", mask, dUID, dGID, dGroups, geUID, geGID)
				}
				if binds := *plan.Services[1].Config.HostConfig.Binds; bindsReach(binds, "/srv/octogee/desktop-home/Documents") {
					t.Fatalf("mask=%03b gateway-edge received Documents: %s", mask, binds)
				}
			}
		}
	}
}

// desktopPasswordFixture holds what the fake desktop service answers with.
const desktopPasswordFixture = "/fixture/desktop-password"

// bindsReach reports whether a bind mounts the path, a parent of it or something inside it.
func bindsReach(binds []string, path string) bool {
	return slices.ContainsFunc(binds, func(bind string) bool {
		host, _, _ := strings.Cut(bind, ":")
		return host == path || strings.HasPrefix(path, host+"/") || strings.HasPrefix(host, path+"/")
	})
}

type hookedAgentFs struct {
	AgentFs
	readFileFn  func(p string) (*string, error)
	readDirFn   func(p string) ([]string, error)
	writeFileFn func(p, content string, mode os.FileMode) error
	lstatFn     func(p string) (fs.FileInfo, error)
	chownFn     func(p string, uid, gid int) error
	chmodFn     func(p string, mode os.FileMode) error
	removeFn    func(p string) error
}

func (f *hookedAgentFs) ReadDir(p string) ([]string, error) {
	if f.readDirFn != nil {
		return f.readDirFn(p)
	}
	return f.AgentFs.ReadDir(p)
}

func (f *hookedAgentFs) ReadFile(p string) (*string, error) {
	if f.readFileFn != nil {
		return f.readFileFn(p)
	}
	return f.AgentFs.ReadFile(p)
}

func (f *hookedAgentFs) WriteFile(p, content string, mode os.FileMode) error {
	if f.writeFileFn != nil {
		return f.writeFileFn(p, content, mode)
	}
	return f.AgentFs.WriteFile(p, content, mode)
}

func (f *hookedAgentFs) Lstat(p string) (fs.FileInfo, error) {
	if f.lstatFn != nil {
		return f.lstatFn(p)
	}
	return f.AgentFs.Lstat(p)
}

func (f *hookedAgentFs) Chown(p string, uid, gid int) error {
	if f.chownFn != nil {
		return f.chownFn(p, uid, gid)
	}
	return f.AgentFs.Chown(p, uid, gid)
}

func (f *hookedAgentFs) Chmod(p string, mode os.FileMode) error {
	if f.chmodFn != nil {
		return f.chmodFn(p, mode)
	}
	return f.AgentFs.Chmod(p, mode)
}

func (f *hookedAgentFs) Remove(p string) error {
	if f.removeFn != nil {
		return f.removeFn(p)
	}
	return f.AgentFs.Remove(p)
}

func TestEnsureSudoPrivilegeModeOrdersIdentityAndMode(t *testing.T) {
	cases := []struct {
		name         string
		initialMode  string
		allow        bool
		wantMode     string
		wantModeFile bool
	}{
		{
			name:         "enabling fails identity write leaves absent mode unset",
			initialMode:  "",
			allow:        true,
			wantModeFile: false,
		},
		{
			name:         "enabling fails identity write keeps false mode",
			initialMode:  "false\n",
			allow:        true,
			wantMode:     "false\n",
			wantModeFile: true,
		},
		{
			name:         "disabling revokes mode before identity write failure",
			initialMode:  "true\n",
			allow:        false,
			wantMode:     "false\n",
			wantModeFile: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newAgentHarness(nil, nil, nil, nil, nil, "")
			h.d.SudoModeFile = h.d.StateRoot + "/run-octogee/allow-passwordless-sudo"
			h.d.BuilderIdentityFile = h.d.StateRoot + "/run-octogee/builder-identity.json"
			if tc.initialMode != "" {
				h.afs.files[h.d.SudoModeFile] = fakeAgentFile{content: tc.initialMode, mode: 0o644}
			}
			h.d.Fs = &hookedAgentFs{
				AgentFs: h.afs,
				writeFileFn: func(p, content string, mode os.FileMode) error {
					if p == h.d.BuilderIdentityFile {
						return errors.New("disk full writing builder-identity")
					}
					return h.afs.WriteFile(p, content, mode)
				},
			}
			b := homeBundleFixture()
			b.AllowPasswordlessSudo = tc.allow

			err := EnsureSudoPrivilegeMode(h.d, b)
			if err == nil || !strings.Contains(err.Error(), "builder-identity") {
				t.Fatalf("expected builder-identity write error, got %v", err)
			}
			got, exists := h.afs.files[h.d.SudoModeFile]
			if exists != tc.wantModeFile {
				t.Fatalf("mode file exists = %v, want %v (content=%q)", exists, tc.wantModeFile, got.content)
			}
			if tc.wantModeFile && got.content != tc.wantMode {
				t.Fatalf("mode file content = %q, want %q", got.content, tc.wantMode)
			}
		})
	}
}

func TestSyncDesktopVNCAuthSerializesConcurrentUpdates(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutateSrc func(afs *fakeAgentFs, src string)
		wantExist bool
		wantVal   string
	}{
		{
			name: "overlapping rotation preserves newer password",
			mutateSrc: func(afs *fakeAgentFs, src string) {
				afs.mu.Lock()
				afs.files[src] = fakeAgentFile{content: "new-pass\n", mode: 0o600}
				afs.mu.Unlock()
			},
			wantExist: true,
			wantVal:   "new-pass\n",
		},
		{
			name: "overlapping deletion does not resurrect stale password",
			mutateSrc: func(afs *fakeAgentFs, src string) {
				afs.mu.Lock()
				delete(afs.files, src)
				afs.mu.Unlock()
			},
			wantExist: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAgentHarness(nil, nil, nil, nil, nil, "")
			srcFile := desktopPasswordFixture
			targetFile := gatewayDesktopAuthDir("/srv/octogee") + "/password"
			h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
			h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
			h.afs.files[srcFile] = fakeAgentFile{content: "old-pass\n", mode: 0o600}

			firstReadDone := make(chan struct{})
			releaseFirst := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
			defer release()
			var srcReads atomic.Int32
			var firstCompleted atomic.Bool
			var secondSawFirstComplete atomic.Bool
			h.d.Fs = &hookedAgentFs{
				AgentFs: h.afs,
				readFileFn: func(p string) (*string, error) {
					val, err := h.afs.ReadFile(p)
					if p == srcFile {
						n := srcReads.Add(1)
						if n == 1 {
							close(firstReadDone)
							<-releaseFirst
						} else if n == 2 {
							secondSawFirstComplete.Store(firstCompleted.Load())
						}
					}
					return val, err
				},
				chmodFn: func(p string, mode os.FileMode) error {
					err := h.afs.Chmod(p, mode)
					if p == targetFile && srcReads.Load() == 1 {
						firstCompleted.Store(true)
					}
					return err
				},
			}

			err1 := make(chan error, 1)
			go func() { err1 <- SyncDesktopVNCAuth(t.Context(), h.d) }()
			<-firstReadDone

			// Mutate source while the first sync is mid-flight, then launch a second sync.
			tc.mutateSrc(h.afs, srcFile)
			secondStarted := make(chan struct{})
			err2 := make(chan error, 1)
			go func() {
				close(secondStarted)
				err2 <- SyncDesktopVNCAuth(t.Context(), h.d)
			}()
			<-secondStarted

			// Before releasing the first caller, the second caller must not have entered ReadFile(srcFile)
			// or completed early.
			if got := srcReads.Load(); got != 1 {
				t.Fatalf("srcReads while first sync holds lock = %d, want 1", got)
			}
			select {
			case err := <-err2:
				t.Fatalf("second SyncDesktopVNCAuth completed concurrently before first released (err=%v)", err)
			default:
			}

			release()
			if err := <-err1; err != nil {
				t.Fatalf("first SyncDesktopVNCAuth: %v", err)
			}
			if err := <-err2; err != nil {
				t.Fatalf("second SyncDesktopVNCAuth: %v", err)
			}
			if !secondSawFirstComplete.Load() {
				t.Fatal("second SyncDesktopVNCAuth entered critical section before first completed targetFile chmod")
			}

			h.afs.mu.Lock()
			got, exists := h.afs.files[targetFile]
			h.afs.mu.Unlock()
			if exists != tc.wantExist {
				t.Fatalf("target exists = %v, want %v (content=%q)", exists, tc.wantExist, got.content)
			}
			if tc.wantExist && got.content != tc.wantVal {
				t.Fatalf("target password = %q, want %q", got.content, tc.wantVal)
			}
		})
	}
}

func TestConvergeOnceAppliesVolumeOwnershipAfterStoppingOldContainers(t *testing.T) {
	t.Run("preserves live volume ownership on pre-stop failure and orders stop before chown before start", func(t *testing.T) {
		b := homeBundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
		h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
		h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
			Running: true,
			Config:  map[string]any{"Image": "old-uid-1000-image", "HostConfig": map[string]any{}},
		}

		var mu sync.Mutex
		var timeline []string
		failVNC := true
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			readFileFn: func(p string) (*string, error) {
				if failVNC && strings.HasPrefix(p, desktopPasswordFixture) {
					return nil, errors.New("simulated VNC auth read failure")
				}
				return h.afs.ReadFile(p)
			},
			chownFn: func(p string, uid, gid int) error {
				if strings.HasPrefix(p, h.d.StateRoot+"/volumes/") || strings.HasSuffix(p, "/desktop-home/Documents") {
					mu.Lock()
					timeline = append(timeline, "chown:"+p)
					mu.Unlock()
				}
				return h.afs.Chown(p, uid, gid)
			},
		}
		h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/octogee-gateway?") {
				mu.Lock()
				timeline = append(timeline, "stop:octogee-gateway")
				mu.Unlock()
			}
			if method == http.MethodPost && reqPath == "/containers/octogee-gateway/start" {
				mu.Lock()
				timeline = append(timeline, "start:octogee-gateway")
				mu.Unlock()
			}
			return nil, false, nil
		}

		// Failure before stopping the old container must leave both container and volume dirs untouched.
		if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err == nil || !strings.Contains(err.Error(), "VNC auth") {
			t.Fatalf("expected VNC auth error, got %v", err)
		}
		if !h.docker.containers["octogee-gateway"].Running || h.docker.containers["octogee-gateway"].Config["Image"] != "old-uid-1000-image" {
			t.Fatalf("expected old container still running after VNC sync failure")
		}
		if len(timeline) != 0 {
			t.Fatalf("expected zero volume chowns or container stops on pre-stop failure, got %v", timeline)
		}

		// Once VNC auth succeeds, old container must be stopped before volume ownership changes,
		// and replacement container must start only after volume ownership converges.
		failVNC = false
		if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
			t.Fatalf("ConvergeOnce after VNC recovery: %v", err)
		}
		firstStop := slices.Index(timeline, "stop:octogee-gateway")
		firstChown := slices.IndexFunc(timeline, func(s string) bool { return strings.HasPrefix(s, "chown:") })
		lastChown := -1
		for i, s := range timeline {
			if strings.HasPrefix(s, "chown:") {
				lastChown = i
			}
		}
		firstStart := slices.Index(timeline, "start:octogee-gateway")
		if firstStop < 0 || firstChown < 0 || firstStart < 0 || !(firstStop < firstChown && lastChown < firstStart) {
			t.Fatalf("unexpected stop/chown/start ordering: %v", timeline)
		}
	})

	t.Run("quiesces running scratch consumers before cold-cache scratch migration on steady tick", func(t *testing.T) {
		b := bundleFixture()
		b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "builder-cache", Kind: "ephemeral"})
		b.Containers[0].Mounts = append(b.Containers[0].Mounts, GatewayVmRuntimeMount{Volume: "builder-cache", MountPath: "/work/cache"})
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")

		var mu sync.Mutex
		var events []string
		h.docker.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodPost && reqPath == "/volumes/create" {
				m := body.(map[string]any)
				name := m["Name"].(string)
				vol := map[string]any{
					"Name":       name,
					"Driver":     m["Driver"],
					"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
					"Labels":     m["Labels"],
					"Options":    map[string]any{},
				}
				h.docker.mu.Lock()
				h.docker.volumes[name] = vol
				h.docker.mu.Unlock()
				return &DockerResponse{Status: 201, Body: vol}, true, nil
			}
			mu.Lock()
			switch {
			case method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/octogee-gateway?"):
				events = append(events, "stop:octogee-gateway")
			case method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasSuffix(reqPath, "/start"):
				events = append(events, "start:scratch-helper")
			case method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasSuffix(reqPath, "/wait"):
				events = append(events, "wait:scratch-helper")
			case method == http.MethodPost && reqPath == "/containers/octogee-gateway/start":
				events = append(events, "start:octogee-gateway")
			}
			mu.Unlock()
			return nil, false, nil
		}

		// Initial converge brings up running containers and populates scratchCache.
		state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatalf("initial ConvergeOnce: %v", err)
		}

		// Simulate an agent restart: containers are steady and running, but scratchCache is empty.
		h.d.scratchCache = ScratchPermissionCache{}
		mu.Lock()
		events = nil
		mu.Unlock()

		state, err = ConvergeOnce(t.Context(), h.d, state, nil, nil)
		if err != nil {
			t.Fatalf("steady ConvergeOnce with cold scratchCache: %v", err)
		}
		mu.Lock()
		coldEvents := append([]string(nil), events...)
		events = nil
		mu.Unlock()
		stopIdx := slices.Index(coldEvents, "stop:octogee-gateway")
		helperStartIdx := slices.Index(coldEvents, "start:scratch-helper")
		helperWaitIdx := slices.Index(coldEvents, "wait:scratch-helper")
		restartIdx := slices.Index(coldEvents, "start:octogee-gateway")
		if stopIdx < 0 || helperStartIdx < 0 || helperWaitIdx < 0 || restartIdx < 0 || !(stopIdx < helperStartIdx && helperStartIdx < helperWaitIdx && helperWaitIdx < restartIdx) {
			t.Fatalf("expected gateway stopped before scratch helper start/completion and restarted after, got %v", coldEvents)
		}
		if !h.docker.containers["octogee-gateway"].Running {
			t.Fatal("expected octogee-gateway running after quiesced scratch migration")
		}

		// Subsequent steady tick with warm scratchCache must not disturb running containers or run helper.
		if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
			t.Fatalf("warm steady ConvergeOnce: %v", err)
		}
		mu.Lock()
		warmEvents := append([]string(nil), events...)
		mu.Unlock()
		if len(warmEvents) != 0 {
			t.Fatalf("expected warm steady tick to skip scratch helper and container restarts, got %v", warmEvents)
		}
	})
}

func TestEnsureVolumesMigratesEmptyDirAndSharedDocuments(t *testing.T) {
	lastChownOf := func(afs *fakeAgentFs, target string) (int, int, bool) {
		for i := len(afs.chownCalls) - 1; i >= 0; i-- {
			if afs.chownCalls[i].path == target {
				return afs.chownCalls[i].uid, afs.chownCalls[i].gid, true
			}
		}
		return 0, 0, false
	}

	t.Run("migrates populated legacy 1000:1000 emptyDir to 999:999 without following symlinks", func(t *testing.T) {
		h := newAgentHarness(nil, nil, nil, nil, nil, "")
		vol := GatewayVmRuntimeVolume{Name: "private-data", Kind: "emptyDir"}
		rootDir, err := VolumeHostPath(h.d.StateRoot, vol)
		if err != nil {
			t.Fatal(err)
		}
		subDir := rootDir + "/nested"
		privFile := subDir + "/secret.json"
		linkPath := rootDir + "/outside-link"
		outsideFile := "/srv/octogee/outside-secret"

		h.afs.dirs[rootDir] = true
		h.afs.dirs[subDir] = true
		h.afs.files[privFile] = fakeAgentFile{content: "data", mode: 0o600}
		h.afs.files[linkPath] = fakeAgentFile{content: outsideFile, mode: 0o777}
		h.afs.files[outsideFile] = fakeAgentFile{content: "keep", mode: 0o600}
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			lstatFn: func(p string) (fs.FileInfo, error) {
				if p == linkPath {
					return fakeFileInfo{name: path.Base(p), mode: os.ModeSymlink | 0o777}, nil
				}
				if p == subDir {
					return fakeFileInfo{name: path.Base(p), mode: os.ModeDir | 0o700, isDir: true}, nil
				}
				return h.afs.Lstat(p)
			},
		}

		b := &GatewayVmRuntimeBundle{
			GatewayID: "b-x",
			Desktop:   strPtr("omarchy"),
			Volumes:   []GatewayVmRuntimeVolume{vol},
			Containers: []GatewayVmRuntimeContainer{
				{Name: "gateway", Mounts: []GatewayVmRuntimeMount{{Volume: vol.Name, MountPath: "/data"}}},
			},
		}
		if err := EnsureVolumes(t.Context(), h.d, b, "vm-1"); err != nil {
			t.Fatalf("EnsureVolumes: %v", err)
		}
		for _, target := range []string{rootDir, subDir, privFile} {
			uid, gid, ok := lastChownOf(h.afs, target)
			if !ok || uid != GatewayUID || gid != GatewayGID {
				t.Fatalf("%s owner = (%d:%d ok=%v), want %d:%d", target, uid, gid, ok, GatewayUID, GatewayGID)
			}
		}
		if got := h.afs.chmods[rootDir]; got != 0o700 {
			t.Fatalf("rootDir mode = %v, want 0700", got)
		}
		for _, untouched := range []string{linkPath, outsideFile} {
			if _, _, ok := lastChownOf(h.afs, untouched); ok {
				t.Fatalf("expected symlink/outside path %s not to be chowned", untouched)
			}
		}

		// Also verify real osAgentFs path uses descriptor-relative MigrateScratchDir without touching symlink targets.
		realRoot := filepath.Join(t.TempDir(), "volumes", "private-data")
		realSub := filepath.Join(realRoot, "nested")
		realFile := filepath.Join(realSub, "secret.json")
		realOutside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.MkdirAll(realSub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(realFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(realOutside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realOutside, filepath.Join(realRoot, "ext-link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(realRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := ensureHostDir(osAgentFs{}, realRoot, os.Getuid(), os.Getgid(), 0o700, true, nil); err != nil {
			t.Fatalf("ensureHostDir(osAgentFs, 0700): %v", err)
		}
		if info, err := os.Stat(realRoot); err != nil {
			t.Fatalf("stat realRoot: %v", err)
		} else if info.Mode().Perm() != 0o700 {
			t.Fatalf("realRoot perm = %04o, want 0700", info.Mode().Perm())
		}
		if info, err := os.Stat(realOutside); err != nil {
			t.Fatalf("stat realOutside: %v", err)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("realOutside mutated via symlink: perm=%04o, want 0600", info.Mode().Perm())
		}
	})

	t.Run("shared Documents on non-X11 sets 999:1999 setgid 02770 and enables bidirectional 0660 access", func(t *testing.T) {
		h := newAgentHarness(nil, nil, nil, nil, nil, "")
		docsDir := h.d.StateRoot + "/desktop-home/Documents"
		subDir := docsDir + "/notes"
		f600 := subDir + "/private.md"
		f644 := subDir + "/draft.md"
		f400 := subDir + "/readonly.md"
		linkPath := docsDir + "/ext-link"

		h.afs.dirs[docsDir] = true
		h.afs.dirs[subDir] = true
		h.afs.files[f600] = fakeAgentFile{content: "a", mode: 0o600}
		h.afs.files[f644] = fakeAgentFile{content: "b", mode: 0o644}
		h.afs.files[f400] = fakeAgentFile{content: "c", mode: 0o400}
		h.afs.files[linkPath] = fakeAgentFile{content: "/etc/hosts", mode: 0o777}
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			lstatFn: func(p string) (fs.FileInfo, error) {
				if p == linkPath {
					return fakeFileInfo{name: path.Base(p), mode: os.ModeSymlink | 0o777}, nil
				}
				if p == subDir {
					return fakeFileInfo{name: path.Base(p), mode: os.ModeDir | 0o700, isDir: true}, nil
				}
				return h.afs.Lstat(p)
			},
		}

		b := bundleFixture()
		b.Desktop = strPtr("omarchy")
		b.Containers = append(b.Containers, GatewayVmRuntimeContainer{
			Name:  GatewayDesktopNodeContainer,
			Image: b.Containers[0].Image,
			Env:   map[string]string{},
		})
		if err := EnsureVolumes(t.Context(), h.d, b, "vm-1"); err != nil {
			t.Fatalf("EnsureVolumes(non-X11 Documents): %v", err)
		}
		for _, target := range []string{docsDir, subDir, f600, f644, f400} {
			uid, gid, ok := lastChownOf(h.afs, target)
			if !ok || uid != GatewayUID || gid != SharedVolumeGID {
				t.Fatalf("%s owner = (%d:%d ok=%v), want %d:%d", target, uid, gid, ok, GatewayUID, SharedVolumeGID)
			}
		}
		if _, _, ok := lastChownOf(h.afs, linkPath); ok {
			t.Fatal("expected symlink inside Documents not to be chowned")
		}
		if got := h.afs.chmods[docsDir]; got != os.ModeSetgid|0o770 {
			t.Fatalf("Documents mode = %v, want %v", got, os.ModeSetgid|0o770)
		}
		if got := h.afs.chmods[subDir]; got != os.ModeSetgid|0o770 {
			t.Fatalf("Documents/notes mode = %v, want %v", got, os.ModeSetgid|0o770)
		}
		for p, want := range map[string]os.FileMode{f600: 0o660, f644: 0o664, f400: 0o440} {
			if got := h.afs.chmods[p]; got != want {
				t.Fatalf("%s mode = %04o, want %04o", p, got, want)
			}
		}

		// Verify planned container GroupAdd and POSIX bidirectional 0660 creation/access
		// between desktop (1000) and gateway (999) in the setgid 02770 999:1999 Documents dir.
		plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
		if err != nil {
			t.Fatalf("PlanBundle: %v", err)
		}
		parseIDs := func(spec DockerContainerSpec) (uid, gid int, groups []int) {
			parts := strings.Split(spec.Config.User, ":")
			uid, _ = strconv.Atoi(parts[0])
			gid, _ = strconv.Atoi(parts[1])
			for _, g := range spec.Config.HostConfig.GroupAdd {
				parsed, err := strconv.Atoi(g)
				if err != nil {
					t.Fatalf("parse GroupAdd %q: %v", g, err)
				}
				groups = append(groups, parsed)
			}
			return uid, gid, groups
		}
		posixRW := func(actorUID, actorGID int, actorGroups []int, fileUID, fileGID int, mode os.FileMode) bool {
			if actorUID == fileUID {
				return (mode>>6)&0o6 == 0o6
			}
			if actorGID == fileGID || slices.Contains(actorGroups, fileGID) {
				return (mode>>3)&0o6 == 0o6
			}
			return mode&0o6 == 0o6
		}
		gwUID, gwGID, gwGroups := parseIDs(plan.Services[0])
		_, _, edgeGroups := parseIDs(plan.Services[1])
		deskUID, deskGID, deskGroups := parseIDs(plan.Services[2])
		if !slices.Contains(gwGroups, SharedVolumeGID) || !slices.Contains(deskGroups, SharedVolumeGID) {
			t.Fatalf("expected both gateway (%v) and desktop (%v) to hold shared GID %d", gwGroups, deskGroups, SharedVolumeGID)
		}
		if slices.Contains(edgeGroups, SharedVolumeGID) {
			t.Fatalf("expected gateway-edge (%v) not to hold shared GID %d", edgeGroups, SharedVolumeGID)
		}
		// Under POSIX setgid (02770) on a directory owned by 999:1999, new files inherit GID 1999.
		_, docGID, _ := lastChownOf(h.afs, docsDir)
		// 1) Desktop (1000:1000, groups=[1999]) creates 0660 file -> owned 1000:1999 0660.
		if !posixRW(gwUID, gwGID, gwGroups, deskUID, docGID, 0o660) {
			t.Fatalf("gateway (%d:%d %v) denied rw on desktop-created 0660 file (%d:%d)", gwUID, gwGID, gwGroups, deskUID, docGID)
		}
		// 2) Gateway (999:999, groups=[1999]) creates 0660 file -> owned 999:1999 0660.
		if !posixRW(deskUID, deskGID, deskGroups, gwUID, docGID, 0o660) {
			t.Fatalf("desktop (%d:%d %v) denied rw on gateway-created 0660 file (%d:%d)", deskUID, deskGID, deskGroups, gwUID, docGID)
		}
		if binds := *plan.Services[1].Config.HostConfig.Binds; bindsReach(binds, "/srv/octogee/desktop-home/Documents") {
			t.Fatalf("gateway-edge received Documents: %s", binds)
		}

		// Verify real osAgentFs shared Documents migration sets POSIX setgid and bidirectional write bits.
		realDocs := filepath.Join(t.TempDir(), "desktop-home", "Documents")
		realSub := filepath.Join(realDocs, "notes")
		realOutside := filepath.Join(t.TempDir(), "outside-doc")
		if err := os.MkdirAll(realSub, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, mode := range map[string]os.FileMode{"a.md": 0o600, "b.md": 0o644, "c.md": 0o400} {
			p := filepath.Join(realSub, name)
			if err := os.WriteFile(p, []byte("x"), mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, mode); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(realOutside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realOutside, filepath.Join(realDocs, "link")); err != nil {
			t.Fatal(err)
		}
		if err := ensureHostDir(osAgentFs{}, realDocs, os.Getuid(), os.Getgid(), 0o770, true, nil); err != nil {
			t.Fatalf("ensureHostDir(osAgentFs, 0770): %v", err)
		}
		checkSetgid := fsSupportsSetgid(t)
		for _, d := range []string{realDocs, realSub} {
			assertSharedDirMode(t, d, checkSetgid)
		}
		for name, want := range map[string]os.FileMode{"a.md": 0o660, "b.md": 0o664, "c.md": 0o440} {
			info, err := os.Stat(filepath.Join(realSub, name))
			if err != nil {
				t.Fatalf("stat %s: %v", name, err)
			}
			if info.Mode().Perm() != want {
				t.Fatalf("%s perm = %04o, want %04o", name, info.Mode().Perm(), want)
			}
		}
		if info, err := os.Stat(realOutside); err != nil {
			t.Fatalf("stat realOutside: %v", err)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("realOutside mutated via Documents symlink: perm=%04o, want 0600", info.Mode().Perm())
		}

		// X11 keeps Documents single-owner 1000:1000 0700 without setgid.
		b.Desktop = strPtr("x11")
		if err := EnsureVolumes(t.Context(), h.d, b, "vm-1"); err != nil {
			t.Fatalf("EnsureVolumes(x11 Documents): %v", err)
		}
		uid, gid, ok := lastChownOf(h.afs, docsDir)
		if !ok || uid != DesktopUID || gid != DesktopGID || h.afs.chmods[docsDir] != 0o700 {
			t.Fatalf("x11 Documents = (%d:%d ok=%v mode=%v), want %d:%d 0700", uid, gid, ok, h.afs.chmods[docsDir], DesktopUID, DesktopGID)
		}
	})
}

func TestConvergeOnceDefersPrivateTokenUIDSwitchUntilOldContainersStop(t *testing.T) {
	lastChownOf := func(afs *fakeAgentFs, target string) (int, int, bool) {
		afs.mu.Lock()
		defer afs.mu.Unlock()
		for i := len(afs.chownCalls) - 1; i >= 0; i-- {
			if afs.chownCalls[i].path == target {
				return afs.chownCalls[i].uid, afs.chownCalls[i].gid, true
			}
		}
		return 0, 0, false
	}
	inspectWithUser := func(docker *fakeDocker) func(context.Context, string, string, any, map[string]string) (*DockerResponse, bool, error) {
		return func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodGet && strings.HasPrefix(reqPath, "/containers/") && strings.HasSuffix(reqPath, "/json") && reqPath != "/containers/octo-gateway-agent/json" {
				parts := strings.Split(strings.TrimSuffix(reqPath, "/json"), "/")
				if len(parts) == 3 {
					name := parts[2]
					docker.mu.Lock()
					c, ok := docker.containers[name]
					docker.mu.Unlock()
					if !ok {
						return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, true, nil
					}
					cfg := map[string]any{
						"Image":  c.Config["Image"],
						"Labels": c.Config["Labels"],
						"User":   c.Config["User"],
					}
					body := map[string]any{
						"Id":     name,
						"Image":  "sha256:" + repeatChar("b", 64),
						"State":  map[string]any{"Running": c.Running, "Paused": c.Paused},
						"Config": cfg,
					}
					if hc, ok := c.Config["HostConfig"].(map[string]any); ok {
						body["HostConfig"] = hc
					}
					return &DockerResponse{Status: 200, Body: body}, true, nil
				}
			}
			return nil, false, nil
		}
	}

	for _, tc := range []struct {
		name        string
		failStage   string
		wantErrText string
	}{
		{name: "image pull failure keeps legacy 1000 token ownership", failStage: "pull", wantErrText: "simulated pull failure"},
		{name: "VNC sync failure keeps legacy 1000 token ownership", failStage: "vnc", wantErrText: "simulated VNC sync failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := homeBundleFixture()
			clock := newAtomicClock(1_000)
			h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, clock, nil, nil, nil, "")
			h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
			h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
			h.afs.files[desktopPasswordFixture] = fakeAgentFile{content: "vnc-pass\n", mode: 0o600}

			// Previous-version gateway and gateway-edge are still running under UID 1000:1000.
			h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
				Running: true,
				Config: map[string]any{
					"Image":      "old-gateway:1000",
					"User":       "1000:1000",
					"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "old-gw", InitSpecLabel: "old-init"},
					"HostConfig": map[string]any{},
				},
			}
			h.docker.containers["octogee-gateway-edge"] = &fakeContainerEntry{
				Running: true,
				Config: map[string]any{
					"Image":      "old-edge:1000",
					"User":       "1000:1000",
					"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "old-edge", InitSpecLabel: "old-init"},
					"HostConfig": map[string]any{},
				},
			}

			failActive := true
			var mu sync.Mutex
			var events []string
			baseInspect := inspectWithUser(h.docker)
			h.docker.override = func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (*DockerResponse, bool, error) {
				if failActive && tc.failStage == "pull" && method == http.MethodPost && strings.HasPrefix(reqPath, "/images/create") {
					return nil, true, errors.New("simulated pull failure")
				}
				if method == http.MethodDelete && (strings.HasPrefix(reqPath, "/containers/octogee-gateway?") || strings.HasPrefix(reqPath, "/containers/octogee-gateway-edge?")) {
					mu.Lock()
					events = append(events, "stop:"+strings.TrimPrefix(strings.SplitN(reqPath, "?", 2)[0], "/containers/"))
					mu.Unlock()
				}
				if method == http.MethodPost && (reqPath == "/containers/octogee-gateway/start" || reqPath == "/containers/octogee-gateway-edge/start") {
					mu.Lock()
					events = append(events, "start:"+strings.TrimSuffix(strings.TrimPrefix(reqPath, "/containers/"), "/start"))
					mu.Unlock()
				}
				return baseInspect(ctx, method, reqPath, body, headers)
			}
			h.d.Fs = &hookedAgentFs{
				AgentFs: h.afs,
				readFileFn: func(p string) (*string, error) {
					if failActive && tc.failStage == "vnc" && strings.HasPrefix(p, desktopPasswordFixture) {
						return nil, errors.New("simulated VNC sync failure")
					}
					return h.afs.ReadFile(p)
				},
				chownFn: func(p string, uid, gid int) error {
					if strings.HasPrefix(p, h.d.StateRoot+"/tokens/") && uid == GatewayUID {
						mu.Lock()
						events = append(events, "token-stepup:"+p)
						mu.Unlock()
					}
					return h.afs.Chown(p, uid, gid)
				},
			}

			var tokenFileWrites atomic.Int32
			baseWrite := h.d.Fs.(*hookedAgentFs).writeFileFn
			h.d.Fs.(*hookedAgentFs).writeFileFn = func(p, content string, mode os.FileMode) error {
				if strings.HasPrefix(p, h.d.StateRoot+"/tokens/") {
					tokenFileWrites.Add(1)
				}
				if baseWrite != nil {
					return baseWrite(p, content, mode)
				}
				return h.afs.WriteFile(p, content, mode)
			}
			// Use a real TokenRefresher so tick 2 does NOT re-run WriteTokens (token is still fresh),
			// proving reconcileTokenOwnership still transitions ownership before starting new containers.
			var idTokenFetches atomic.Int32
			baseMeta := h.d.Metadata
			h.d.Metadata = &fakeMetadata{
				identityTokenFn: func(ctx context.Context, audience string) (string, error) {
					idTokenFetches.Add(1)
					return baseMeta.IdentityToken(ctx, audience)
				},
				accessTokenFn: func(ctx context.Context) (string, error) {
					return baseMeta.AccessToken(ctx)
				},
				identityFn: func(ctx context.Context) (InstanceIdentity, error) {
					return baseMeta.InstanceIdentity(ctx)
				},
			}
			refresher := CreateTokenRefresher(h.d)
			state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, refresher)
			if err == nil || !strings.Contains(err.Error(), tc.wantErrText) {
				t.Fatalf("expected %q error, got %v", tc.wantErrText, err)
			}

			// Both old 1000:1000 containers must still be running and all private token dirs/files
			// must remain owned by 1000:1000 so the surviving containers retain uninterrupted access.
			for _, cname := range []string{"octogee-gateway", "octogee-gateway-edge"} {
				if !h.docker.containers[cname].Running || h.docker.containers[cname].Config["User"] != "1000:1000" {
					t.Fatalf("%s unexpectedly disturbed during %s failure: %+v", cname, tc.failStage, h.docker.containers[cname])
				}
			}
			gwTokDir := h.d.StateRoot + "/tokens/gateway-broker-sa-token"
			gwTokFile := gwTokDir + "/token"
			edgeTokDir := h.d.StateRoot + "/tokens/k8s-api-token"
			edgeTokFile := edgeTokDir + "/token"
			edgeCAFile := edgeTokDir + "/ca.crt"
			for _, p := range []string{gwTokDir, gwTokFile, edgeTokDir, edgeTokFile, edgeCAFile} {
				uid, gid, ok := lastChownOf(h.afs, p)
				if !ok || uid != DesktopUID || gid != DesktopGID {
					t.Fatalf("during %s failure, %s owner = (%d:%d ok=%v), want %d:%d", tc.failStage, p, uid, gid, ok, DesktopUID, DesktopGID)
				}
			}
			mu.Lock()
			if len(events) != 0 {
				t.Fatalf("expected zero container stops or token step-ups during %s failure, got %v", tc.failStage, events)
			}
			mu.Unlock()

			// Recover failure and converge 30s later (within 20m TokenRefreshIntervalMs).
			idFetchesBeforeTick2 := idTokenFetches.Load()
			tokenWritesBeforeTick2 := tokenFileWrites.Load()
			failActive = false
			clock.Add(30_000)
			if _, err := ConvergeOnce(t.Context(), h.d, state, nil, refresher); err != nil {
				t.Fatalf("ConvergeOnce after recovery: %v", err)
			}
			if gotID, gotWrites := idTokenFetches.Load(), tokenFileWrites.Load(); gotID != idFetchesBeforeTick2 || gotWrites != tokenWritesBeforeTick2 {
				t.Fatalf("tick 2 unexpectedly re-fetched/rewrote tokens (identity fetches %d->%d, token file writes %d->%d); want zero so reconcileTokenOwnership alone steps up ownership", idFetchesBeforeTick2, gotID, tokenWritesBeforeTick2, gotWrites)
			}
			for _, p := range []string{gwTokDir, gwTokFile} {
				uid, gid, ok := lastChownOf(h.afs, p)
				if !ok || uid != GatewayUID || gid != GatewayGID {
					t.Fatalf("after replacement, %s owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, GatewayUID, GatewayGID)
				}
			}
			for _, p := range []string{edgeTokDir, edgeTokFile, edgeCAFile} {
				uid, gid, ok := lastChownOf(h.afs, p)
				if !ok || uid != GatewayUID || gid != EdgeGID {
					t.Fatalf("after replacement, %s owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, GatewayUID, EdgeGID)
				}
			}
			mu.Lock()
			gotEvents := append([]string(nil), events...)
			mu.Unlock()
			stopGW := slices.Index(gotEvents, "stop:octogee-gateway")
			stopEdge := slices.Index(gotEvents, "stop:octogee-gateway-edge")
			firstStepUp := slices.IndexFunc(gotEvents, func(s string) bool { return strings.HasPrefix(s, "token-stepup:") })
			lastStepUp := -1
			for i, s := range gotEvents {
				if strings.HasPrefix(s, "token-stepup:") {
					lastStepUp = i
				}
			}
			startGW := slices.Index(gotEvents, "start:octogee-gateway")
			startEdge := slices.Index(gotEvents, "start:octogee-gateway-edge")
			if stopGW < 0 || stopEdge < 0 || firstStepUp < 0 || startGW < 0 || startEdge < 0 ||
				!(stopGW < firstStepUp && stopEdge < firstStepUp && lastStepUp < startGW && lastStepUp < startEdge) {
				t.Fatalf("expected stops < token step-ups < starts, got %v", gotEvents)
			}
		})
	}

	t.Run("partial service replacement only steps up stopped container token while keeping running 1000 peer on 1000", func(t *testing.T) {
		b := homeBundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
		if err != nil {
			t.Fatal(err)
		}
		initSpec := PlanInitSpec(plan)
		edgeSpec := SpecVersion(plan.Services[1])
		// gateway has stale spec (will be replaced by applyServices); gateway-edge matches spec but still runs as 1000:1000.
		h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
			Running: true,
			Config: map[string]any{
				"Image":      "old-gateway:1000",
				"User":       "1000:1000",
				"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "stale-gw", InitSpecLabel: initSpec},
				"HostConfig": map[string]any{},
			},
		}
		h.docker.containers["octogee-gateway-edge"] = &fakeContainerEntry{
			Running: true,
			Config: map[string]any{
				"Image":      plan.Services[1].Config.Image,
				"User":       "1000:1000",
				"Labels":     map[string]string{BundleVersionLabel: "v1", ContainerSpecLabel: edgeSpec, InitSpecLabel: initSpec},
				"HostConfig": map[string]any{},
			},
		}
		// Pre-warm shared data dir in hostDirCache so replacing gateway does not quiesce gateway-edge.
		dataUID, dataGID, dataMode, _ := volumeOwnerIDs(b, "data")
		h.d.hostDirCache.Record(h.d.StateRoot+"/volumes/data", fmt.Sprintf("%d:%d:%04o", dataUID, dataGID, sharedDirRootMode(dataMode)))
		h.docker.override = inspectWithUser(h.docker)

		if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
			t.Fatalf("ConvergeOnce partial service replacement: %v", err)
		}
		if uid, gid, ok := lastChownOf(h.afs, h.d.StateRoot+"/tokens/gateway-broker-sa-token/token"); !ok || uid != GatewayUID || gid != GatewayGID {
			t.Fatalf("gateway token owner = (%d:%d ok=%v), want %d:%d", uid, gid, ok, GatewayUID, GatewayGID)
		}
		if uid, gid, ok := lastChownOf(h.afs, h.d.StateRoot+"/tokens/k8s-api-token/token"); !ok || uid != DesktopUID || gid != DesktopGID {
			t.Fatalf("running 1000 gateway-edge token owner = (%d:%d ok=%v), want %d:%d", uid, gid, ok, DesktopUID, DesktopGID)
		}
	})
}

func TestConvergeOncePreflightsVolumesBeforeStoppingContainers(t *testing.T) {
	for _, mode := range []string{"full", "services"} {
		for _, failure := range []string{"headroom", "documents-symlink", "emptydir-symlink"} {
			t.Run(mode+"/"+failure, func(t *testing.T) {
				b := homeBundleFixture()
				if failure == "headroom" {
					b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "builder-cache", Kind: "ephemeral"})
					b.Containers[0].Mounts = append(b.Containers[0].Mounts, GatewayVmRuntimeMount{Volume: "builder-cache", MountPath: "/work/cache"})
				}
				diskUsage := func(p string) (GatewayVmDiskSample, error) {
					if failure == "headroom" && p == "/" {
						return GatewayVmDiskSample{SizeBytes: 80 << 30, FreeBytes: 1 << 30}, nil
					}
					return agentTestDisk, nil
				}
				h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, diskUsage, "")

				plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
				if err != nil {
					t.Fatal(err)
				}
				initSpec := PlanInitSpec(plan)
				gwInitLabel := "old-init"
				edgeSpecLabel := "old-edge"
				if mode == "services" {
					gwInitLabel = initSpec
					edgeSpecLabel = SpecVersion(plan.Services[1])
				}
				h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
					Running: true,
					Config: map[string]any{
						"Image":      "running-gateway-img",
						"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "old-gw", InitSpecLabel: gwInitLabel},
						"HostConfig": map[string]any{},
					},
				}
				h.docker.containers["octogee-gateway-edge"] = &fakeContainerEntry{
					Running: true,
					Config: map[string]any{
						"Image":      "running-edge-img",
						"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: edgeSpecLabel, InitSpecLabel: gwInitLabel},
						"HostConfig": map[string]any{},
					},
				}

				holdCalled := false
				h.d.HoldOpenClaw = func(_ context.Context, _ string) error {
					holdCalled = true
					return nil
				}
				var removedContainers []string
				var createdVolumes []string
				h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
					if method == http.MethodPost && strings.HasPrefix(reqPath, "/images/create") {
						return &DockerResponse{Status: 200, Body: `{"status":"ok"}`}, true, nil
					}
					if method == http.MethodDelete && (strings.HasPrefix(reqPath, "/containers/octogee-gateway?") || strings.HasPrefix(reqPath, "/containers/octogee-gateway-edge?")) {
						removedContainers = append(removedContainers, reqPath)
					}
					if method == http.MethodPost && reqPath == "/volumes/create" {
						createdVolumes = append(createdVolumes, reqPath)
					}
					return nil, false, nil
				}
				// Ensure ensureImages does not fail on 16 GiB pull headroom check when testing the 2 GiB scratch headroom preflight.
				if failure == "headroom" {
					b.Init.Image = "registry.example/gw@sha256:" + repeatChar("a", 64)
					b.Containers[0].Image = b.Init.Image
					b.Containers[1].Image = "registry.example/edge@sha256:" + repeatChar("a", 64)
					h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
						if method == http.MethodGet && strings.HasPrefix(reqPath, "/images/") {
							return &DockerResponse{Status: 200, Body: map[string]any{
								"RepoDigests": []string{
									"registry.example/gw@sha256:" + repeatChar("a", 64),
									"registry.example/edge@sha256:" + repeatChar("a", 64),
								},
							}}, true, nil
						}
						if method == http.MethodDelete && (strings.HasPrefix(reqPath, "/containers/octogee-gateway?") || strings.HasPrefix(reqPath, "/containers/octogee-gateway-edge?")) {
							removedContainers = append(removedContainers, reqPath)
						}
						if method == http.MethodPost && reqPath == "/volumes/create" {
							createdVolumes = append(createdVolumes, reqPath)
						}
						return nil, false, nil
					}
					plan, err = PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
					if err != nil {
						t.Fatal(err)
					}
					if mode == "services" {
						h.docker.containers["octogee-gateway"].Config["Labels"] = map[string]string{
							BundleVersionLabel: "v0", ContainerSpecLabel: "old-gw", InitSpecLabel: PlanInitSpec(plan),
						}
						h.docker.containers["octogee-gateway-edge"].Config["Labels"] = map[string]string{
							BundleVersionLabel: "v0", ContainerSpecLabel: SpecVersion(plan.Services[1]), InitSpecLabel: PlanInitSpec(plan),
						}
					}
				}

				var volumeChowns []string
				docsDir := h.d.StateRoot + "/desktop-home/Documents"
				dataDir := h.d.StateRoot + "/volumes/data"
				h.d.Fs = &hookedAgentFs{
					AgentFs: h.afs,
					lstatFn: func(p string) (fs.FileInfo, error) {
						if failure == "documents-symlink" && p == docsDir {
							return fakeFileInfo{name: "Documents", mode: os.ModeSymlink | 0o777}, nil
						}
						if failure == "emptydir-symlink" && p == dataDir {
							return fakeFileInfo{name: "data", mode: os.ModeSymlink | 0o777}, nil
						}
						return h.afs.Lstat(p)
					},
					chownFn: func(p string, uid, gid int) error {
						if strings.HasPrefix(p, h.d.StateRoot+"/volumes/") || strings.HasSuffix(p, "/desktop-home/Documents") {
							volumeChowns = append(volumeChowns, p)
						}
						return h.afs.Chown(p, uid, gid)
					},
				}

				_, err = ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
				if err == nil {
					t.Fatalf("expected preflight error for %s/%s, got nil", mode, failure)
				}
				if failure == "headroom" && !strings.Contains(err.Error(), "2 GiB boot headroom") {
					t.Fatalf("expected 2 GiB headroom error, got %v", err)
				}
				if (failure == "documents-symlink" || failure == "emptydir-symlink") && !strings.Contains(err.Error(), "must not be a symlink") {
					t.Fatalf("expected symlink error, got %v", err)
				}
				if holdCalled {
					t.Fatal("expected HoldOpenClaw NOT to be called when volume preflight fails")
				}
				if len(removedContainers) != 0 {
					t.Fatalf("expected zero container removals on preflight failure, got %v", removedContainers)
				}
				if len(createdVolumes) != 0 {
					t.Fatalf("expected zero scratch volume creations on preflight failure, got %v", createdVolumes)
				}
				if len(volumeChowns) != 0 {
					t.Fatalf("expected zero live volume chowns on preflight failure, got %v", volumeChowns)
				}
				for _, cname := range []string{"octogee-gateway", "octogee-gateway-edge"} {
					if !h.docker.containers[cname].Running {
						t.Fatalf("expected %s to remain running after preflight failure", cname)
					}
				}
			})
		}
	}
}

func TestEnsureHostDirVerifiesRecursivePrivateMigrationWithMatchingRoot(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	t.Run("private 0700 dir with matching root metadata still walks children on cold cache and caches only after clean walk", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "volumes", "private-data")
		nested := filepath.Join(root, "nested")
		child := filepath.Join(nested, "legacy.json")
		if err := os.MkdirAll(nested, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(child, []byte("legacy-1000"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Root metadata ALREADY matches target uid:gid 0700 (simulating an interrupted upgrade).
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}

		// Deterministic mid-walk failure injection via hookedAgentFs (works identically for root and non-root):
		// root metadata already matches target uid:gid 0700, child has stale UID so compliance fails,
		// and chown fails mid-walk on child -> must return error and NOT populate hostDirPermissionCache.
		h := newAgentHarness(nil, nil, nil, nil, nil, "")
		hookRoot := h.d.StateRoot + "/volumes/private-data"
		hookNested := hookRoot + "/nested"
		hookChild := hookNested + "/legacy.json"
		h.afs.dirs[hookRoot] = true
		h.afs.dirs[hookNested] = true
		h.afs.files[hookChild] = fakeAgentFile{content: "legacy-1000", mode: 0o600}
		failMidWalk := true
		childUID := uint32(DesktopUID)
		hookFs := &hookedAgentFs{
			AgentFs: h.afs,
			lstatFn: func(p string) (fs.FileInfo, error) {
				info, err := h.afs.Lstat(p)
				if err != nil {
					return nil, err
				}
				st := &syscall.Stat_t{Dev: 7, Ino: 42, Uid: GatewayUID, Gid: GatewayGID, Mode: 0o700}
				if p == hookChild {
					st.Uid = childUID
					st.Mode = 0o600
				}
				return statFileInfo{FileInfo: info, st: st}, nil
			},
			chownFn: func(p string, u, g int) error {
				if failMidWalk && p == hookChild {
					return errors.New("simulated mid-walk chown failure")
				}
				if p == hookChild {
					childUID = uint32(u)
				}
				return h.afs.Chown(p, u, g)
			},
		}
		var hookCache hostDirPermissionCache
		hookWalkCount := 0
		hookBefore := func() error {
			hookWalkCount++
			return nil
		}
		if err := ensureHostDirWithCache(hookFs, &hookCache, h.d.StateRoot, hookRoot, GatewayUID, GatewayGID, 0o700, false, hookBefore); err == nil || !strings.Contains(err.Error(), "simulated mid-walk") {
			t.Fatalf("expected deterministic mid-walk failure, got %v", err)
		}
		if hookWalkCount != 1 {
			t.Fatalf("deterministic mid-walk hookWalkCount = %d, want 1", hookWalkCount)
		}
		rootHookInfo, err := hookFs.Lstat(hookRoot)
		if err != nil {
			t.Fatalf("lstat hookRoot: %v", err)
		}
		if hookCache.Has(hookRoot, hostDirCacheShape(GatewayUID, GatewayGID, 0o700, rootHookInfo)) {
			t.Fatal("failed mid-walk must not populate hostDirPermissionCache")
		}
		failMidWalk = false
		if err := ensureHostDirWithCache(hookFs, &hookCache, h.d.StateRoot, hookRoot, GatewayUID, GatewayGID, 0o700, false, hookBefore); err != nil {
			t.Fatalf("recovery ensureHostDirWithCache: %v", err)
		}
		if hookWalkCount != 2 {
			t.Fatalf("recovery hookWalkCount = %d, want 2", hookWalkCount)
		}
		if !hookCache.Has(hookRoot, hostDirCacheShape(GatewayUID, GatewayGID, 0o700, rootHookInfo)) {
			t.Fatal("expected recovery walk to populate hostDirPermissionCache")
		}

		// Real OS path check: cold-cache compliance -> warm-cache skip -> shape-change re-walk.
		var cache hostDirPermissionCache
		walkCount := 0
		before := func() error {
			walkCount++
			return nil
		}
		if os.Geteuid() != 0 {
			if err := os.Chmod(nested, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(nested, 0o700) })
			if err := ensureHostDirWithCache(osAgentFs{}, &cache, "", root, uid, gid, 0o700, false, before); err == nil {
				t.Fatal("expected recursive walk to fail on unreadable nested child even when root matches 0700")
			}
			if walkCount != 1 {
				t.Fatalf("cold-cache attempt walkCount = %d, want 1", walkCount)
			}
			rootInfo, err := os.Lstat(root)
			if err != nil {
				t.Fatal(err)
			}
			if cache.Has(root, hostDirCacheShape(uid, gid, 0o700, rootInfo)) {
				t.Fatal("failed walk must not populate hostDirPermissionCache")
			}
			if err := os.Chmod(nested, 0o700); err != nil {
				t.Fatal(err)
			}
		}

		// Compliant cold-cache walk populates cache WITHOUT calling beforeMigrate (no unnecessary quiescing).
		beforeBeforeCompliant := walkCount
		if err := ensureHostDirWithCache(osAgentFs{}, &cache, "", root, uid, gid, 0o700, false, before); err != nil {
			t.Fatalf("second ensureHostDirWithCache: %v", err)
		}
		if walkCount != beforeBeforeCompliant {
			t.Fatalf("compliant cold-cache call should not invoke beforeMigrate: walkCount = %d, want %d", walkCount, beforeBeforeCompliant)
		}

		// Subsequent steady call with matching root metadata and warm cache must perform
		// zero recursive subtree walks (making nested unreadable proves no traversal occurred).
		if err := os.Chmod(nested, 0o000); err != nil {
			t.Fatal(err)
		}
		if err := ensureHostDirWithCache(osAgentFs{}, &cache, "", root, uid, gid, 0o700, false, before); err != nil {
			t.Fatalf("warm-cache ensureHostDirWithCache traversed subtree unexpectedly: %v", err)
		}
		if err := os.Chmod(nested, 0o700); err != nil {
			t.Fatal(err)
		}
		if walkCount != beforeBeforeCompliant {
			t.Fatalf("warm steady call walked again: walkCount=%d, want %d", walkCount, beforeBeforeCompliant)
		}

		// Changing target owner shape (0700 -> 0770) invalidates cache before mutation and re-walks children.
		if err := ensureHostDirWithCache(osAgentFs{}, &cache, "", root, uid, gid, 0o770, false, before); err != nil {
			t.Fatalf("shape-change ensureHostDirWithCache: %v", err)
		}
		if walkCount != beforeBeforeCompliant+1 {
			t.Fatalf("shape-change walkCount = %d, want %d", walkCount, beforeBeforeCompliant+1)
		}
		info, err := os.Stat(child)
		if err != nil {
			t.Fatalf("stat child after shape-change: %v", err)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("child perm after shape-change recursive walk = %04o, want 0660", info.Mode().Perm())
		}
	})

	t.Run("matching root metadata with forceShared=false still migrates unmigrated 0600 child on cold cache", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "volumes", "partial-upgrade")
		child := filepath.Join(root, "secret.json")
		if err := os.MkdirAll(root, 0o770); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(child, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(child, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(root, os.ModeSetgid|0o770); err != nil {
			t.Fatal(err)
		}

		var cache hostDirPermissionCache
		if err := ensureHostDirWithCache(osAgentFs{}, &cache, "", root, uid, gid, 0o770, false, nil); err != nil {
			t.Fatalf("ensureHostDirWithCache: %v", err)
		}
		info, err := os.Stat(child)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("child perm = %04o, want 0660 after cold-cache recursive migration", info.Mode().Perm())
		}
	})
}

func TestEnsureVolumesRestartsQuiescedContainersOnLaterVolumeError(t *testing.T) {
	t.Run("restarts quiesced gateway when an unrelated second volume fails", func(t *testing.T) {
		b := bundleFixture()
		b.Volumes = append(b.Volumes,
			GatewayVmRuntimeVolume{Name: "builder-cache", Kind: "ephemeral"},
			GatewayVmRuntimeVolume{Name: "edge-broken", Kind: "emptyDir"},
		)
		b.Containers[0].Mounts = append(b.Containers[0].Mounts, GatewayVmRuntimeMount{Volume: "builder-cache", MountPath: "/work/cache"})
		b.Containers[1].Mounts = append(b.Containers[1].Mounts, GatewayVmRuntimeMount{Volume: "edge-broken", MountPath: "/edge-cache"})

		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		var (
			evMu      sync.Mutex
			events    []string
			recordEvs bool
		)
		h.docker.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodPost && reqPath == "/volumes/create" {
				m := body.(map[string]any)
				name := m["Name"].(string)
				vol := map[string]any{
					"Name":       name,
					"Driver":     m["Driver"],
					"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
					"Labels":     m["Labels"],
					"Options":    map[string]any{},
				}
				h.docker.mu.Lock()
				h.docker.volumes[name] = vol
				h.docker.mu.Unlock()
				return &DockerResponse{Status: 201, Body: vol}, true, nil
			}
			evMu.Lock()
			if recordEvs {
				if method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/octogee-gateway?") {
					events = append(events, "stop:octogee-gateway")
				}
				if method == http.MethodPost && reqPath == "/containers/octogee-gateway/start" {
					events = append(events, "start:octogee-gateway")
				}
			}
			evMu.Unlock()
			return nil, false, nil
		}

		// Initial converge brings up running gateway and gateway-edge.
		state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatalf("initial ConvergeOnce: %v", err)
		}

		// Cold caches force steady tick to quiesce gateway for builder-cache,
		// then fail on gateway-edge's unrelated emptyDir volume edge-broken.
		h.d.scratchCache = ScratchPermissionCache{}
		h.d.hostDirCache = hostDirPermissionCache{}
		evMu.Lock()
		recordEvs = true
		evMu.Unlock()
		edgeBrokenDir := h.d.StateRoot + "/volumes/edge-broken"
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			chownFn: func(p string, uid, gid int) error {
				if p == edgeBrokenDir {
					evMu.Lock()
					events = append(events, "fail:edge-broken")
					evMu.Unlock()
					return errors.New("simulated edge-broken chown failure")
				}
				return h.afs.Chown(p, uid, gid)
			},
		}

		_, err = ConvergeOnce(t.Context(), h.d, state, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "edge-broken") {
			t.Fatalf("expected edge-broken error, got %v", err)
		}
		if gw := h.docker.containers["octogee-gateway"]; gw == nil || !gw.Running {
			t.Fatalf("expected quiesced octogee-gateway to be restarted after unrelated volume failure, got %+v", gw)
		}
		evMu.Lock()
		gotEvents := append([]string(nil), events...)
		evMu.Unlock()
		stopIdx := slices.Index(gotEvents, "stop:octogee-gateway")
		failIdx := slices.Index(gotEvents, "fail:edge-broken")
		startIdx := slices.Index(gotEvents, "start:octogee-gateway")
		if stopIdx < 0 || failIdx < 0 || startIdx < 0 || !(stopIdx < failIdx && failIdx < startIdx) {
			t.Fatalf("expected stop -> fail -> restart recovery order, got %v", gotEvents)
		}
	})

	t.Run("does not restart container whose own volume failed and joins restart errors", func(t *testing.T) {
		b := bundleFixture()
		b.Volumes = append(b.Volumes,
			GatewayVmRuntimeVolume{Name: "builder-cache", Kind: "ephemeral"},
			GatewayVmRuntimeVolume{Name: "edge-broken", Kind: "emptyDir"},
		)
		b.Containers[0].Mounts = append(b.Containers[0].Mounts, GatewayVmRuntimeMount{Volume: "builder-cache", MountPath: "/work/cache"})
		b.Containers[1].Mounts = append(b.Containers[1].Mounts, GatewayVmRuntimeMount{Volume: "edge-broken", MountPath: "/edge-cache"})

		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		failGatewayStart := false
		h.docker.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodPost && reqPath == "/volumes/create" {
				m := body.(map[string]any)
				name := m["Name"].(string)
				vol := map[string]any{
					"Name":       name,
					"Driver":     m["Driver"],
					"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
					"Labels":     m["Labels"],
					"Options":    map[string]any{},
				}
				h.docker.mu.Lock()
				h.docker.volumes[name] = vol
				h.docker.mu.Unlock()
				return &DockerResponse{Status: 201, Body: vol}, true, nil
			}
			if failGatewayStart && method == http.MethodPost && reqPath == "/containers/octogee-gateway/start" {
				return nil, true, errors.New("simulated gateway restart failure")
			}
			return nil, false, nil
		}

		state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatalf("initial ConvergeOnce: %v", err)
		}

		// When restarting the ready quiesced gateway fails, both volume error and restart error are joined.
		h.d.scratchCache = ScratchPermissionCache{}
		h.d.hostDirCache = hostDirPermissionCache{}
		failGatewayStart = true
		edgeBrokenDir := h.d.StateRoot + "/volumes/edge-broken"
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			chownFn: func(p string, uid, gid int) error {
				if p == edgeBrokenDir {
					return errors.New("simulated edge-broken chown failure")
				}
				return h.afs.Chown(p, uid, gid)
			},
		}
		_, err = ConvergeOnce(t.Context(), h.d, state, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "edge-broken") || !strings.Contains(err.Error(), "gateway restart failure") {
			t.Fatalf("expected joined volume + restart errors, got %v", err)
		}

		// When gateway's OWN volume (data) fails after builder-cache quiesced gateway, gateway must NOT be restarted.
		failGatewayStart = false
		h.docker.containers["octogee-gateway"].Running = true
		h.d.scratchCache = ScratchPermissionCache{}
		h.d.hostDirCache = hostDirPermissionCache{}
		dataDir := h.d.StateRoot + "/volumes/data"
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			chownFn: func(p string, uid, gid int) error {
				if p == dataDir {
					return errors.New("simulated data volume chown failure")
				}
				return h.afs.Chown(p, uid, gid)
			},
		}
		_, err = ConvergeOnce(t.Context(), h.d, state, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "data volume chown failure") {
			t.Fatalf("expected data volume error, got %v", err)
		}
		if gw := h.docker.containers["octogee-gateway"]; gw != nil && gw.Running {
			t.Fatalf("expected gateway NOT to be restarted when its own volume failed, got %+v", gw)
		}
	})
}

func TestConvergeOnceSkipsMandatoryVNCAuthSyncOnX11(t *testing.T) {
	t.Run("X11 bundle succeeds even when VNC auth mirror fails", func(t *testing.T) {
		b := homeBundleFixture()
		b.Desktop = strPtr("x11")
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
		h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
		vncTouched := false
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			readFileFn: func(p string) (*string, error) {
				if strings.HasPrefix(p, desktopPasswordFixture) || strings.HasPrefix(p, h.d.DesktopVNCAuthTargetDir) {
					vncTouched = true
					return nil, errors.New("VNC mirror unavailable on X11")
				}
				return h.afs.ReadFile(p)
			},
			writeFileFn: func(p, content string, mode os.FileMode) error {
				if strings.HasPrefix(p, h.d.DesktopVNCAuthTargetDir) {
					vncTouched = true
					return errors.New("VNC mirror write unavailable on X11")
				}
				return h.afs.WriteFile(p, content, mode)
			},
		}

		if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
			t.Fatalf("expected X11 ConvergeOnce to skip VNC mirror sync, got %v", err)
		}
		if vncTouched {
			t.Fatal("expected VNC mirror files not to be read or written for X11 bundle")
		}
		if gw := h.docker.containers["octogee-gateway"]; gw == nil || !gw.Running {
			t.Fatalf("expected X11 octogee-gateway to be running, got %+v", gw)
		}
	})

	t.Run("non-X11 bundle without host desktop auth skips VNC auth mirror", func(t *testing.T) {
		b := homeBundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		h.docker.hostBin["octo-desktop-openclaw-vnc"] = false
		h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
		h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			readFileFn: func(p string) (*string, error) {
				if strings.HasPrefix(p, desktopPasswordFixture) {
					return nil, errors.New("VNC mirror unavailable without host reflector")
				}
				return h.afs.ReadFile(p)
			},
		}
		if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
			t.Fatalf("expected ConvergeOnce without host desktop auth to skip VNC mirror sync, got %v", err)
		}
	})
}

func TestSharedTokenVolumePreservesGIDAndDistinguishesDesktopFromLegacy(t *testing.T) {
	inspectWithUser := func(docker *fakeDocker) func(context.Context, string, string, any, map[string]string) (*DockerResponse, bool, error) {
		return func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodGet && strings.HasPrefix(reqPath, "/containers/") && strings.HasSuffix(reqPath, "/json") && reqPath != "/containers/octo-gateway-agent/json" {
				parts := strings.Split(strings.TrimSuffix(reqPath, "/json"), "/")
				if len(parts) == 3 {
					name := parts[2]
					docker.mu.Lock()
					c, ok := docker.containers[name]
					docker.mu.Unlock()
					if !ok {
						return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, true, nil
					}
					return &DockerResponse{
						Status: 200,
						Body: map[string]any{
							"Id":     name,
							"State":  map[string]any{"Running": c.Running, "Paused": c.Paused},
							"Config": map[string]any{"Image": c.Config["Image"], "Labels": c.Config["Labels"], "User": c.Config["User"]},
						},
					}, true, nil
				}
			}
			return nil, false, nil
		}
	}
	lastChownOf := func(afs *fakeAgentFs, target string) (int, int, bool) {
		afs.mu.Lock()
		defer afs.mu.Unlock()
		for i := len(afs.chownCalls) - 1; i >= 0; i-- {
			if afs.chownCalls[i].path == target {
				return afs.chownCalls[i].uid, afs.chownCalls[i].gid, true
			}
		}
		return 0, 0, false
	}
	posixCanTraverseRead := func(cUID, cGID int, cGroups []int, ownerUID, ownerGID int, dirMode, fileMode os.FileMode) bool {
		check := func(mode, want os.FileMode) bool {
			if cUID == ownerUID {
				return (mode>>6)&want == want
			}
			if cGID == ownerGID || slices.Contains(cGroups, ownerGID) {
				return (mode>>3)&want == want
			}
			return mode&want == want
		}
		return check(dirMode, 0o5) && check(fileMode, 0o4)
	}

	t.Run("shared token volume with legacy 1000 container preserves shared GID for non-legacy co-mounters", func(t *testing.T) {
		cases := []struct {
			name      string
			consumers []string
			running   map[string]string // container name -> running User
			wantUID   int
			wantGID   int
			actors    []struct {
				name   string
				uid    int
				gid    int
				groups []int
			}
		}{
			{
				name:      "gateway+edge with legacy gateway 1000 and upgraded edge 999:998",
				consumers: []string{"gateway", "gateway-edge"},
				running:   map[string]string{"octogee-gateway": "1000:1000", "octogee-gateway-edge": "999:998"},
				wantUID:   DesktopUID,
				wantGID:   EdgeGID,
				actors: []struct {
					name   string
					uid    int
					gid    int
					groups []int
				}{
					{"legacy-gw", 1000, 1000, nil},
					{"upgraded-edge", 999, 998, nil},
				},
			},
			{
				name:      "gateway+edge with upgraded gateway 999 and legacy edge 1000",
				consumers: []string{"gateway", "gateway-edge"},
				running:   map[string]string{"octogee-gateway": "999:999", "octogee-gateway-edge": "1000:1000"},
				wantUID:   GatewayUID,
				wantGID:   DesktopGID,
				actors: []struct {
					name   string
					uid    int
					gid    int
					groups []int
				}{
					{"upgraded-gw", 999, 999, []int{SharedVolumeGID}},
					{"legacy-edge", 1000, 1000, nil},
				},
			},
			{
				name:      "gateway+desktop with legacy gateway 1000 preserves SharedVolumeGID 1999",
				consumers: []string{"gateway", GatewayDesktopNodeContainer},
				running:   map[string]string{"octogee-gateway": "1000:1000", "octogee-desktop-node": "1000:1000"},
				wantUID:   DesktopUID,
				wantGID:   SharedVolumeGID,
				actors: []struct {
					name   string
					uid    int
					gid    int
					groups []int
				}{
					{"legacy-gw", 1000, 1000, nil},
					{"desktop", 1000, 1000, []int{SharedVolumeGID}},
					{"upgraded-gw", 999, 999, []int{SharedVolumeGID}},
				},
			},
			{
				name:      "3-way gateway+edge+desktop with legacy edge 1000 preserves SharedThreeWayVolumeGID 1998",
				consumers: []string{"gateway", "gateway-edge", GatewayDesktopNodeContainer},
				running:   map[string]string{"octogee-gateway": "999:999", "octogee-gateway-edge": "1000:1000", "octogee-desktop-node": "1000:1000"},
				wantUID:   DesktopUID,
				wantGID:   SharedThreeWayVolumeGID,
				actors: []struct {
					name   string
					uid    int
					gid    int
					groups []int
				}{
					{"upgraded-gw", 999, 999, []int{SharedThreeWayVolumeGID, SharedVolumeGID}},
					{"legacy-edge", 1000, 1000, nil},
					{"upgraded-edge", 999, 998, []int{SharedThreeWayVolumeGID}},
					{"desktop", 1000, 1000, []int{SharedThreeWayVolumeGID, SharedVolumeGID}},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newAgentHarness(nil, nil, nil, nil, nil, "")
				h.docker.override = inspectWithUser(h.docker)
				for cname, user := range tc.running {
					h.docker.containers[cname] = &fakeContainerEntry{
						Running: true,
						Config:  map[string]any{"User": user},
					}
				}
				b := &GatewayVmRuntimeBundle{
					Version:   "v1",
					GatewayID: "b-x",
					Desktop:   strPtr("omarchy"),
					Volumes:   []GatewayVmRuntimeVolume{{Name: "shared-tok", Kind: "identityToken", Audience: "aud"}},
				}
				for _, name := range tc.consumers {
					b.Containers = append(b.Containers, GatewayVmRuntimeContainer{
						Name:   name,
						Mounts: []GatewayVmRuntimeMount{{Volume: "shared-tok", MountPath: "/tok"}},
					})
				}
				if err := WriteTokens(t.Context(), h.d, b); err != nil {
					t.Fatalf("WriteTokens: %v", err)
				}
				tokDir := h.d.StateRoot + "/tokens/shared-tok"
				tokFile := tokDir + "/token"
				for _, p := range []string{tokDir, tokFile} {
					uid, gid, ok := lastChownOf(h.afs, p)
					if !ok || uid != tc.wantUID || gid != tc.wantGID {
						t.Fatalf("%s owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, tc.wantUID, tc.wantGID)
					}
					if mode := h.afs.chmods[p]; mode&0o007 != 0 {
						t.Fatalf("%s has world permission bits set: mode=%04o", p, mode)
					}
				}
				for _, actor := range tc.actors {
					if !posixCanTraverseRead(actor.uid, actor.gid, actor.groups, tc.wantUID, tc.wantGID, h.afs.chmods[tokDir], h.afs.chmods[tokFile]) {
						t.Fatalf("actor %s (%d:%d %v) denied on %d:%d dir=%04o file=%04o", actor.name, actor.uid, actor.gid, actor.groups, tc.wantUID, tc.wantGID, h.afs.chmods[tokDir], h.afs.chmods[tokFile])
					}
				}
			})
		}
	})

	t.Run("non-X11 gateway 999 + desktop 1000 shared token volume does not treat desktop as legacy in WriteTokens or reconcileTokenOwnership", func(t *testing.T) {
		for _, desktopName := range []string{GatewayDesktopNodeContainer, "desktop"} {
			t.Run(desktopName, func(t *testing.T) {
				h := newAgentHarness(nil, nil, nil, nil, nil, "")
				h.docker.override = inspectWithUser(h.docker)
				h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
					Running: true,
					Config:  map[string]any{"User": "999:999"},
				}
				h.docker.containers[ContainerName(desktopName)] = &fakeContainerEntry{
					Running: true,
					Config:  map[string]any{"User": "1000:1000"},
				}
				b := &GatewayVmRuntimeBundle{
					Version:   "v1",
					GatewayID: "b-x",
					Desktop:   strPtr("omarchy"),
					Volumes:   []GatewayVmRuntimeVolume{{Name: "gw-desk-tok", Kind: "identityToken", Audience: "aud"}},
					Containers: []GatewayVmRuntimeContainer{
						{Name: "gateway", Mounts: []GatewayVmRuntimeMount{{Volume: "gw-desk-tok", MountPath: "/tok"}}},
						{Name: desktopName, Mounts: []GatewayVmRuntimeMount{{Volume: "gw-desk-tok", MountPath: "/tok"}}},
					},
				}

				tokDir := h.d.StateRoot + "/tokens/gw-desk-tok"
				tokFile := tokDir + "/token"

				if err := WriteTokens(t.Context(), h.d, b); err != nil {
					t.Fatalf("WriteTokens: %v", err)
				}
				for _, p := range []string{tokDir, tokFile} {
					uid, gid, ok := lastChownOf(h.afs, p)
					if !ok || uid != GatewayUID || gid != SharedVolumeGID {
						t.Fatalf("WriteTokens %s owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, GatewayUID, SharedVolumeGID)
					}
				}

				// Simulate stale 1000:1000 ownership and verify reconcileTokenOwnership repairs it to 999:1999.
				_ = h.afs.Chown(tokDir, DesktopUID, DesktopGID)
				_ = h.afs.Chown(tokFile, DesktopUID, DesktopGID)
				if err := reconcileTokenOwnership(t.Context(), h.d, b); err != nil {
					t.Fatalf("reconcileTokenOwnership: %v", err)
				}
				for _, p := range []string{tokDir, tokFile} {
					uid, gid, ok := lastChownOf(h.afs, p)
					if !ok || uid != GatewayUID || gid != SharedVolumeGID {
						t.Fatalf("reconcileTokenOwnership %s owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, GatewayUID, SharedVolumeGID)
					}
				}
			})
		}
	})
}

func TestWriteTokensSupersededBundleAndPartialRefreshResilience(t *testing.T) {
	lastChownOf := func(afs *fakeAgentFs, target string) (int, int, bool) {
		afs.mu.Lock()
		defer afs.mu.Unlock()
		for i := len(afs.chownCalls) - 1; i >= 0; i-- {
			if afs.chownCalls[i].path == target {
				return afs.chownCalls[i].uid, afs.chownCalls[i].gid, true
			}
		}
		return 0, 0, false
	}

	t.Run("aborts stale WriteTokens without clobbering newer bundle transitioned concurrently", func(t *testing.T) {
		// b1 uses X11 ownership (gateway=1000:1000) and CA-V1; b2 uses non-X11 (gateway=999:999, edge=999:998) and CA-V2.
		b1 := homeBundleFixture()
		b1.Version = "v1"
		b1.Desktop = strPtr("x11")
		b1.Kubernetes = &GatewayVmKubernetes{APIHost: "10.128.0.2", APIPort: "443", CACert: "CA-V1"}

		b2 := homeBundleFixture()
		b2.Version = "v2"
		b2.Desktop = strPtr("omarchy")
		b2.Kubernetes = &GatewayVmKubernetes{APIHost: "10.128.0.2", APIPort: "443", CACert: "CA-V2"}
		b2.Containers[0].Image = "us-central1-docker.pkg.dev/octogee/octogee/gateway:v2"

		currentBundle := b2
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(currentBundle, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		h.d.setActiveTokenBundle(b1)

		fetchStarted := make(chan struct{})
		releaseFetch := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseFetch) }) }
		defer release()

		var idCalls, accessCalls atomic.Int32
		h.meta.identityTokenFn = func(_ context.Context, _ string) (string, error) {
			if idCalls.Add(1) == 1 {
				close(fetchStarted)
				<-releaseFetch
				return "stale-v1-id-token", nil
			}
			return "fresh-v2-id-token", nil
		}
		h.meta.accessTokenFn = func(_ context.Context) (string, error) {
			if accessCalls.Add(1) == 1 {
				return "fresh-v2-access-token", nil
			}
			return "stale-v1-access-token", nil
		}

		// Start WriteTokens(b1) and pause it mid-metadata fetch.
		staleErr := make(chan error, 1)
		go func() {
			staleErr <- WriteTokens(t.Context(), h.d, b1)
		}()
		<-fetchStarted

		// While WriteTokens(b1) is paused outside tokenWriteMu, ConvergeOnce switches to b2,
		// writes b2's tokens, reconciles ownership, and starts b2's containers.
		if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
			t.Fatalf("ConvergeOnce(b2): %v", err)
		}

		// Resume stale WriteTokens(b1): it must detect supersession under tokenWriteMu and abort cleanly.
		release()
		if err := <-staleErr; err != nil {
			t.Fatalf("superseded WriteTokens(b1) returned error: %v", err)
		}

		gwTokDir := h.d.StateRoot + "/tokens/gateway-broker-sa-token"
		gwTokFile := gwTokDir + "/token"
		edgeTokDir := h.d.StateRoot + "/tokens/k8s-api-token"
		edgeTokFile := edgeTokDir + "/token"
		edgeCAFile := edgeTokDir + "/ca.crt"

		if got := h.afs.files[gwTokFile].content; got != "fresh-v2-id-token" {
			t.Fatalf("gw token = %q, want fresh-v2-id-token", got)
		}
		if got := h.afs.files[edgeTokFile].content; got != "fresh-v2-access-token" {
			t.Fatalf("edge access token = %q, want fresh-v2-access-token", got)
		}
		if got := h.afs.files[edgeCAFile].content; got != "CA-V2" {
			t.Fatalf("edge CA cert = %q, want CA-V2", got)
		}
		for _, p := range []string{gwTokDir, gwTokFile} {
			if uid, gid, ok := lastChownOf(h.afs, p); !ok || uid != GatewayUID || gid != GatewayGID {
				t.Fatalf("%s owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, GatewayUID, GatewayGID)
			}
		}
		for _, p := range []string{edgeTokDir, edgeTokFile, edgeCAFile} {
			if uid, gid, ok := lastChownOf(h.afs, p); !ok || uid != GatewayUID || gid != EdgeGID {
				t.Fatalf("%s owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, GatewayUID, EdgeGID)
			}
		}
	})

	t.Run("commits successful independent identity tokens during repeated partial AccessToken failures while preserving existing access token", func(t *testing.T) {
		b := homeBundleFixture()
		h := newAgentHarness(nil, nil, nil, nil, nil, "")
		var seq atomic.Int32
		failAccess := false
		h.meta.identityTokenFn = func(_ context.Context, _ string) (string, error) {
			return fmt.Sprintf("id-token-%d", seq.Add(1)), nil
		}
		h.meta.accessTokenFn = func(_ context.Context) (string, error) {
			if failAccess {
				return "", errors.New("metadata access-token endpoint 503")
			}
			return "initial-access-token", nil
		}

		// Seed an initial successful refresh so a valid access token and CA cert exist on disk.
		if err := WriteTokens(t.Context(), h.d, b); err != nil {
			t.Fatalf("initial WriteTokens: %v", err)
		}
		gwTokFile := h.d.StateRoot + "/tokens/gateway-broker-sa-token/token"
		edgeTokFile := h.d.StateRoot + "/tokens/k8s-api-token/token"
		edgeCAFile := h.d.StateRoot + "/tokens/k8s-api-token/ca.crt"
		if got := h.afs.files[edgeTokFile].content; got != "initial-access-token" {
			t.Fatalf("seeded access token = %q, want initial-access-token", got)
		}

		// Repeated access-token failures must keep the seeded access token & permissions intact
		// while continuing to refresh independent identity tokens on every attempt.
		failAccess = true
		for attempt := 2; attempt <= 4; attempt++ {
			err := WriteTokens(t.Context(), h.d, b)
			if err == nil || !strings.Contains(err.Error(), "access-token endpoint 503") {
				t.Fatalf("attempt %d: expected access-token error, got %v", attempt, err)
			}
			want := fmt.Sprintf("id-token-%d", attempt)
			if got := h.afs.files[gwTokFile].content; got != want {
				t.Fatalf("attempt %d: identity token = %q, want %q", attempt, got, want)
			}
			if got := h.afs.files[edgeTokFile].content; got != "initial-access-token" {
				t.Fatalf("attempt %d: existing access token mutated to %q", attempt, got)
			}
			if got := h.afs.files[edgeCAFile].content; got != "CA-PEM" {
				t.Fatalf("attempt %d: existing CA cert mutated to %q", attempt, got)
			}
			if uid, gid, ok := lastChownOf(h.afs, edgeTokFile); !ok || uid != GatewayUID || gid != EdgeGID || h.afs.chmods[edgeTokFile] != 0o600 {
				t.Fatalf("attempt %d: existing access token owner/mode = (%d:%d ok=%v mode=%04o), want %d:%d 0600", attempt, uid, gid, ok, h.afs.chmods[edgeTokFile], GatewayUID, EdgeGID)
			}
		}
	})
}

func TestSteadyConvergenceRejectsSymlinkedAncestorDir(t *testing.T) {
	t.Run("steady ConvergeOnce rejects symlinked desktop-home ancestor without mutating external target", func(t *testing.T) {
		stateRoot := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(stateRoot, "desktop-home")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(stateRoot, "volumes", "data"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(stateRoot, "volumes", "secret-resolver"), 0o700); err != nil {
			t.Fatal(err)
		}

		b := homeBundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		h.d.StateRoot = stateRoot
		h.d.Fs = osAgentFs{}
		// Mark containers as already running with current spec so ConvergeOnce takes the steady path.
		plan, err := PlanBundle(b, PlanContext{StateRoot: stateRoot, InstanceID: "4242", DesktopAuth: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, svc := range plan.Services {
			h.docker.containers[svc.Name] = &fakeContainerEntry{
				Running: true,
				Config: map[string]any{
					"Image":      svc.Config.Image,
					"Labels":     svc.Config.Labels,
					"HostConfig": map[string]any{},
				},
			}
		}
		// Pre-populate tokens so WriteTokens doesn't hit non-root chown on osAgentFs.
		now := h.clock.Now()
		state := InitialAgentState()
		state.TokensWrittenAt = &now
		// Pre-warm non-Documents volume dirs in cache so only Documents runs on this steady tick.
		for _, name := range []string{"data", "secret-resolver"} {
			vUID, vGID, vMode, _ := volumeOwnerIDs(b, name)
			h.d.hostDirCache.Record(filepath.Join(stateRoot, "volumes", name), fmt.Sprintf("%d:%d:%04o", vUID, vGID, sharedDirRootMode(vMode)))
		}

		_, err = ConvergeOnce(t.Context(), h.d, state, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "must not be a symlink") {
			t.Fatalf("expected symlink ancestor error on steady convergence, got %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(outside, "Documents")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected nothing created inside external symlink target, statErr=%v", statErr)
		}
	})
}

func TestEnsureHostDirAvoidsStoppingConvergedGatewayAndQuiescesFakeFs(t *testing.T) {
	t.Run("agent restart with cold cache and already-converged OS volumes leaves running gateway untouched", func(t *testing.T) {
		uid, gid := os.Getuid(), os.Getgid()
		stateRoot := t.TempDir()

		// 1) Private 0700 volume (works on all POSIX filesystems regardless of setgid support).
		dataDir := filepath.Join(stateRoot, "volumes", "data")
		dataSub := filepath.Join(dataDir, "nested")
		dataFile := filepath.Join(dataSub, "state.json")
		if err := os.MkdirAll(dataSub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dataFile, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := MigrateScratchDir(dataDir, uid, gid, 0o700); err != nil {
			t.Fatalf("initial MigrateScratchDir(data): %v", err)
		}
		var freshCache hostDirPermissionCache
		stoppedGateway := false
		if err := ensureHostDirWithCache(osAgentFs{}, &freshCache, stateRoot, dataDir, uid, gid, 0o700, false, func() error {
			stoppedGateway = true
			return nil
		}); err != nil {
			t.Fatalf("ensureHostDirWithCache(data) after agent restart: %v", err)
		}
		if stoppedGateway {
			t.Fatal("expected running gateway NOT to be stopped when data volume is already converged")
		}
		dataInfo, err := os.Lstat(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		if wantShape := hostDirCacheShape(uid, gid, sharedDirRootMode(0o700), dataInfo); !freshCache.Has(dataDir, wantShape) {
			t.Fatalf("expected freshCache to record %s=%s", dataDir, wantShape)
		}

		// 2) Shared setgid 02770 Documents on real OS filesystem when filesystem supports setgid (Linux).
		if fsSupportsSetgid(t) {
			docsDir := filepath.Join(stateRoot, "desktop-home", "Documents")
			subDir := filepath.Join(docsDir, "notes")
			docFile := filepath.Join(subDir, "todo.md")
			if err := os.MkdirAll(subDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(docFile, []byte("hello"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := MigrateScratchDir(docsDir, uid, gid, 0o770); err != nil {
				t.Fatalf("initial MigrateScratchDir(Documents): %v", err)
			}
			var docsCache hostDirPermissionCache
			stoppedDocs := false
			if err := ensureHostDirWithCache(osAgentFs{}, &docsCache, stateRoot, docsDir, uid, gid, 0o770, false, func() error {
				stoppedDocs = true
				return nil
			}); err != nil {
				t.Fatalf("ensureHostDirWithCache(Documents) after agent restart: %v", err)
			}
			if stoppedDocs {
				t.Fatal("expected running gateway NOT to be stopped when Documents is already converged")
			}
			docsInfo, err := os.Lstat(docsDir)
			if err != nil {
				t.Fatal(err)
			}
			if wantShape := hostDirCacheShape(uid, gid, sharedDirRootMode(0o770), docsInfo); !docsCache.Has(docsDir, wantShape) {
				t.Fatalf("expected docsCache to record %s=%s", docsDir, wantShape)
			}
		}
	})

	t.Run("non-OS fake AgentFs invokes beforeMigrate before migrateAgentFsDir and skips when Documents is compliant", func(t *testing.T) {
		h := newAgentHarness(nil, nil, nil, nil, nil, "")
		dir := h.d.StateRoot + "/desktop-home/Documents"
		sub := dir + "/notes"
		child := sub + "/todo.md"
		h.afs.dirs[dir] = true
		h.afs.dirs[sub] = true
		h.afs.files[child] = fakeAgentFile{content: "x", mode: 0o600}

		var order []string
		afs := &hookedAgentFs{
			AgentFs: h.afs,
			chownFn: func(p string, uid, gid int) error {
				order = append(order, "chown:"+p)
				return h.afs.Chown(p, uid, gid)
			},
		}
		var cache hostDirPermissionCache
		err := ensureHostDirWithCache(afs, &cache, h.d.StateRoot, dir, GatewayUID, SharedVolumeGID, 0o770, false, func() error {
			order = append(order, "beforeMigrate")
			return nil
		})
		if err != nil {
			t.Fatalf("ensureHostDirWithCache(fakeAgentFs): %v", err)
		}
		if len(order) < 2 || order[0] != "beforeMigrate" || !strings.HasPrefix(order[1], "chown:") {
			t.Fatalf("expected beforeMigrate before chowns on fake AgentFs, got %v", order)
		}

		// Agent restart (cold cache) with already-converged Documents (999:1999, 02770 dirs, 0660 file) skips beforeMigrate.
		var coldCache hostDirPermissionCache
		childNonCompliant := false
		compliantFs := &hookedAgentFs{
			AgentFs: h.afs,
			lstatFn: func(p string) (fs.FileInfo, error) {
				info, err := h.afs.Lstat(p)
				if err != nil {
					return nil, err
				}
				st := &syscall.Stat_t{Uid: GatewayUID, Gid: SharedVolumeGID}
				if info.IsDir() {
					st.Mode = 0o2770
				} else if childNonCompliant {
					st.Mode = 0o600
				} else {
					st.Mode = 0o660
				}
				return statFileInfo{FileInfo: info, st: st}, nil
			},
		}
		beforeCalled := false
		err = ensureHostDirWithCache(compliantFs, &coldCache, h.d.StateRoot, dir, GatewayUID, SharedVolumeGID, 0o770, false, func() error {
			beforeCalled = true
			return nil
		})
		if err != nil {
			t.Fatalf("ensureHostDirWithCache(compliant Documents): %v", err)
		}
		if beforeCalled {
			t.Fatal("expected already-converged Documents to skip beforeMigrate on cold cache")
		}

		// With an unmigrated 0600 child on cold cache, beforeMigrate MUST be invoked.
		var coldCache2 hostDirPermissionCache
		childNonCompliant = true
		err = ensureHostDirWithCache(compliantFs, &coldCache2, h.d.StateRoot, dir, GatewayUID, SharedVolumeGID, 0o770, false, func() error {
			beforeCalled = true
			return nil
		})
		if err != nil {
			t.Fatalf("ensureHostDirWithCache(non-compliant child): %v", err)
		}
		if !beforeCalled {
			t.Fatal("expected non-compliant 0600 child in Documents to trigger beforeMigrate")
		}
	})
}

type statFileInfo struct {
	fs.FileInfo
	st *syscall.Stat_t
}

func (s statFileInfo) Sys() any { return s.st }

func TestWatchTokenFreshnessGatesVNCSyncOnDesktopAuthAndBundle(t *testing.T) {
	h := newAgentHarness(nil, newAtomicClock(1_000), nil, nil, nil, "")
	h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
	h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
	h.afs.files[desktopPasswordFixture] = fakeAgentFile{content: "pw\n", mode: 0o600}

	var vncReads atomic.Int32
	h.d.Fs = &hookedAgentFs{
		AgentFs: h.afs,
		readFileFn: func(p string) (*string, error) {
			if strings.HasPrefix(p, desktopPasswordFixture) {
				vncReads.Add(1)
			}
			return h.afs.ReadFile(p)
		},
	}

	refresher := CreateTokenRefresher(h.d)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stepCh := make(chan struct{})
	tickDone := make(chan struct{})
	sleepFn := func(sctx context.Context, _ time.Duration) {
		select {
		case tickDone <- struct{}{}:
		case <-sctx.Done():
			return
		}
		select {
		case <-stepCh:
		case <-sctx.Done():
		}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		watchTokenFreshness(ctx, h.d, refresher, sleepFn)
	}()

	// 1. bundle == nil: must NOT sync VNC.
	<-tickDone
	stepCh <- struct{}{}
	<-tickDone
	if got := vncReads.Load(); got != 0 {
		t.Fatalf("with bundle==nil, vncReads = %d, want 0", got)
	}

	// 2. non-X11 bundle with hostDesktopAuth == false: must NOT sync VNC.
	nonX11 := homeBundleFixture()
	refresher.SetBundle(nonX11)
	refresher.SetDesktopAuth(false)
	stepCh <- struct{}{}
	<-tickDone
	if got := vncReads.Load(); got != 0 {
		t.Fatalf("with hostDesktopAuth==false, vncReads = %d, want 0", got)
	}

	// 3. X11 bundle with hostDesktopAuth == true: must NOT sync VNC.
	x11 := homeBundleFixture()
	x11.Desktop = strPtr("x11")
	refresher.SetBundle(x11)
	refresher.SetDesktopAuth(true)
	stepCh <- struct{}{}
	<-tickDone
	if got := vncReads.Load(); got != 0 {
		t.Fatalf("with X11 bundle, vncReads = %d, want 0", got)
	}

	// 4. non-X11 bundle with hostDesktopAuth == true: MUST sync VNC.
	refresher.SetBundle(nonX11)
	refresher.SetDesktopAuth(true)
	stepCh <- struct{}{}
	<-tickDone
	if got := vncReads.Load(); got != 1 {
		t.Fatalf("with non-X11 bundle and hostDesktopAuth==true, vncReads = %d, want 1", got)
	}

	cancel()
	<-done
}

func TestPartialServiceReplacementPreservesSharedTwoWayTokenAccess(t *testing.T) {
	b := homeBundleFixture()
	// Share gateway-broker-sa-token across BOTH gateway and gateway-edge (2-way shared token volume).
	b.Containers[1].Mounts = append(b.Containers[1].Mounts, GatewayVmRuntimeMount{
		Volume:    "gateway-broker-sa-token",
		MountPath: "/var/run/secrets/shared-broker",
		ReadOnly:  true,
	})
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	initSpec := PlanInitSpec(plan)
	edgeSpec := SpecVersion(plan.Services[1])

	// gateway has a stale spec (will be replaced by applyServices to 999:999),
	// while gateway-edge keeps running as legacy 1000:1000.
	h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
		Running: true,
		Config: map[string]any{
			"Image":      "old-gw:1000",
			"User":       "1000:1000",
			"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "stale-gw", InitSpecLabel: initSpec},
			"HostConfig": map[string]any{},
		},
	}
	h.docker.containers["octogee-gateway-edge"] = &fakeContainerEntry{
		Running: true,
		Config: map[string]any{
			"Image":      plan.Services[1].Config.Image,
			"User":       "1000:1000",
			"Labels":     map[string]string{BundleVersionLabel: "v1", ContainerSpecLabel: edgeSpec, InitSpecLabel: initSpec},
			"HostConfig": map[string]any{},
		},
	}
	// Pre-warm shared data dir so replacing gateway does not quiesce gateway-edge.
	dataUID, dataGID, dataMode, _ := volumeOwnerIDs(b, "data")
	h.d.hostDirCache.Record(h.d.StateRoot+"/volumes/data", fmt.Sprintf("%d:%d:%04o", dataUID, dataGID, sharedDirRootMode(dataMode)))

	h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodGet && strings.HasPrefix(reqPath, "/containers/") && strings.HasSuffix(reqPath, "/json") && reqPath != "/containers/octo-gateway-agent/json" {
			parts := strings.Split(strings.TrimSuffix(reqPath, "/json"), "/")
			if len(parts) == 3 {
				name := parts[2]
				h.docker.mu.Lock()
				c, ok := h.docker.containers[name]
				h.docker.mu.Unlock()
				if !ok {
					return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, true, nil
				}
				return &DockerResponse{
					Status: 200,
					Body: map[string]any{
						"Id":     name,
						"State":  map[string]any{"Running": c.Running, "Paused": c.Paused},
						"Config": map[string]any{"Image": c.Config["Image"], "Labels": c.Config["Labels"], "User": c.Config["User"]},
					},
				}, true, nil
			}
		}
		return nil, false, nil
	}

	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
		t.Fatalf("ConvergeOnce partial gateway replacement: %v", err)
	}

	lastChownOf := func(target string) (int, int, bool) {
		h.afs.mu.Lock()
		defer h.afs.mu.Unlock()
		for i := len(h.afs.chownCalls) - 1; i >= 0; i-- {
			if h.afs.chownCalls[i].path == target {
				return h.afs.chownCalls[i].uid, h.afs.chownCalls[i].gid, true
			}
		}
		return 0, 0, false
	}
	sharedTokDir := h.d.StateRoot + "/tokens/gateway-broker-sa-token"
	sharedTokFile := sharedTokDir + "/token"
	// Newly started gateway (999) needs owner access (999) and still-running legacy gateway-edge (1000:1000) needs group access (1000).
	for _, p := range []string{sharedTokDir, sharedTokFile} {
		uid, gid, ok := lastChownOf(p)
		if !ok || uid != GatewayUID || gid != DesktopGID {
			t.Fatalf("%s owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, GatewayUID, DesktopGID)
		}
	}
	if got := h.afs.chmods[sharedTokDir]; got != 0o770 {
		t.Fatalf("sharedTokDir mode = %04o, want 0770", got)
	}
	if got := h.afs.chmods[sharedTokFile]; got != 0o640 {
		t.Fatalf("sharedTokFile mode = %04o, want 0640", got)
	}
}

func TestConvergeOncePreservesGateway999TokensDuringFailedX11Transition(t *testing.T) {
	bX11 := homeBundleFixture()
	bX11.Desktop = strPtr("x11")
	clock := newAtomicClock(1_000)
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(bX11, nil) }, clock, nil, nil, nil, "")

	// Gateway is currently running non-X11 as 999:999 while transitioning to X11 (planned 1000:1000).
	h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
		Running: true,
		Config: map[string]any{
			"Image":      "old-non-x11-gateway:999",
			"User":       "999:999",
			"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "non-x11-gw", InitSpecLabel: "non-x11-init"},
			"HostConfig": map[string]any{},
		},
	}
	h.docker.containers["octogee-gateway-edge"] = &fakeContainerEntry{
		Running: true,
		Config: map[string]any{
			"Image":      "old-edge:999",
			"User":       "999:998",
			"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "non-x11-edge", InitSpecLabel: "non-x11-init"},
			"HostConfig": map[string]any{},
		},
	}

	failPull := true
	h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if failPull && method == http.MethodPost && strings.HasPrefix(reqPath, "/images/create") {
			return nil, true, errors.New("simulated X11 image pull failure")
		}
		if method == http.MethodGet && strings.HasPrefix(reqPath, "/containers/") && strings.HasSuffix(reqPath, "/json") && reqPath != "/containers/octo-gateway-agent/json" {
			parts := strings.Split(strings.TrimSuffix(reqPath, "/json"), "/")
			if len(parts) == 3 {
				name := parts[2]
				h.docker.mu.Lock()
				c, ok := h.docker.containers[name]
				h.docker.mu.Unlock()
				if !ok {
					return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, true, nil
				}
				return &DockerResponse{
					Status: 200,
					Body: map[string]any{
						"Id":     name,
						"State":  map[string]any{"Running": c.Running, "Paused": c.Paused},
						"Config": map[string]any{"Image": c.Config["Image"], "Labels": c.Config["Labels"], "User": c.Config["User"]},
					},
				}, true, nil
			}
		}
		return nil, false, nil
	}

	lastChownOf := func(target string) (int, int, bool) {
		h.afs.mu.Lock()
		defer h.afs.mu.Unlock()
		for i := len(h.afs.chownCalls) - 1; i >= 0; i-- {
			if h.afs.chownCalls[i].path == target {
				return h.afs.chownCalls[i].uid, h.afs.chownCalls[i].gid, true
			}
		}
		return 0, 0, false
	}

	refresher := CreateTokenRefresher(h.d)
	state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, refresher)
	if err == nil || !strings.Contains(err.Error(), "X11 image pull failure") {
		t.Fatalf("expected X11 image pull failure, got %v", err)
	}

	gwTokDir := h.d.StateRoot + "/tokens/gateway-broker-sa-token"
	gwTokFile := gwTokDir + "/token"
	// While 999 gateway survives the failed X11 pull, its private token must remain owned by 999:999!
	for _, p := range []string{gwTokDir, gwTokFile} {
		uid, gid, ok := lastChownOf(p)
		if !ok || uid != GatewayUID || gid != GatewayGID {
			t.Fatalf("during failed X11 pull, %s owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, GatewayUID, GatewayGID)
		}
	}

	// Once pull recovers, old 999 gateway stops and token ownership transitions to X11 1000:1000 before starting X11 gateway.
	failPull = false
	clock.Add(30_000)
	if _, err := ConvergeOnce(t.Context(), h.d, state, nil, refresher); err != nil {
		t.Fatalf("ConvergeOnce after X11 pull recovery: %v", err)
	}
	for _, p := range []string{gwTokDir, gwTokFile} {
		uid, gid, ok := lastChownOf(p)
		if !ok || uid != DesktopUID || gid != DesktopGID {
			t.Fatalf("after X11 replacement, %s owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, DesktopUID, DesktopGID)
		}
	}
}

func TestTokenRefresherMaintainsConsistentLockOrderWithActiveBundle(t *testing.T) {
	t.Run("interleaved SetBundle vs SetBundle never diverges latestBundle and activeTokenBundle", func(t *testing.T) {
		h := newAgentHarness(nil, newAtomicClock(1_000), nil, nil, nil, "")
		refresher := CreateTokenRefresher(h.d)
		bA := homeBundleFixture()
		bA.Version = "vA"
		bB := homeBundleFixture()
		bB.Version = "vB"

		var wg sync.WaitGroup
		for i := 0; i < 64; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				refresher.SetBundle(bA)
			}()
			go func() {
				defer wg.Done()
				refresher.SetBundle(bB)
			}()
		}
		wg.Wait()

		latest := refresher.LatestBundle()
		h.d.tokenWriteMu.Lock()
		active := h.d.activeTokenBundle
		h.d.tokenWriteMu.Unlock()
		if latest == nil || latest != active {
			t.Fatalf("latestBundle (%p) diverged from activeTokenBundle (%p)", latest, active)
		}
	})

	t.Run("interleaved Refresh vs SetBundle converges to active bundle without divergence", func(t *testing.T) {
		h := newAgentHarness(nil, newAtomicClock(1_000), nil, nil, nil, "")
		refresher := CreateTokenRefresher(h.d)
		bA := homeBundleFixture()
		bA.Version = "vA"
		bB := homeBundleFixture()
		bB.Version = "vB"
		bB.Kubernetes = &GatewayVmKubernetes{APIHost: "10.128.0.2", APIPort: "443", CACert: "CA-B"}

		var wg sync.WaitGroup
		for i := 0; i < 32; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = refresher.Refresh(t.Context(), bA)
			}()
			go func() {
				defer wg.Done()
				refresher.SetBundle(bB)
			}()
		}
		wg.Wait()

		latest := refresher.LatestBundle()
		h.d.tokenWriteMu.Lock()
		active := h.d.activeTokenBundle
		h.d.tokenWriteMu.Unlock()
		if latest == nil || latest != active {
			t.Fatalf("latestBundle (%p) diverged from activeTokenBundle (%p)", latest, active)
		}
		// A subsequent Refresh(nil) must commit (not be silently discarded as superseded).
		refresher.SetBundle(bB)
		if _, err := refresher.Refresh(t.Context(), nil); err != nil {
			t.Fatalf("final Refresh(nil): %v", err)
		}
		if got := h.afs.files[h.d.StateRoot+"/tokens/k8s-api-token/ca.crt"].content; got != "CA-B" {
			t.Fatalf("final CA cert = %q, want CA-B", got)
		}
	})

	t.Run("ConvergeOnce superseding an in-flight runLoop causes runLoop to commit the newer bundle", func(t *testing.T) {
		b1 := homeBundleFixture()
		b1.Version = "v1"
		b1.Kubernetes = &GatewayVmKubernetes{APIHost: "10.128.0.2", APIPort: "443", CACert: "CA-1"}
		b2 := homeBundleFixture()
		b2.Version = "v2"
		b2.Kubernetes = &GatewayVmKubernetes{APIHost: "10.128.0.2", APIPort: "443", CACert: "CA-2"}

		clock := newAtomicClock(1_000)
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b2, nil) }, clock, nil, nil, nil, "")
		refresher := CreateTokenRefresher(h.d)
		refresher.SetBundle(b1)

		firstFetchStarted := make(chan struct{})
		releaseFirstFetch := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseFirstFetch) }) }
		defer release()

		var idSeq atomic.Int32
		h.meta.identityTokenFn = func(_ context.Context, _ string) (string, error) {
			n := idSeq.Add(1)
			if n == 1 {
				close(firstFetchStarted)
				<-releaseFirstFetch
				return "tok-v1", nil
			}
			return "tok-v2", nil
		}

		// Launch background Refresh for b1 and pause it during metadata fetch.
		refreshDone := make(chan error, 1)
		go func() {
			_, err := refresher.Refresh(t.Context(), nil)
			refreshDone <- err
		}()
		<-firstFetchStarted

		// While runLoop is fetching b1, ConvergeOnce runs with b2, atomically advancing
		// latestBundle, bundleVersion, and activeTokenBundle via refresher.SetBundle(b2).
		convergeDone := make(chan error, 1)
		go func() {
			_, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, refresher)
			convergeDone <- err
		}()

		// Wait until ConvergeOnce has installed b2 into refresher, then release b1's fetch.
		waitUntil(t, 2*time.Second, func() bool {
			return refresher.LatestBundle() != nil && refresher.LatestBundle().Version == "v2"
		})
		release()

		if err := <-refreshDone; err != nil {
			t.Fatalf("background refresh: %v", err)
		}
		if err := <-convergeDone; err != nil {
			t.Fatalf("ConvergeOnce(b2): %v", err)
		}
		if got := h.afs.files[h.d.StateRoot+"/tokens/gateway-broker-sa-token/token"].content; got != "tok-v2" {
			t.Fatalf("token after superseding runLoop = %q, want tok-v2", got)
		}
		if got := h.afs.files[h.d.StateRoot+"/tokens/k8s-api-token/ca.crt"].content; got != "CA-2" {
			t.Fatalf("CA cert after superseding runLoop = %q, want CA-2", got)
		}
	})
}

func TestConvergeOnceRevokesSudoBeforeReplacementWhenBuilderIdentityChanges(t *testing.T) {
	t.Run("revokes passwordless sudo before replacing containers on owner change and clears on empty identity", func(t *testing.T) {
		b := homeBundleFixture()
		b.AllowPasswordlessSudo = true
		b.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-alice", BuilderSlug: "alice"}

		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		h.d.SudoModeFile = h.d.StateRoot + "/run-octogee/allow-passwordless-sudo"
		h.d.BuilderIdentityFile = h.d.StateRoot + "/run-octogee/builder-identity.json"

		var (
			mu         sync.Mutex
			sudoEvents []string
			record     bool
		)
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			writeFileFn: func(p, content string, mode os.FileMode) error {
				mu.Lock()
				if record && p == h.d.SudoModeFile {
					sudoEvents = append(sudoEvents, "sudo:"+strings.TrimSpace(content))
				}
				mu.Unlock()
				return h.afs.WriteFile(p, content, mode)
			},
		}
		h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			mu.Lock()
			if record && method == http.MethodPost && reqPath == "/containers/octogee-gateway/start" {
				sudoEvents = append(sudoEvents, "start:octogee-gateway")
			}
			mu.Unlock()
			return nil, false, nil
		}

		// Tick 1: Alice converges with allowPasswordlessSudo=true.
		state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatalf("tick 1 (alice): %v", err)
		}
		if got := h.afs.files[h.d.SudoModeFile].content; got != "true\n" {
			t.Fatalf("tick 1 sudo mode = %q, want true", got)
		}

		// Tick 2: Owner changes from Alice to Bob on a clean home (still allowPasswordlessSudo=true).
		// Must revoke sudo to false BEFORE starting Bob's gateway, then re-enable true AFTER.
		b.Version = "v2"
		b.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-bob", BuilderSlug: "bob"}
		delete(h.afs.files, h.d.StateRoot+"/volumes/data/.openclaw/"+UserClaimFile)
		mu.Lock()
		record = true
		sudoEvents = nil
		mu.Unlock()

		state, err = ConvergeOnce(t.Context(), h.d, state, nil, nil)
		if err != nil {
			t.Fatalf("tick 2 (bob): %v", err)
		}
		mu.Lock()
		gotEvents := append([]string(nil), sudoEvents...)
		sudoEvents = nil
		mu.Unlock()
		revokeIdx := slices.Index(gotEvents, "sudo:false")
		startIdx := slices.Index(gotEvents, "start:octogee-gateway")
		enableIdx := slices.Index(gotEvents, "sudo:true")
		if revokeIdx < 0 || startIdx < 0 || enableIdx < 0 || !(revokeIdx < startIdx && startIdx < enableIdx) {
			t.Fatalf("expected sudo:false < start:octogee-gateway < sudo:true on owner change, got %v", gotEvents)
		}

		// Tick 3: BuilderIdentity cleared while allowPasswordlessSudo=true must also revoke before replacement.
		b.Version = "v3"
		b.BuilderIdentity = nil
		if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
			t.Fatalf("tick 3 (cleared identity): %v", err)
		}
		mu.Lock()
		clearEvents := append([]string(nil), sudoEvents...)
		mu.Unlock()
		revokeIdx = slices.Index(clearEvents, "sudo:false")
		startIdx = slices.Index(clearEvents, "start:octogee-gateway")
		enableIdx = slices.Index(clearEvents, "sudo:true")
		if revokeIdx < 0 || startIdx < 0 || enableIdx < 0 || !(revokeIdx < startIdx && startIdx < enableIdx) {
			t.Fatalf("expected sudo:false < start:octogee-gateway < sudo:true when identity cleared, got %v", clearEvents)
		}
	})

	t.Run("keeps passwordless sudo revoked when identity write fails on owner change", func(t *testing.T) {
		b := homeBundleFixture()
		b.AllowPasswordlessSudo = true
		b.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-alice", BuilderSlug: "alice"}

		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		h.d.SudoModeFile = h.d.StateRoot + "/run-octogee/allow-passwordless-sudo"
		h.d.BuilderIdentityFile = h.d.StateRoot + "/run-octogee/builder-identity.json"

		failIdentWrite := false
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			writeFileFn: func(p, content string, mode os.FileMode) error {
				if failIdentWrite && p == h.d.BuilderIdentityFile {
					return errors.New("simulated builder-identity write failure")
				}
				return h.afs.WriteFile(p, content, mode)
			},
		}

		state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatalf("initial ConvergeOnce: %v", err)
		}
		if got := h.afs.files[h.d.SudoModeFile].content; got != "true\n" {
			t.Fatalf("initial sudo mode = %q, want true", got)
		}

		// Owner changes to Bob while writing builder-identity.json fails:
		// passwordless sudo must already be revoked to false and stay false!
		b.Version = "v2"
		b.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-bob", BuilderSlug: "bob"}
		failIdentWrite = true
		if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err == nil || !strings.Contains(err.Error(), "builder-identity write failure") {
			t.Fatalf("expected builder-identity write failure, got %v", err)
		}
		if got := h.afs.files[h.d.SudoModeFile].content; got != "false\n" {
			t.Fatalf("sudo mode after identity write failure = %q, want false", got)
		}
	})
}

func TestEnsureHostDirDetectsRootDriftOnWarmNonOSCacheAndSkipsSubtreeWalk(t *testing.T) {
	h := newAgentHarness(nil, nil, nil, nil, nil, "")
	dir := h.d.StateRoot + "/volumes/data"
	sub := dir + "/nested"
	child := sub + "/file.txt"
	h.afs.dirs[dir] = true
	h.afs.dirs[sub] = true
	h.afs.files[child] = fakeAgentFile{content: "x", mode: 0o600}

	rootUID := uint32(GatewayUID)
	rootGID := uint32(GatewayGID)
	rootMode := uint32(0o700)
	var readDirCalls, lstatCalls int
	afs := &hookedAgentFs{
		AgentFs: h.afs,
		readDirFn: func(p string) ([]string, error) {
			readDirCalls++
			return h.afs.ReadDir(p)
		},
		lstatFn: func(p string) (fs.FileInfo, error) {
			lstatCalls++
			info, err := h.afs.Lstat(p)
			if err != nil {
				return nil, err
			}
			st := &syscall.Stat_t{Uid: GatewayUID, Gid: GatewayGID}
			if p == dir {
				st.Uid = rootUID
				st.Gid = rootGID
				if rootMode == 0o700 {
					st.Mode = 0o700
				} else {
					st.Mode = 0o755
				}
			} else if info.IsDir() {
				st.Mode = 0o700
			} else {
				st.Mode = 0o600
			}
			return statFileInfo{FileInfo: info, st: st}, nil
		},
	}

	var cache hostDirPermissionCache
	beforeCalls := 0
	before := func() error {
		beforeCalls++
		return nil
	}

	// Cold cache: compliant tree records cache without calling beforeMigrate.
	if err := ensureHostDirWithCache(afs, &cache, h.d.StateRoot, dir, GatewayUID, GatewayGID, 0o700, false, before); err != nil {
		t.Fatalf("cold cache ensureHostDirWithCache: %v", err)
	}
	if beforeCalls != 0 {
		t.Fatalf("cold compliant tree called beforeMigrate %d times, want 0", beforeCalls)
	}

	// Warm cache hit with intact root metadata: zero ReadDir calls (no subtree walk) and no beforeMigrate.
	readDirCalls = 0
	lstatCalls = 0
	if err := ensureHostDirWithCache(afs, &cache, h.d.StateRoot, dir, GatewayUID, GatewayGID, 0o700, false, before); err != nil {
		t.Fatalf("warm cache ensureHostDirWithCache: %v", err)
	}
	if readDirCalls != 0 {
		t.Fatalf("warm cache hit performed %d ReadDir calls, want 0", readDirCalls)
	}
	if lstatCalls == 0 {
		t.Fatal("expected warm cache hit to Lstat root directory for drift detection")
	}
	if beforeCalls != 0 {
		t.Fatalf("warm cache hit called beforeMigrate %d times, want 0", beforeCalls)
	}

	// Mutate root metadata on fake AgentFs between converges (mode 0755, uid 1000):
	// warm cache hit MUST detect root drift via Lstat, invoke beforeMigrate, and re-migrate!
	rootUID = DesktopUID
	rootMode = 0o755
	if err := ensureHostDirWithCache(afs, &cache, h.d.StateRoot, dir, GatewayUID, GatewayGID, 0o700, false, before); err != nil {
		t.Fatalf("drifted root ensureHostDirWithCache: %v", err)
	}
	if beforeCalls != 1 {
		t.Fatalf("drifted root beforeCalls = %d, want 1", beforeCalls)
	}
	if readDirCalls == 0 {
		t.Fatal("expected drifted root to trigger recursive migration walk")
	}
}

func TestConvergeOnceRemovesMirroredVNCPasswordOnDisableOrX11Switch(t *testing.T) {
	t.Run("removes stale mirrored VNC password when hostDesktopAuth transitions enabled to disabled", func(t *testing.T) {
		b := homeBundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
		h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
		h.afs.files[desktopPasswordFixture] = fakeAgentFile{content: "secret-vnc\n", mode: 0o600}
		mirroredPath := gatewayDesktopAuthDir("/srv/octogee") + "/password"

		// Tick 1: desktop auth enabled -> mirrored password is created.
		state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatalf("tick 1 (enabled): %v", err)
		}
		if got, ok := h.afs.files[mirroredPath]; !ok || got.content != "secret-vnc\n" {
			t.Fatalf("tick 1 mirrored password = (%v, %q), want secret-vnc", ok, got.content)
		}

		// Tick 2: host desktop auth disabled (re-probed as false) -> stale mirrored password MUST be removed.
		h.docker.hostBin["octo-desktop-openclaw-vnc"] = false
		state.HostDesktopAuth = nil
		if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
			t.Fatalf("tick 2 (disabled): %v", err)
		}
		if _, exists := h.afs.files[mirroredPath]; exists {
			t.Fatal("expected stale mirrored VNC password to be removed when desktop auth is disabled")
		}
	})

	t.Run("removes stale mirrored VNC password when switching from non-X11 to X11", func(t *testing.T) {
		b := homeBundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
		h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
		h.afs.files[desktopPasswordFixture] = fakeAgentFile{content: "secret-vnc\n", mode: 0o600}
		mirroredPath := gatewayDesktopAuthDir("/srv/octogee") + "/password"

		state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatalf("tick 1 (omarchy): %v", err)
		}
		if _, exists := h.afs.files[mirroredPath]; !exists {
			t.Fatal("expected mirrored VNC password after non-X11 converge")
		}

		// Switch bundle to X11 -> stale mirrored password must be removed even if source dir is unreadable.
		b.Version = "v2"
		b.Desktop = strPtr("x11")
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			readFileFn: func(p string) (*string, error) {
				if strings.HasPrefix(p, desktopPasswordFixture) {
					return nil, errors.New("source dir unavailable on X11")
				}
				return h.afs.ReadFile(p)
			},
		}
		if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
			t.Fatalf("tick 2 (x11): %v", err)
		}
		if _, exists := h.afs.files[mirroredPath]; exists {
			t.Fatal("expected stale mirrored VNC password to be removed when switching to X11")
		}
	})
}

func TestConvergeGivesTheEdgeTheDesktopControlSecret(t *testing.T) {
	for desktop, user := range map[string]int{"omarchy": GatewayUID, "x11": DesktopUID} {
		t.Run(desktop, func(t *testing.T) {
			b := homeBundleFixture()
			b.Desktop = strPtr(desktop)
			h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
			h.afs.files[DesktopControlSecretFile] = fakeAgentFile{content: "first-boot-secret\n", mode: 0o400}
			refresher := CreateTokenRefresher(h.d)
			if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, refresher); err != nil {
				t.Fatal(err)
			}

			var dir string
			binds, _ := h.docker.containers["octogee-gateway-edge"].Config["HostConfig"].(map[string]any)["Binds"].([]any)
			for _, bind := range binds {
				if host, ok := strings.CutSuffix(bind.(string), ":"+GatewayEdgeDesktopControlSecretDir+":ro"); ok {
					dir = host
				}
			}
			if dir == "" {
				t.Fatalf("edge has no control secret mount: %v", binds)
			}
			owner := func(path string) int {
				uid := -1
				for _, call := range h.afs.chownCalls {
					if call.path == path {
						uid = call.uid
					}
				}
				return uid
			}
			check := func(want string) {
				t.Helper()
				file := dir + "/secret"
				if h.afs.files[file].content != want || owner(file) != user || owner(dir) != user || h.afs.chmods[file] != 0o600 || h.afs.chmods[dir] != 0o700 {
					t.Fatalf("edge secret = %q owner %d (dir %d) mode %o (dir %o)", h.afs.files[file].content, owner(file), owner(dir), h.afs.chmods[file], h.afs.chmods[dir])
				}
			}
			check("first-boot-secret\n")

			h.afs.files[DesktopControlSecretFile] = fakeAgentFile{content: "second-boot-secret\n", mode: 0o400}
			if _, err := refresher.Refresh(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			check("second-boot-secret\n")
		})
	}
}

// Docker refuses a bind in Mounts whose source the host lacks. VM images from
// before the user split do not share /run/octogee with the agent.
func TestConvergeStartsServicesOnAnOlderVMImage(t *testing.T) {
	b := homeBundleFixture()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	h.docker.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method != http.MethodPost || !strings.HasPrefix(reqPath, "/containers/create") {
			return nil, false, nil
		}
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, true, err
		}
		var config struct {
			HostConfig struct {
				Mounts []struct{ Type, Source string }
			}
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			return nil, true, err
		}
		for _, mount := range config.HostConfig.Mounts {
			if mount.Type == "bind" && strings.HasPrefix(mount.Source, "/run/octogee/") {
				return &DockerResponse{Status: 400, Body: map[string]any{"message": "bind source path does not exist: " + mount.Source}}, true, nil
			}
		}
		return nil, false, nil
	}
	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, CreateTokenRefresher(h.d)); err != nil {
		t.Fatal(err)
	}
	if c := h.docker.containers["octogee-gateway"]; c == nil || !c.Running {
		t.Fatalf("gateway did not start: %+v", c)
	}
}

func TestTheGatewayOwnsItsUserClaim(t *testing.T) {
	for _, desktop := range []string{"omarchy", "x11"} {
		t.Run(desktop, func(t *testing.T) {
			b := homeBundleFixture()
			b.Desktop = strPtr(desktop)
			h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
			if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, CreateTokenRefresher(h.d)); err != nil {
				t.Fatal(err)
			}
			user, _ := h.docker.containers["octogee-gateway"].Config["User"].(string)
			home := h.d.StateRoot + "/volumes/data/.openclaw"
			for _, path := range []string{home, home + "/" + UserClaimFile} {
				var owner string
				for _, call := range h.afs.chownCalls {
					if call.path == path {
						owner = fmt.Sprintf("%d:%d", call.uid, call.gid)
					}
				}
				if owner != user {
					t.Fatalf("%s belongs to %q, the gateway runs as %s", path, owner, user)
				}
			}
		})
	}
}

func TestTheGatewayGetsTheDesktopsPassword(t *testing.T) {
	b := homeBundleFixture()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir(h.d.StateRoot)
	password := "from-the-desktop\n"
	h.docker.desktopPassword = func() (*string, error) { return &password, nil }
	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
		t.Fatal(err)
	}
	var dir string
	binds, _ := h.docker.containers["octogee-gateway"].Config["HostConfig"].(map[string]any)["Binds"].([]any)
	for _, bind := range binds {
		if host, ok := strings.CutSuffix(bind.(string), ":"+GatewayHostDesktopAuthDir+":ro"); ok {
			dir = host
		}
	}
	if !strings.HasPrefix(dir, h.d.StateRoot+"/") {
		t.Fatalf("the gateway reads the password from %q, which an older VM image does not share with the agent", dir)
	}
	if got := h.afs.files[dir+"/password"].content; got != password {
		t.Fatalf("gateway password = %q, want the desktop's", got)
	}

	status := http.StatusInternalServerError
	h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodGet && strings.Contains(reqPath, "/archive?") {
			return &DockerResponse{Status: status, Body: map[string]any{"message": "desktop session is starting"}}, true, nil
		}
		return nil, false, nil
	}
	if err := SyncDesktopVNCAuth(t.Context(), h.d); err != nil || h.afs.files[dir+"/password"].content != password {
		t.Fatalf("an unreadable desktop must not take the password away: %v", err)
	}
	status = http.StatusNotFound
	if err := SyncDesktopVNCAuth(t.Context(), h.d); err != nil {
		t.Fatal(err)
	}
	if _, exists := h.afs.files[dir+"/password"]; exists {
		t.Fatal("the gateway keeps a password the desktop no longer has")
	}
}

func TestConvergeRemovesTheControlSecretWithTheEdge(t *testing.T) {
	b := homeBundleFixture()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	h.afs.files[DesktopControlSecretFile] = fakeAgentFile{content: "host-secret\n", mode: 0o400}
	copies := func() (paths []string) {
		for path, file := range h.afs.files {
			if path != DesktopControlSecretFile && file.content == "host-secret\n" {
				paths = append(paths, path)
			}
		}
		return paths
	}
	refresher := CreateTokenRefresher(h.d)
	state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, refresher)
	if err != nil {
		t.Fatal(err)
	}
	if len(copies()) != 1 {
		t.Fatalf("copies for the edge = %v, want one", copies())
	}

	b = homeBundleFixture()
	b.Version = "without-edge"
	b.Containers = slices.DeleteFunc(b.Containers, func(c GatewayVmRuntimeContainer) bool { return c.Name == "gateway-edge" })
	for range 2 {
		if state, err = ConvergeOnce(t.Context(), h.d, state, nil, refresher); err != nil {
			t.Fatal(err)
		}
		if len(copies()) != 0 {
			t.Fatalf("copies without an edge = %v", copies())
		}
	}
}

func TestNoBundleVolumeReachesTheEdgeControlSecret(t *testing.T) {
	b := homeBundleFixture()
	plan, err := PlanBundle(b, PlanContext{StateRoot: "/srv/octogee", InstanceID: "4242"})
	if err != nil {
		t.Fatal(err)
	}
	var secretDir string
	for _, bind := range *plan.Services[1].Config.HostConfig.Binds {
		if host, ok := strings.CutSuffix(bind, ":"+GatewayEdgeDesktopControlSecretDir+":ro"); ok {
			secretDir = host
		}
	}
	name := secretDir[strings.LastIndex(secretDir, "/")+1:]
	for _, kind := range []string{"identityToken", "kubernetesApi", "emptyDir"} {
		for _, volume := range []string{name, "desktop-control-edge"} {
			host, err := VolumeHostPath("/srv/octogee", GatewayVmRuntimeVolume{Name: volume, Kind: kind})
			if err != nil {
				t.Fatal(err)
			}
			if bindsReach([]string{host}, secretDir) {
				t.Fatalf("%s volume %q at %s reaches the control secret at %s", kind, volume, host, secretDir)
			}
		}
	}
}

func TestTokenVolumeOwnerIDsWithBothEdgeAndNonEdgeMismatchOrderIndependent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		edgeFirst bool
	}{
		{name: "gateway-edge listed first", edgeFirst: true},
		{name: "non-edge gateway listed first", edgeFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := homeBundleFixture()
			b.Desktop = strPtr("x11")
			// Share gateway-broker-sa-token across BOTH gateway and gateway-edge (2-way EdgeGID share).
			var gwC, edgeC GatewayVmRuntimeContainer
			for _, c := range b.Containers {
				if c.Name == "gateway" {
					gwC = c
				} else if c.Name == "gateway-edge" {
					edgeC = c
				}
			}
			edgeC.Mounts = append(edgeC.Mounts, GatewayVmRuntimeMount{
				Volume:    "gateway-broker-sa-token",
				MountPath: "/var/run/secrets/shared-broker",
				ReadOnly:  true,
			})
			if tc.edgeFirst {
				b.Containers = []GatewayVmRuntimeContainer{edgeC, gwC}
			} else {
				b.Containers = []GatewayVmRuntimeContainer{gwC, edgeC}
			}

			h := newAgentHarness(nil, newAtomicClock(1_000), nil, nil, nil, "")
			h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
				Running: true,
				Config:  map[string]any{"User": "999:999"},
			}
			h.docker.containers["octogee-gateway-edge"] = &fakeContainerEntry{
				Running: true,
				Config:  map[string]any{"User": "1000:1000"},
			}
			h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
				if method == http.MethodGet && strings.HasPrefix(reqPath, "/containers/") && strings.HasSuffix(reqPath, "/json") && reqPath != "/containers/octo-gateway-agent/json" {
					name := strings.TrimPrefix(strings.TrimSuffix(reqPath, "/json"), "/containers/")
					h.docker.mu.Lock()
					c, ok := h.docker.containers[name]
					h.docker.mu.Unlock()
					if !ok {
						return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, true, nil
					}
					return &DockerResponse{
						Status: 200,
						Body: map[string]any{
							"Id":     name,
							"State":  map[string]any{"Running": c.Running},
							"Config": map[string]any{"User": c.Config["User"]},
						},
					}, true, nil
				}
				return nil, false, nil
			}

			uid, gid, dirMode, fileMode, err := tokenVolumeOwnerIDs(t.Context(), h.d, b, "gateway-broker-sa-token")
			if err != nil {
				t.Fatalf("tokenVolumeOwnerIDs: %v", err)
			}
			if uid != GatewayUID || gid != DesktopGID || dirMode != 0o770 || fileMode != 0o640 {
				t.Fatalf("got (%d:%d %04o/%04o), want (%d:%d 0770/0640)", uid, gid, dirMode, fileMode, GatewayUID, DesktopGID)
			}
		})
	}
}

func TestConvergeOnceColdCacheWithSymlinkInVolumeDoesNotRemoveContainers(t *testing.T) {
	t.Run("OS compliance walk skips valid and dangling symlinks on cold cache after migration", func(t *testing.T) {
		uid, gid := os.Getuid(), os.Getgid()
		stateRoot := t.TempDir()
		dataDir := filepath.Join(stateRoot, "volumes", "data")
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, "state.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("state.json", filepath.Join(dataDir, "current.json")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("nonexistent-target", filepath.Join(dataDir, "dangling.link")); err != nil {
			t.Fatal(err)
		}
		if err := MigrateScratchDir(dataDir, uid, gid, 0o700); err != nil {
			t.Fatalf("MigrateScratchDir: %v", err)
		}

		var coldCache hostDirPermissionCache
		beforeCalled := false
		if err := ensureHostDirWithCache(osAgentFs{}, &coldCache, stateRoot, dataDir, uid, gid, 0o700, false, func() error {
			beforeCalled = true
			return nil
		}); err != nil {
			t.Fatalf("ensureHostDirWithCache on cold cache with symlinks: %v", err)
		}
		if beforeCalled {
			t.Fatal("expected cold-cache compliance check to pass on migrated tree containing symlinks without invoking beforeMigrate")
		}
		dataInfo, err := os.Lstat(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		if wantShape := hostDirCacheShape(uid, gid, sharedDirRootMode(0o700), dataInfo); !coldCache.Has(dataDir, wantShape) {
			t.Fatalf("expected coldCache to record %s=%s", dataDir, wantShape)
		}
	})

	t.Run("steady ConvergeOnce with cold cache and symlink inside volume removes zero containers", func(t *testing.T) {
		b := bundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")

		// Tick 1 converges normally so containers match the runtime bundle and HostDesktopAuth is cached.
		state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatalf("initial ConvergeOnce: %v", err)
		}

		dataDir := h.d.StateRoot + "/volumes/data"
		docsDir := h.d.StateRoot + "/desktop-home/Documents"
		h.afs.dirs[dataDir] = true
		h.afs.files[dataDir+"/state.json"] = fakeAgentFile{content: "{}", mode: 0o600}
		h.afs.files[dataDir+"/latest.json"] = fakeAgentFile{content: "", mode: os.ModeSymlink | 0o777}
		h.afs.dirs[docsDir] = true
		h.afs.files[docsDir+"/link.md"] = fakeAgentFile{content: "", mode: os.ModeSymlink | 0o777}

		type dirSpec struct {
			prefix   string
			uid, gid int
			dirMode  os.FileMode
		}
		var specs []dirSpec
		for _, vol := range b.Volumes {
			if vol.Kind != "emptyDir" {
				continue
			}
			vDir, err := VolumeHostPath(h.d.StateRoot, vol)
			if err != nil {
				t.Fatal(err)
			}
			vUID, vGID, vMode, _ := volumeOwnerIDs(b, vol.Name)
			specs = append(specs, dirSpec{prefix: vDir, uid: vUID, gid: vGID, dirMode: vMode})
		}
		specs = append(specs, dirSpec{prefix: docsDir, uid: GatewayUID, gid: SharedVolumeGID, dirMode: 0o770})

		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			lstatFn: func(p string) (fs.FileInfo, error) {
				info, err := h.afs.Lstat(p)
				if err != nil {
					return nil, err
				}
				if info.Mode()&os.ModeSymlink != 0 {
					// Symlink with distinct UID/GID must still be skipped so post-migration trees pass.
					return statFileInfo{FileInfo: info, st: &syscall.Stat_t{Uid: 0, Gid: 0, Mode: syscall.S_IFLNK | 0o777}}, nil
				}
				for _, sp := range specs {
					if p == sp.prefix || strings.HasPrefix(p, sp.prefix+"/") {
						st := &syscall.Stat_t{Uid: uint32(sp.uid), Gid: uint32(sp.gid)}
						if info.IsDir() {
							if sp.dirMode&0o070 == 0o070 {
								st.Mode = 0o2770
							} else {
								st.Mode = 0o700
							}
						} else if sp.dirMode&0o070 == 0o070 {
							st.Mode = 0o660
						} else {
							st.Mode = 0o600
						}
						return statFileInfo{FileInfo: info, st: st}, nil
					}
				}
				return info, nil
			},
		}

		// Cold cache on restart: must NOT remove any running container.
		h.d.hostDirCache = hostDirPermissionCache{}
		var removed []string
		var rmMu sync.Mutex
		h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/") {
				rmMu.Lock()
				removed = append(removed, reqPath)
				rmMu.Unlock()
			}
			return nil, false, nil
		}

		if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
			t.Fatalf("steady ConvergeOnce with cold cache and symlink: %v", err)
		}
		if len(removed) != 0 {
			t.Fatalf("expected zero container removals on cold-cache steady converge with symlinks, removed=%v", removed)
		}

		// Root directory being a symlink must still fail compliance.
		symlinkRootFs := &hookedAgentFs{
			AgentFs: h.afs,
			lstatFn: func(p string) (fs.FileInfo, error) {
				if p == dataDir {
					return fakeFileInfo{name: "data", mode: os.ModeSymlink | 0o777}, nil
				}
				return h.afs.Lstat(p)
			},
		}
		if compliant, err := hostDirTreeCompliantAgentFs(symlinkRootFs, dataDir, GatewayUID, GatewayGID, 0o700); err != nil || compliant {
			t.Fatalf("symlink root compliance = (%v, %v), want (false, nil)", compliant, err)
		}
	})
}

func TestConvergeOncePartialVolumeFailureStillStartsUnrelatedSelectedService(t *testing.T) {
	b := bundleFixture()
	b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "edge-broken", Kind: "emptyDir"})
	b.Containers[1].Mounts = append(b.Containers[1].Mounts, GatewayVmRuntimeMount{Volume: "edge-broken", MountPath: "/edge-cache"})

	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	initSpec := PlanInitSpec(plan)
	// Both gateway and gateway-edge have stale specs and run as legacy 1000:1000, so WriteTokens
	// initially sets gateway token ownership to 1000:1000 and DecideConvergence selects BOTH for applyServices.
	for _, svc := range plan.Services {
		h.docker.containers[svc.Name] = &fakeContainerEntry{
			Running: true,
			Config: map[string]any{
				"Image":      "old:v0",
				"User":       "1000:1000",
				"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "stale-" + svc.Name, InitSpecLabel: initSpec},
				"HostConfig": map[string]any{},
			},
		}
	}

	var evMu sync.Mutex
	var events []string
	tokDir := h.d.StateRoot + "/tokens/gateway-broker-sa-token"
	tokFile := tokDir + "/token"
	edgeBrokenDir := h.d.StateRoot + "/volumes/edge-broken"
	h.d.Fs = &hookedAgentFs{
		AgentFs: h.afs,
		chownFn: func(p string, uid, gid int) error {
			if p == edgeBrokenDir {
				return errors.New("simulated edge-broken chown failure")
			}
			if (p == tokDir || p == tokFile) && uid == GatewayUID && gid == GatewayGID {
				evMu.Lock()
				events = append(events, "token-reconcile:"+p)
				evMu.Unlock()
			}
			return h.afs.Chown(p, uid, gid)
		},
	}
	h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodGet && strings.HasPrefix(reqPath, "/containers/") && strings.HasSuffix(reqPath, "/json") && reqPath != "/containers/octo-gateway-agent/json" {
			name := strings.TrimPrefix(strings.TrimSuffix(reqPath, "/json"), "/containers/")
			h.docker.mu.Lock()
			c, ok := h.docker.containers[name]
			h.docker.mu.Unlock()
			if !ok {
				return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, true, nil
			}
			return &DockerResponse{
				Status: 200,
				Body: map[string]any{
					"Id":     name,
					"State":  map[string]any{"Running": c.Running},
					"Config": map[string]any{"User": c.Config["User"], "Labels": c.Config["Labels"]},
				},
			}, true, nil
		}
		if method == http.MethodPost && reqPath == "/containers/octogee-gateway/start" {
			evMu.Lock()
			events = append(events, "start:octogee-gateway")
			evMu.Unlock()
		}
		return nil, false, nil
	}

	_, err = ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "edge-broken") {
		t.Fatalf("expected edge-broken volume error, got %v", err)
	}
	gw := h.docker.containers["octogee-gateway"]
	if gw == nil || !gw.Running {
		t.Fatalf("expected unrelated selected service octogee-gateway to start cleanly, got %+v", gw)
	}
	gwLabels, _ := gw.Config["Labels"].(map[string]any)
	if gotSpec, wantSpec := fmt.Sprint(gwLabels[ContainerSpecLabel]), SpecVersion(plan.Services[0]); gotSpec != wantSpec {
		t.Fatalf("octogee-gateway ContainerSpecLabel = %q, want planned %q", gotSpec, wantSpec)
	}
	if edge := h.docker.containers["octogee-gateway-edge"]; edge != nil && edge.Running {
		t.Fatalf("expected failed-volume service octogee-gateway-edge NOT to start, got %+v", edge)
	}
	// Token ownership must have stepped up from 1000:1000 to 999:999 strictly BEFORE starting octogee-gateway.
	for _, p := range []string{tokDir, tokFile} {
		var uid, gid int
		var ok bool
		h.afs.mu.Lock()
		for i := len(h.afs.chownCalls) - 1; i >= 0; i-- {
			if h.afs.chownCalls[i].path == p {
				uid, gid, ok = h.afs.chownCalls[i].uid, h.afs.chownCalls[i].gid, true
				break
			}
		}
		h.afs.mu.Unlock()
		if !ok || uid != GatewayUID || gid != GatewayGID {
			t.Fatalf("%s final owner = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, GatewayUID, GatewayGID)
		}
	}
	evMu.Lock()
	gotEvents := append([]string(nil), events...)
	evMu.Unlock()
	reconcileDirIdx := slices.Index(gotEvents, "token-reconcile:"+tokDir)
	reconcileFileIdx := slices.Index(gotEvents, "token-reconcile:"+tokFile)
	startIdx := slices.Index(gotEvents, "start:octogee-gateway")
	if reconcileDirIdx < 0 || reconcileFileIdx < 0 || startIdx < 0 || !(reconcileDirIdx < startIdx && reconcileFileIdx < startIdx) {
		t.Fatalf("expected token ownership reconciliation before starting octogee-gateway, got %v", gotEvents)
	}
}

func TestWatchTokenFreshnessDoesNotRecreateRemovedVNCPasswordAfterDisableOrX11(t *testing.T) {
	for _, tc := range []struct {
		name       string
		transition func(t *testing.T, b *GatewayVmRuntimeBundle, h *agentTestHarness, state VmAgentState) VmAgentState
		reenable   bool
	}{
		{
			name: "desktop auth disabled and removed after stale snapshot",
			transition: func(t *testing.T, _ *GatewayVmRuntimeBundle, h *agentTestHarness, state VmAgentState) VmAgentState {
				h.docker.hostBin["octo-desktop-openclaw-vnc"] = false
				state.HostDesktopAuth = nil
				return state
			},
		},
		{
			name: "bundle switched to X11 and removed after stale snapshot",
			transition: func(t *testing.T, b *GatewayVmRuntimeBundle, _ *agentTestHarness, state VmAgentState) VmAgentState {
				b.Version = "v2"
				b.Desktop = strPtr("x11")
				return state
			},
		},
		{
			name: "disabled, removed, and re-enabled after stale snapshot",
			transition: func(t *testing.T, _ *GatewayVmRuntimeBundle, h *agentTestHarness, state VmAgentState) VmAgentState {
				h.docker.hostBin["octo-desktop-openclaw-vnc"] = false
				state.HostDesktopAuth = nil
				return state
			},
			reenable: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := homeBundleFixture()
			h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
			h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
			h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
			h.afs.files[desktopPasswordFixture] = fakeAgentFile{content: "secret-vnc\n", mode: 0o600}
			mirroredPath := gatewayDesktopAuthDir("/srv/octogee") + "/password"

			refresher := CreateTokenRefresher(h.d)
			state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, refresher)
			if err != nil {
				t.Fatalf("tick 1 (enabled): %v", err)
			}
			if _, ok := h.afs.files[mirroredPath]; !ok {
				t.Fatal("expected mirrored VNC password after tick 1")
			}

			// Watcher reads enabled state + generation right before ConvergeOnce disables mirroring.
			latest, desktopAuth, staleGen := refresher.desktopAuthStateWithGen()
			if latest == nil || !bundleUsesMirroredDesktopVNCAuth(latest, desktopAuth) {
				t.Fatalf("expected enabled snapshot before transition, got latest=%v desktopAuth=%v", latest != nil, desktopAuth)
			}

			// ConvergeOnce disables mirroring (or switches to X11) and calls RemoveDesktopVNCAuth.
			state = tc.transition(t, b, h, state)
			state, err = ConvergeOnce(t.Context(), h.d, state, nil, refresher)
			if err != nil {
				t.Fatalf("tick 2 (transition): %v", err)
			}
			if _, exists := h.afs.files[mirroredPath]; exists {
				t.Fatal("expected mirrored VNC password to be removed by tick 2")
			}

			if tc.reenable {
				h.docker.hostBin["octo-desktop-openclaw-vnc"] = true
				state.HostDesktopAuth = nil
				if _, err := ConvergeOnce(t.Context(), h.d, state, nil, refresher); err != nil {
					t.Fatalf("tick 3 (re-enable): %v", err)
				}
				if err := h.afs.Remove(mirroredPath); err != nil {
					t.Fatalf("remove mirrored password before stale sync: %v", err)
				}
			}

			// Resumed watcher tick with stale snapshot/generation must NOT recreate targetDir/password.
			if err := syncDesktopVNCAuthIfCurrent(t.Context(), h.d, staleGen); err != nil {
				t.Fatalf("syncDesktopVNCAuthIfCurrent(staleGen): %v", err)
			}
			if _, exists := h.afs.files[mirroredPath]; exists {
				t.Fatal("stale watcher tick must NOT recreate targetDir/password")
			}
		})
	}

	t.Run("concurrent watchTokenFreshness and ConvergeOnce disable never resurrect removed password", func(t *testing.T) {
		b := homeBundleFixture()
		var fetchCalls atomic.Int32
		tick2Fetched := make(chan struct{})
		var tick2Once sync.Once
		h := newAgentHarness(func() (int, any) {
			if fetchCalls.Add(1) == 2 {
				tick2Once.Do(func() { close(tick2Fetched) })
			}
			return runtimeReplyBody(b, nil)
		}, newAtomicClock(1_000), nil, nil, nil, "")
		h.docker.desktopPassword = func() (*string, error) { return h.d.Fs.ReadFile(desktopPasswordFixture) }
		h.d.DesktopVNCAuthTargetDir = gatewayDesktopAuthDir("/srv/octogee")
		h.afs.files[desktopPasswordFixture] = fakeAgentFile{content: "secret-vnc\n", mode: 0o600}
		mirroredPath := gatewayDesktopAuthDir("/srv/octogee") + "/password"

		refresher := CreateTokenRefresher(h.d)
		state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, refresher)
		if err != nil {
			t.Fatalf("tick 1 (enabled): %v", err)
		}

		srcFile := desktopPasswordFixture
		watcherInSync := make(chan struct{})
		releaseWatcher := make(chan struct{})
		var watcherPauseOnce sync.Once
		var releaseOnce sync.Once
		releaseW := func() { releaseOnce.Do(func() { close(releaseWatcher) }) }
		defer releaseW()
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			readFileFn: func(p string) (*string, error) {
				if p == srcFile {
					watcherPauseOnce.Do(func() {
						close(watcherInSync)
						<-releaseWatcher
					})
				}
				return h.afs.ReadFile(p)
			},
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tickCh := make(chan struct{}, 1)
		stepCh := make(chan struct{})
		sleepFn := func(sctx context.Context, _ time.Duration) {
			select {
			case tickCh <- struct{}{}:
			default:
			}
			select {
			case <-stepCh:
			case <-sctx.Done():
			}
		}
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			watchTokenFreshness(ctx, h.d, refresher, sleepFn)
		}()

		// Advance watcher into an active syncDesktopVNCAuthIfCurrent call and pause it mid-flight.
		<-tickCh
		stepCh <- struct{}{}
		<-watcherInSync

		// Concurrently disable desktop auth via ConvergeOnce while watcher's sync is paused in-flight.
		h.docker.hostBin["octo-desktop-openclaw-vnc"] = false
		state.HostDesktopAuth = nil
		convergeErr := make(chan error, 1)
		go func() {
			_, err := ConvergeOnce(t.Context(), h.d, state, nil, refresher)
			convergeErr <- err
		}()
		<-tick2Fetched

		// Release the paused in-flight watcher sync; ConvergeOnce must serialize after it and remove the password.
		releaseW()
		if err := <-convergeErr; err != nil {
			t.Fatalf("tick 2 (disabled): %v", err)
		}
		<-tickCh
		// Drive several more watcher ticks after disable; password must stay removed.
		for i := 0; i < 5; i++ {
			stepCh <- struct{}{}
			<-tickCh
		}
		cancel()
		<-watchDone

		h.afs.mu.Lock()
		_, exists := h.afs.files[mirroredPath]
		h.afs.mu.Unlock()
		if exists {
			t.Fatal("mirrored VNC password must remain absent after desktop auth disable and subsequent watcher ticks")
		}
	})
}

func TestEnsureSudoPrivilegeModeSerializesConcurrentEnableAndRevoke(t *testing.T) {
	t.Run("paused enable after writing identity cannot overwrite overlapping revoke", func(t *testing.T) {
		bEnable := homeBundleFixture()
		bEnable.AllowPasswordlessSudo = true
		bEnable.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-alice", BuilderSlug: "alice"}

		bRevoke := homeBundleFixture()
		bRevoke.AllowPasswordlessSudo = false
		bRevoke.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-bob", BuilderSlug: "bob"}

		h := newAgentHarness(nil, newAtomicClock(1_000), nil, nil, nil, "")
		h.d.SudoModeFile = h.d.StateRoot + "/run-octogee/allow-passwordless-sudo"
		h.d.BuilderIdentityFile = h.d.StateRoot + "/run-octogee/builder-identity.json"

		identWritten := make(chan struct{})
		releaseEnable := make(chan struct{})
		var identOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseEnable) }) }
		defer release()

		var writeLogMu sync.Mutex
		var writeLog []string
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			writeFileFn: func(p, content string, mode os.FileMode) error {
				err := h.afs.WriteFile(p, content, mode)
				writeLogMu.Lock()
				writeLog = append(writeLog, p+"="+strings.TrimSpace(content))
				writeLogMu.Unlock()
				if p == h.d.BuilderIdentityFile && strings.Contains(content, "uid-alice") {
					identOnce.Do(func() {
						close(identWritten)
						<-releaseEnable
					})
				}
				return err
			},
		}

		enableErr := make(chan error, 1)
		go func() { enableErr <- EnsureSudoPrivilegeMode(h.d, bEnable) }()
		<-identWritten

		revokeStarted := make(chan struct{})
		revokeErr := make(chan error, 1)
		go func() {
			close(revokeStarted)
			revokeErr <- EnsureSudoPrivilegeMode(h.d, bRevoke)
		}()
		<-revokeStarted

		// Revoke must remain serialized behind the paused enable's sudoMu.
		select {
		case err := <-revokeErr:
			t.Fatalf("overlapping revoke completed concurrently before enable released (err=%v)", err)
		default:
		}

		release()
		if err := <-enableErr; err != nil {
			t.Fatalf("enable EnsureSudoPrivilegeMode: %v", err)
		}
		if err := <-revokeErr; err != nil {
			t.Fatalf("revoke EnsureSudoPrivilegeMode: %v", err)
		}

		h.afs.mu.Lock()
		gotMode := h.afs.files[h.d.SudoModeFile].content
		gotIdent := h.afs.files[h.d.BuilderIdentityFile].content
		h.afs.mu.Unlock()
		if gotMode != "false\n" {
			t.Fatalf("final sudo mode = %q, want false (writes=%v)", gotMode, writeLog)
		}
		if !strings.Contains(gotIdent, "uid-bob") {
			t.Fatalf("final builder-identity = %q, want uid-bob", gotIdent)
		}
	})

	t.Run("stale privilege decision generation skips re-enable after overlapping revoke", func(t *testing.T) {
		bEnable := homeBundleFixture()
		bEnable.AllowPasswordlessSudo = true
		bEnable.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-alice", BuilderSlug: "alice"}

		bRevoke := homeBundleFixture()
		bRevoke.AllowPasswordlessSudo = false
		bRevoke.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-bob", BuilderSlug: "bob"}

		h := newAgentHarness(nil, newAtomicClock(1_000), nil, nil, nil, "")
		h.d.SudoModeFile = h.d.StateRoot + "/run-octogee/allow-passwordless-sudo"
		h.d.BuilderIdentityFile = h.d.StateRoot + "/run-octogee/builder-identity.json"

		gen1, err := prepareSudoPrivilegePreReplacement(h.d, bEnable)
		if err != nil {
			t.Fatalf("prepareSudoPrivilegePreReplacement: %v", err)
		}

		// Newer revoke supersedes gen1 before the earlier decision finishes enabling sudo.
		if err := EnsureSudoPrivilegeMode(h.d, bRevoke); err != nil {
			t.Fatalf("EnsureSudoPrivilegeMode(revoke): %v", err)
		}

		// Resumed stale enable with gen1 must be ignored.
		if err := ensureSudoPrivilegeModeIfCurrent(h.d, bEnable, true, gen1); err != nil {
			t.Fatalf("ensureSudoPrivilegeModeIfCurrent(stale gen): %v", err)
		}

		h.afs.mu.Lock()
		gotMode := h.afs.files[h.d.SudoModeFile].content
		gotIdent := h.afs.files[h.d.BuilderIdentityFile].content
		h.afs.mu.Unlock()
		if gotMode != "false\n" {
			t.Fatalf("stale enable re-enabled sudo: mode = %q, want false", gotMode)
		}
		if !strings.Contains(gotIdent, "uid-bob") {
			t.Fatalf("stale enable clobbered revoked identity: %q", gotIdent)
		}
	})
}

func TestTokenVolumeOwnerIDsX11ThreeWayMigrationPreservesAllConsumers(t *testing.T) {
	b := &GatewayVmRuntimeBundle{
		Version:   "v2",
		GatewayID: "b-x",
		Desktop:   strPtr("x11"),
		Volumes:   []GatewayVmRuntimeVolume{{Name: "shared-tok", Kind: "identityToken", Audience: "aud"}},
		Containers: []GatewayVmRuntimeContainer{
			{Name: "gateway", Image: "img:gw", Env: map[string]string{}, Mounts: []GatewayVmRuntimeMount{{Volume: "shared-tok", MountPath: "/tok"}}},
			{Name: GatewayDesktopNodeContainer, Image: "img:desk", Env: map[string]string{}, Mounts: []GatewayVmRuntimeMount{{Volume: "shared-tok", MountPath: "/tok"}}},
			{Name: "gateway-edge", Image: "img:edge", Env: map[string]string{}, Mounts: []GatewayVmRuntimeMount{{Volume: "shared-tok", MountPath: "/tok"}}},
		},
	}

	plan, err := PlanBundle(b, PlanContext{StateRoot: "/srv/octogee", InstanceID: "4242"})
	if err != nil {
		t.Fatalf("PlanBundle: %v", err)
	}
	wantGroup := strconv.Itoa(SharedThreeWayVolumeGID)
	for _, svc := range plan.Services {
		if !slices.Contains(svc.Config.HostConfig.GroupAdd, wantGroup) {
			t.Fatalf("X11 3-way %s GroupAdd = %v, want %s included", svc.Name, svc.Config.HostConfig.GroupAdd, wantGroup)
		}
	}

	for _, edgeUID := range []int{998, DesktopUID} {
		t.Run(fmt.Sprintf("edge runs as %d", edgeUID), func(t *testing.T) {
			h := newAgentHarness(nil, newAtomicClock(1_000), nil, nil, nil, "")
			h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
				Running: true,
				Config:  map[string]any{"User": "999:999"},
			}
			h.docker.containers[ContainerName(GatewayDesktopNodeContainer)] = &fakeContainerEntry{
				Running: true,
				Config:  map[string]any{"User": "1000:1000"},
			}
			h.docker.containers["octogee-gateway-edge"] = &fakeContainerEntry{
				Running: true,
				Config:  map[string]any{"User": fmt.Sprintf("%d:%d", edgeUID, EdgeGID)},
			}
			h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
				if method == http.MethodGet && strings.HasPrefix(reqPath, "/containers/") && strings.HasSuffix(reqPath, "/json") && reqPath != "/containers/octo-gateway-agent/json" {
					name := strings.TrimPrefix(strings.TrimSuffix(reqPath, "/json"), "/containers/")
					h.docker.mu.Lock()
					c, ok := h.docker.containers[name]
					h.docker.mu.Unlock()
					if !ok {
						return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, true, nil
					}
					return &DockerResponse{
						Status: 200,
						Body: map[string]any{
							"Id":     name,
							"State":  map[string]any{"Running": c.Running},
							"Config": map[string]any{"User": c.Config["User"]},
						},
					}, true, nil
				}
				return nil, false, nil
			}

			// Transition: gateway still runs at 999 while the desktop is at its target and the edge runs as its old or new user.
			uid, gid, dirMode, fileMode, err := tokenVolumeOwnerIDs(t.Context(), h.d, b, "shared-tok")
			if err != nil {
				t.Fatalf("tokenVolumeOwnerIDs(transition): %v", err)
			}
			if uid != GatewayUID || gid != SharedThreeWayVolumeGID || dirMode != 0o770 || fileMode != 0o640 {
				t.Fatalf("transition owner/mode = (%d:%d %04o/%04o), want (%d:%d 0770/0640)", uid, gid, dirMode, fileMode, GatewayUID, SharedThreeWayVolumeGID)
			}
			if dirMode&0o007 != 0 || fileMode&0o007 != 0 {
				t.Fatalf("world permission bits set on shared token: dir=%04o file=%04o", dirMode, fileMode)
			}
			posixCanRead := func(aUID, aGID int, groups []int) bool {
				canDir := (aUID == uid && dirMode&0o500 == 0o500) || ((aGID == gid || slices.Contains(groups, gid)) && dirMode&0o050 == 0o050)
				canFile := (aUID == uid && fileMode&0o400 == 0o400) || ((aGID == gid || slices.Contains(groups, gid)) && fileMode&0o040 == 0o040)
				return canDir && canFile
			}
			for _, actor := range []struct {
				name   string
				uid    int
				gid    int
				groups []int
			}{
				{name: "gateway-999", uid: GatewayUID, gid: GatewayGID},
				{name: "desktop-1000", uid: DesktopUID, gid: DesktopGID, groups: []int{SharedThreeWayVolumeGID}},
				{name: "edge", uid: edgeUID, gid: EdgeGID, groups: []int{SharedThreeWayVolumeGID}},
			} {
				if !posixCanRead(actor.uid, actor.gid, actor.groups) {
					t.Fatalf("transition denied %s on %d:%d %04o/%04o", actor.name, uid, gid, dirMode, fileMode)
				}
			}

			// Converged: gateway and edge restart at X11 DesktopUID (1000).
			h.docker.containers["octogee-gateway"].Config["User"] = "1000:1000"
			h.docker.containers["octogee-gateway-edge"].Config["User"] = "1000:998"
			uid, gid, dirMode, fileMode, err = tokenVolumeOwnerIDs(t.Context(), h.d, b, "shared-tok")
			if err != nil {
				t.Fatalf("tokenVolumeOwnerIDs(converged): %v", err)
			}
			if uid != DesktopUID || gid != SharedThreeWayVolumeGID || dirMode != 0o770 || fileMode != 0o640 {
				t.Fatalf("converged owner/mode = (%d:%d %04o/%04o), want (%d:%d 0770/0640)", uid, gid, dirMode, fileMode, DesktopUID, SharedThreeWayVolumeGID)
			}
		})
	}
}

func TestBackgroundTokenRefreshPreservesPendingStartingContainerOwnership(t *testing.T) {
	b := homeBundleFixture()
	// Share gateway-broker-sa-token across gateway (target 999) and gateway-edge (target 998).
	b.Containers[1].Mounts = append(b.Containers[1].Mounts, GatewayVmRuntimeMount{
		Volume:    "gateway-broker-sa-token",
		MountPath: "/var/run/secrets/shared-broker",
		ReadOnly:  true,
	})

	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	initSpec := PlanInitSpec(plan)
	edgeSpec := SpecVersion(plan.Services[1])

	// gateway is stale (will be replaced at 999); gateway-edge matches spec but still runs as legacy 1000:1000.
	h.docker.containers["octogee-gateway"] = &fakeContainerEntry{
		Running: true,
		Config: map[string]any{
			"Image":      "old-gw:1000",
			"User":       "1000:1000",
			"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "stale-gw", InitSpecLabel: initSpec},
			"HostConfig": map[string]any{},
		},
	}
	h.docker.containers["octogee-gateway-edge"] = &fakeContainerEntry{
		Running: true,
		Config: map[string]any{
			"Image":      plan.Services[1].Config.Image,
			"User":       "1000:1000",
			"Labels":     map[string]string{BundleVersionLabel: "v1", ContainerSpecLabel: edgeSpec, InitSpecLabel: initSpec},
			"HostConfig": map[string]any{},
		},
	}
	dataUID, dataGID, dataMode, _ := volumeOwnerIDs(b, "data")
	h.d.hostDirCache.Record(h.d.StateRoot+"/volumes/data", fmt.Sprintf("%d:%d:%04o", dataUID, dataGID, sharedDirRootMode(dataMode)))

	gwCreateReached := make(chan struct{})
	releaseGwCreate := make(chan struct{})
	var createOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseGwCreate) }) }
	defer release()
	failGwStart := false

	h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodGet && strings.HasPrefix(reqPath, "/containers/") && strings.HasSuffix(reqPath, "/json") && reqPath != "/containers/octo-gateway-agent/json" {
			name := strings.TrimPrefix(strings.TrimSuffix(reqPath, "/json"), "/containers/")
			h.docker.mu.Lock()
			c, ok := h.docker.containers[name]
			h.docker.mu.Unlock()
			if !ok {
				return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, true, nil
			}
			return &DockerResponse{
				Status: 200,
				Body: map[string]any{
					"Id":     name,
					"State":  map[string]any{"Running": c.Running},
					"Config": map[string]any{"User": c.Config["User"], "Labels": c.Config["Labels"]},
				},
			}, true, nil
		}
		if method == http.MethodPost && strings.HasPrefix(reqPath, "/containers/create") && strings.Contains(reqPath, "name=octogee-gateway") {
			createOnce.Do(func() {
				close(gwCreateReached)
				<-releaseGwCreate
			})
		}
		if failGwStart && method == http.MethodPost && reqPath == "/containers/octogee-gateway/start" {
			return nil, true, errors.New("simulated gateway start failure")
		}
		return nil, false, nil
	}

	refresher := CreateTokenRefresher(h.d)
	tokDir := h.d.StateRoot + "/tokens/gateway-broker-sa-token"
	tokFile := tokDir + "/token"
	lastChown := func(p string) (int, int, bool) {
		h.afs.mu.Lock()
		defer h.afs.mu.Unlock()
		for i := len(h.afs.chownCalls) - 1; i >= 0; i-- {
			if h.afs.chownCalls[i].path == p {
				return h.afs.chownCalls[i].uid, h.afs.chownCalls[i].gid, true
			}
		}
		return 0, 0, false
	}

	convergeDone := make(chan error, 1)
	go func() {
		_, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, refresher)
		convergeDone <- err
	}()

	// Pause right between pre-start reconcileTokenOwnership and octogee-gateway container creation/start.
	<-gwCreateReached

	// Interleaved background token refresh while octogee-gateway (999) is stopped & pending start
	// and legacy gateway-edge (1000) is running must KEEP 999:1000 (never clobber to 1000:998).
	if _, err := refresher.Refresh(t.Context(), nil); err != nil {
		t.Fatalf("interleaved background Refresh: %v", err)
	}
	for _, p := range []string{tokDir, tokFile} {
		uid, gid, ok := lastChown(p)
		if !ok || uid != GatewayUID || gid != DesktopGID {
			t.Fatalf("during pending gateway start, background refresh set %s = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, GatewayUID, DesktopGID)
		}
	}

	// Simulate gateway start failure: pending entry must be cleared so subsequent refresh sees only legacy edge 1000.
	failGwStart = true
	release()
	if err := <-convergeDone; err == nil || !strings.Contains(err.Error(), "simulated gateway start failure") {
		t.Fatalf("expected simulated gateway start failure, got %v", err)
	}
	if _, err := refresher.Refresh(t.Context(), nil); err != nil {
		t.Fatalf("post-failure Refresh: %v", err)
	}
	for _, p := range []string{tokDir, tokFile} {
		uid, gid, ok := lastChown(p)
		if !ok || uid != DesktopUID || gid != EdgeGID {
			t.Fatalf("after failed gateway start cleared pending entry, %s = (%d:%d ok=%v), want %d:%d", p, uid, gid, ok, DesktopUID, EdgeGID)
		}
	}
}

func TestHostDirComplianceSharedGroupAllowsCoMounterUIDAcrossRestart(t *testing.T) {
	t.Run("AgentFs and steady ConvergeOnce accept DesktopUID:SharedVolumeGID 0660/02770 descendants without stopping containers", func(t *testing.T) {
		b := bundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")

		state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err != nil {
			t.Fatalf("initial ConvergeOnce: %v", err)
		}

		docsDir := h.d.StateRoot + "/desktop-home/Documents"
		coSub := docsDir + "/from-desktop"
		coFile := coSub + "/note.txt"
		h.afs.dirs[coSub] = true
		h.afs.files[coFile] = fakeAgentFile{content: "from desktop", mode: 0o660}

		type volSpec struct {
			prefix   string
			uid, gid int
			dirMode  os.FileMode
		}
		var volSpecs []volSpec
		for _, vol := range b.Volumes {
			if vol.Kind != "emptyDir" {
				continue
			}
			vDir, err := VolumeHostPath(h.d.StateRoot, vol)
			if err != nil {
				t.Fatal(err)
			}
			vUID, vGID, vMode, _ := volumeOwnerIDs(b, vol.Name)
			volSpecs = append(volSpecs, volSpec{prefix: vDir, uid: vUID, gid: vGID, dirMode: vMode})
		}
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			lstatFn: func(p string) (fs.FileInfo, error) {
				info, err := h.afs.Lstat(p)
				if err != nil {
					return nil, err
				}
				switch p {
				case docsDir:
					return statFileInfo{FileInfo: info, st: &syscall.Stat_t{Uid: GatewayUID, Gid: SharedVolumeGID, Mode: 0o2770}}, nil
				case coSub:
					return statFileInfo{FileInfo: info, st: &syscall.Stat_t{Uid: DesktopUID, Gid: SharedVolumeGID, Mode: 0o2770}}, nil
				case coFile:
					return statFileInfo{FileInfo: info, st: &syscall.Stat_t{Uid: DesktopUID, Gid: SharedVolumeGID, Mode: 0o660}}, nil
				}
				for _, sp := range volSpecs {
					if p == sp.prefix || strings.HasPrefix(p, sp.prefix+"/") {
						st := &syscall.Stat_t{Uid: uint32(sp.uid), Gid: uint32(sp.gid)}
						if info.IsDir() {
							if sp.dirMode&0o070 == 0o070 {
								st.Mode = 0o2770
							} else {
								st.Mode = 0o700
							}
						} else if sp.dirMode&0o070 == 0o070 {
							st.Mode = 0o660
						} else {
							st.Mode = 0o600
						}
						return statFileInfo{FileInfo: info, st: st}, nil
					}
				}
				return info, nil
			},
		}

		// Simulate agent restart (cold hostDirCache).
		h.d.hostDirCache = hostDirPermissionCache{}
		var removed []string
		h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/") {
				removed = append(removed, reqPath)
			}
			return nil, false, nil
		}

		if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
			t.Fatalf("steady ConvergeOnce after restart with co-mounter file: %v", err)
		}
		if len(removed) != 0 {
			t.Fatalf("expected zero container stops on steady restart with compliant co-mounter files, got %v", removed)
		}

		// World-readable (0664) or wrong-GID (1000:1000) co-mounter descendant must fail compliance.
		for _, bad := range []struct {
			name string
			st   syscall.Stat_t
		}{
			{name: "world-bits-0664", st: syscall.Stat_t{Uid: DesktopUID, Gid: SharedVolumeGID, Mode: 0o664}},
			{name: "wrong-gid", st: syscall.Stat_t{Uid: DesktopUID, Gid: DesktopGID, Mode: 0o660}},
			{name: "missing-group-rw", st: syscall.Stat_t{Uid: DesktopUID, Gid: SharedVolumeGID, Mode: 0o600}},
		} {
			badSt := bad.st
			badFs := &hookedAgentFs{
				AgentFs: h.afs,
				lstatFn: func(p string) (fs.FileInfo, error) {
					info, err := h.afs.Lstat(p)
					if err != nil {
						return nil, err
					}
					switch p {
					case docsDir:
						return statFileInfo{FileInfo: info, st: &syscall.Stat_t{Uid: GatewayUID, Gid: SharedVolumeGID, Mode: 0o2770}}, nil
					case coSub:
						return statFileInfo{FileInfo: info, st: &syscall.Stat_t{Uid: DesktopUID, Gid: SharedVolumeGID, Mode: 0o2770}}, nil
					case coFile:
						stCopy := badSt
						return statFileInfo{FileInfo: info, st: &stCopy}, nil
					}
					return info, nil
				},
			}
			if ok, err := hostDirTreeCompliantAgentFs(badFs, docsDir, GatewayUID, SharedVolumeGID, 0o770); err != nil || ok {
				t.Fatalf("%s: hostDirTreeCompliantAgentFs = (%v, %v), want (false, nil)", bad.name, ok, err)
			}
		}
	})

	t.Run("OS compliance rejects world permission bits on shared directory descendants", func(t *testing.T) {
		if !fsSupportsSetgid(t) {
			t.Skip("filesystem does not preserve setgid bit")
		}
		uid, gid := os.Getuid(), os.Getgid()
		dir := filepath.Join(t.TempDir(), "Documents")
		child := filepath.Join(dir, "world.txt")
		if err := os.MkdirAll(dir, 0o770); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, os.ModeSetgid|0o770); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(child, []byte("x"), 0o664); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(child, 0o664); err != nil {
			t.Fatal(err)
		}
		if ok, err := hostDirTreeCompliantOS(dir, uid, gid, 0o770); err != nil || ok {
			t.Fatalf("hostDirTreeCompliantOS(0664 child) = (%v, %v), want (false, nil)", ok, err)
		}
		if err := os.Chmod(child, 0o660); err != nil {
			t.Fatal(err)
		}
		if ok, err := hostDirTreeCompliantOS(dir, uid, gid, 0o770); err != nil || !ok {
			t.Fatalf("hostDirTreeCompliantOS(0660 child) = (%v, %v), want (true, nil)", ok, err)
		}
	})
}

func TestHostDirCacheInvalidatesOnReplacedDirectoryInode(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	base := t.TempDir()
	dir := filepath.Join(base, "volumes", "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}

	var cache hostDirPermissionCache
	beforeCalls := 0
	before := func() error {
		beforeCalls++
		return nil
	}
	if err := ensureHostDirWithCache(osAgentFs{}, &cache, base, dir, uid, gid, 0o700, false, before); err != nil {
		t.Fatalf("initial ensureHostDirWithCache: %v", err)
	}
	if beforeCalls != 0 {
		t.Fatalf("compliant initial walk beforeCalls = %d, want 0", beforeCalls)
	}
	firstInfo, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Replace the directory tree at the exact same path with a new directory (distinct inode)
	// holding a non-compliant child (0600 inside a 0770-like or unreadable/replaced dir).
	replaced := filepath.Join(base, "volumes", "data-restored")
	if err := os.MkdirAll(replaced, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(replaced, 0o700); err != nil {
		t.Fatal(err)
	}
	// Keep old directory alive during replacement so filesystem allocates a distinct inode.
	oldBackup := filepath.Join(base, "volumes", "data-old")
	if err := os.Rename(dir, oldBackup); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replaced, dir); err != nil {
		t.Fatal(err)
	}
	secondInfo, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if firstShape, secondShape := hostDirCacheShape(uid, gid, 0o700, firstInfo), hostDirCacheShape(uid, gid, 0o700, secondInfo); firstShape == secondShape {
		t.Fatalf("expected replaced directory to have a distinct cache shape (got %s)", secondShape)
	}
	if cache.Has(dir, hostDirCacheShape(uid, gid, 0o700, secondInfo)) {
		t.Fatal("warm cache must miss when directory at same path is replaced with a new inode")
	}

	// Put a nested subdir that fails compliance if non-root, or verify cache updates to new inode after re-validation.
	if err := ensureHostDirWithCache(osAgentFs{}, &cache, base, dir, uid, gid, 0o700, false, before); err != nil {
		t.Fatalf("ensureHostDirWithCache on replaced directory: %v", err)
	}
	if !cache.Has(dir, hostDirCacheShape(uid, gid, 0o700, secondInfo)) {
		t.Fatal("expected cache to record new inode shape after re-validating replaced directory")
	}
}

func TestApplyBundleAndServicesPartialFailureAndQuiescedTokenReconcile(t *testing.T) {
	t.Run("full applyBundle starts unaffected ready service after init on partial volumePrepError", func(t *testing.T) {
		b := homeBundleFixture()
		b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "edge-broken", Kind: "emptyDir"})
		b.Containers[1].Mounts = append(b.Containers[1].Mounts, GatewayVmRuntimeMount{Volume: "edge-broken", MountPath: "/edge-cache"})

		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
		if err != nil {
			t.Fatal(err)
		}
		edgeBrokenDir := h.d.StateRoot + "/volumes/edge-broken"
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			chownFn: func(p string, uid, gid int) error {
				if p == edgeBrokenDir {
					return errors.New("simulated edge-broken chown failure")
				}
				return h.afs.Chown(p, uid, gid)
			},
		}

		// No running containers -> DecideConvergence selects "full" (applyBundle).
		_, err = ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err == nil || !strings.Contains(err.Error(), "edge-broken") {
			t.Fatalf("expected edge-broken error from full applyBundle, got %v", err)
		}
		gw := h.docker.containers["octogee-gateway"]
		if gw == nil || !gw.Running {
			t.Fatalf("expected unaffected octogee-gateway to start on full applyBundle partial failure, got %+v", gw)
		}
		gwLabels, _ := gw.Config["Labels"].(map[string]any)
		if got, want := fmt.Sprint(gwLabels[ContainerSpecLabel]), SpecVersion(plan.Services[0]); got != want {
			t.Fatalf("octogee-gateway ContainerSpecLabel = %q, want %q", got, want)
		}
		if edge := h.docker.containers["octogee-gateway-edge"]; edge != nil && edge.Running {
			t.Fatalf("expected tainted octogee-gateway-edge NOT to start, got %+v", edge)
		}
	})

	t.Run("full applyBundle skips WriteBundleUserClaim and starts unaffected gateway-edge when data volume fails", func(t *testing.T) {
		b := homeBundleFixture()
		b.Init = nil
		// Remove "data" mount from gateway-edge so gateway-edge is unaffected by a "data" volume failure.
		var edgeMounts []GatewayVmRuntimeMount
		for _, m := range b.Containers[1].Mounts {
			if m.Volume != HomeVolumeName {
				edgeMounts = append(edgeMounts, m)
			}
		}
		b.Containers[1].Mounts = edgeMounts

		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
		if err != nil {
			t.Fatal(err)
		}
		dataDir := h.d.StateRoot + "/volumes/" + HomeVolumeName
		claimWriteAttempted := false
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			chownFn: func(p string, uid, gid int) error {
				if p == dataDir {
					return errors.New("simulated data volume chown failure")
				}
				return h.afs.Chown(p, uid, gid)
			},
			writeFileFn: func(p, content string, mode os.FileMode) error {
				if strings.HasPrefix(p, dataDir+"/") {
					claimWriteAttempted = true
					return errors.New("unexpected WriteBundleUserClaim write on failed data volume")
				}
				return h.afs.WriteFile(p, content, mode)
			},
		}

		_, err = ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err == nil || !strings.Contains(err.Error(), "simulated data volume chown failure") {
			t.Fatalf("expected data volume error from full applyBundle, got %v", err)
		}
		if claimWriteAttempted {
			t.Fatal("expected applyBundle to skip WriteBundleUserClaim when data volume failed preparation")
		}
		edge := h.docker.containers["octogee-gateway-edge"]
		if edge == nil || !edge.Running {
			t.Fatalf("expected unaffected octogee-gateway-edge to start cleanly, got %+v", edge)
		}
		edgeLabels, _ := edge.Config["Labels"].(map[string]any)
		if got, want := fmt.Sprint(edgeLabels[ContainerSpecLabel]), SpecVersion(plan.Services[1]); got != want {
			t.Fatalf("octogee-gateway-edge ContainerSpecLabel = %q, want %q", got, want)
		}
		if gw := h.docker.containers["octogee-gateway"]; gw != nil && gw.Running {
			t.Fatalf("expected tainted octogee-gateway NOT to start, got %+v", gw)
		}
	})

	t.Run("applyServices recovers already-removed service when subsequent removal fails", func(t *testing.T) {
		b := bundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
		if err != nil {
			t.Fatal(err)
		}
		initSpec := PlanInitSpec(plan)
		for _, svc := range plan.Services {
			h.docker.containers[svc.Name] = &fakeContainerEntry{
				Running: true,
				Config: map[string]any{
					"Image":      "old:v0",
					"User":       "1000:1000",
					"Labels":     map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "stale-" + svc.Name, InitSpecLabel: initSpec},
					"HostConfig": map[string]any{},
				},
			}
		}
		// Shared volume "data" is already converged/usable without needing to stop gateway-edge.
		dataUID, dataGID, dataMode, _ := volumeOwnerIDs(b, "data")
		h.d.hostDirCache.Record(h.d.StateRoot+"/volumes/data", fmt.Sprintf("%d:%d:%04o", dataUID, dataGID, sharedDirRootMode(dataMode)))

		h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/octogee-gateway-edge?") {
				return &DockerResponse{Status: 500, Body: map[string]any{"message": "simulated edge remove failure"}}, true, nil
			}
			if method == http.MethodGet && strings.HasPrefix(reqPath, "/containers/") && strings.HasSuffix(reqPath, "/json") && reqPath != "/containers/octo-gateway-agent/json" {
				name := strings.TrimPrefix(strings.TrimSuffix(reqPath, "/json"), "/containers/")
				h.docker.mu.Lock()
				c, ok := h.docker.containers[name]
				h.docker.mu.Unlock()
				if !ok {
					return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, true, nil
				}
				return &DockerResponse{
					Status: 200,
					Body: map[string]any{
						"Id":     name,
						"State":  map[string]any{"Running": c.Running},
						"Config": map[string]any{"User": c.Config["User"], "Labels": c.Config["Labels"]},
					},
				}, true, nil
			}
			return nil, false, nil
		}

		_, err = ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("expected HTTP 500 remove error, got %v", err)
		}
		gw := h.docker.containers["octogee-gateway"]
		if gw == nil || !gw.Running {
			t.Fatalf("expected previously removed octogee-gateway to be recovered and running, got %+v", gw)
		}
		gwLabels, _ := gw.Config["Labels"].(map[string]any)
		if got, want := fmt.Sprint(gwLabels[ContainerSpecLabel]), SpecVersion(plan.Services[0]); got != want {
			t.Fatalf("recovered octogee-gateway ContainerSpecLabel = %q, want %q", got, want)
		}
	})

	t.Run("quiesced container restart reconciles token ownership before restarting container", func(t *testing.T) {
		b := bundleFixture()
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
		plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
		if err != nil {
			t.Fatal(err)
		}
		// Steady containers matching planned labels, but gateway still runs as legacy 1000:1000.
		for _, svc := range plan.Services {
			user := svc.Config.User
			if svc.Name == "octogee-gateway" {
				user = "1000:1000"
			}
			h.docker.containers[svc.Name] = &fakeContainerEntry{
				Running: true,
				Config: map[string]any{
					"Image":      svc.Config.Image,
					"User":       user,
					"Labels":     svc.Config.Labels,
					"HostConfig": map[string]any{},
				},
			}
		}

		var evMu sync.Mutex
		var events []string
		tokDir := h.d.StateRoot + "/tokens/gateway-broker-sa-token"
		tokFile := tokDir + "/token"
		h.d.Fs = &hookedAgentFs{
			AgentFs: h.afs,
			chownFn: func(p string, uid, gid int) error {
				if (p == tokDir || p == tokFile) && uid == GatewayUID && gid == GatewayGID {
					evMu.Lock()
					events = append(events, "token-reconcile:"+p)
					evMu.Unlock()
				}
				return h.afs.Chown(p, uid, gid)
			},
		}
		h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodGet && strings.HasPrefix(reqPath, "/containers/") && strings.HasSuffix(reqPath, "/json") && reqPath != "/containers/octo-gateway-agent/json" {
				name := strings.TrimPrefix(strings.TrimSuffix(reqPath, "/json"), "/containers/")
				h.docker.mu.Lock()
				c, ok := h.docker.containers[name]
				h.docker.mu.Unlock()
				if !ok {
					return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, true, nil
				}
				return &DockerResponse{
					Status: 200,
					Body: map[string]any{
						"Id":     name,
						"State":  map[string]any{"Running": c.Running},
						"Config": map[string]any{"User": c.Config["User"], "Labels": c.Config["Labels"]},
					},
				}, true, nil
			}
			if method == http.MethodPost && reqPath == "/containers/octogee-gateway/start" {
				evMu.Lock()
				events = append(events, "start:octogee-gateway")
				evMu.Unlock()
			}
			return nil, false, nil
		}

		// Cold hostDirCache causes steady tick's ensureVolumes to quiesce and restart octogee-gateway.
		if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
			t.Fatalf("steady ConvergeOnce with quiesced gateway: %v", err)
		}
		evMu.Lock()
		gotEvents := append([]string(nil), events...)
		evMu.Unlock()
		recDir := slices.Index(gotEvents, "token-reconcile:"+tokDir)
		recFile := slices.Index(gotEvents, "token-reconcile:"+tokFile)
		startIdx := slices.Index(gotEvents, "start:octogee-gateway")
		if recDir < 0 || recFile < 0 || startIdx < 0 || !(recDir < startIdx && recFile < startIdx) {
			t.Fatalf("expected token ownership reconciliation before restarting quiesced octogee-gateway, got %v", gotEvents)
		}
	})
}

const agentTestGiB = int64(1) << 30

type fakeImageDisk struct {
	mu        sync.Mutex
	docker    *fakeDocker
	otherData int64
	sizes     map[string]int64
	present   map[string]bool
	pulls     map[string]int
	initExit  int
	loseReply bool
}

func fakeImageID(ref string) string { return ref[strings.IndexByte(ref, '@')+1:] }

func (d *fakeImageDisk) add(repository string, gib int64) string {
	id := "sha256:" + fmt.Sprintf("%064x", len(d.sizes)+1)
	d.sizes[id] = gib * agentTestGiB
	return repository + "@" + id
}

func (d *fakeImageDisk) refsByID() map[string][]string {
	refs := map[string][]string{}
	for ref := range d.present {
		refs[fakeImageID(ref)] = append(refs[fakeImageID(ref)], ref)
	}
	return refs
}

func (d *fakeImageDisk) freeBytes() int64 {
	free := 80*agentTestGiB - d.otherData
	for id := range d.refsByID() {
		free -= d.sizes[id]
	}
	return free
}

func (d *fakeImageDisk) usage(string) (GatewayVmDiskSample, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return GatewayVmDiskSample{SizeBytes: 80 * agentTestGiB, FreeBytes: d.freeBytes()}, nil
}

func (d *fakeImageDisk) usedByContainer(id string) bool {
	d.docker.mu.Lock()
	defer d.docker.mu.Unlock()
	for _, c := range d.docker.containers {
		if fakeImageID(c.Config["Image"].(string)) == id {
			return true
		}
	}
	return false
}

func (d *fakeImageDisk) images() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.present))
}

func (d *fakeImageDisk) request(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	parsed, err := url.Parse(reqPath)
	if err != nil {
		return nil, true, err
	}
	image := strings.TrimPrefix(parsed.Path, "/images/")
	missing := &DockerResponse{Status: 404, Body: map[string]any{"message": "No such image"}}
	switch {
	case strings.HasSuffix(parsed.Path, "/wait") && d.initExit != 0:
		return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": d.initExit}}, true, nil
	case strings.HasSuffix(parsed.Path, "/logs"):
		return &DockerResponse{Status: 200, Body: ""}, true, nil
	case method == http.MethodPost && image == "create":
		ref := parsed.Query().Get("fromImage") + "@" + parsed.Query().Get("tag")
		if d.sizes[fakeImageID(ref)] == 0 {
			return nil, true, fmt.Errorf("unknown image %s", ref)
		}
		d.pulls[ref]++
		d.present[ref] = true
		if d.freeBytes() < 0 {
			return nil, true, errors.New("no space left on device")
		}
		return &DockerResponse{Status: 200, Body: `{"status":"ok"}`}, true, nil
	case method == http.MethodPost && image == "prune":
		for ref := range d.present {
			if !d.usedByContainer(fakeImageID(ref)) {
				delete(d.present, ref)
			}
		}
		return &DockerResponse{Status: 200, Body: map[string]any{}}, true, nil
	case method == http.MethodGet && image == "json":
		list := []map[string]any{}
		for id, refs := range d.refsByID() {
			list = append(list, map[string]any{"Id": id, "RepoDigests": refs})
		}
		return &DockerResponse{Status: 200, Body: list}, true, nil
	case method == http.MethodGet && strings.HasPrefix(parsed.Path, "/images/"):
		ref := strings.TrimSuffix(image, "/json")
		if !d.present[ref] {
			return missing, true, nil
		}
		return &DockerResponse{Status: 200, Body: map[string]any{"Id": fakeImageID(ref), "RepoDigests": []string{ref}}}, true, nil
	case method == http.MethodDelete && strings.HasPrefix(parsed.Path, "/images/"):
		refs := d.refsByID()[fakeImageID(image)]
		byID := strings.HasPrefix(image, "sha256:")
		if len(refs) == 0 || !byID && !d.present[image] {
			return missing, true, nil
		}
		if byID && len(refs) > 1 || len(refs) == 1 && d.usedByContainer(fakeImageID(image)) {
			return &DockerResponse{Status: 409, Body: map[string]any{"message": "conflict: unable to delete"}}, true, nil
		}
		if byID {
			image = refs[0]
		}
		delete(d.present, image)
		if d.loseReply {
			return nil, true, io.ErrUnexpectedEOF
		}
		return &DockerResponse{Status: 200, Body: []any{}}, true, nil
	}
	return nil, false, nil
}

func TestImagesOfFailedUpdatesDoNotBlockTheNextUpdate(t *testing.T) {
	newComputer := func(otherGiB int64) (*agentTestHarness, *fakeImageDisk, **GatewayVmRuntimeBundle) {
		served := new(*GatewayVmRuntimeBundle)
		disk := &fakeImageDisk{
			otherData: otherGiB * agentTestGiB,
			sizes:     map[string]int64{},
			present:   map[string]bool{},
			pulls:     map[string]int{},
		}
		h := newAgentHarness(func() (int, any) { return runtimeReplyBody(*served, nil) }, newAtomicClock(1_000), nil, nil, disk.usage, "")
		disk.docker = h.docker
		h.docker.override = disk.request
		return h, disk, served
	}
	release := func(disk *fakeImageDisk, version string) *GatewayVmRuntimeBundle {
		b := bundleFixture()
		b.Version = version
		b.Init.Image = disk.add("registry.example/init", 1)
		b.Containers[0].Image = disk.add("registry.example/gateway", 12)
		b.Containers[1].Image = disk.add("registry.example/edge", 4)
		return b
	}
	sorted := func(refs ...string) []string { return slices.Sorted(slices.Values(refs)) }
	converge := func(h *agentTestHarness) error {
		_, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
		return err
	}

	t.Run("a working version starts after failed versions filled the disk", func(t *testing.T) {
		h, disk, served := newComputer(28)
		disk.initExit = 1
		for _, version := range []string{"v1", "v2"} {
			*served = release(disk, version)
			if err := converge(h); err == nil || !strings.Contains(err.Error(), "init") {
				t.Fatalf("%s: expected its init to fail, got %v", version, err)
			}
		}
		mirrored := "mirror.example/gateway@" + fakeImageID((*served).Containers[0].Image)
		disk.present[mirrored] = true
		disk.initExit = 0
		fixed := release(disk, "v3")
		*served = fixed
		if err := converge(h); err != nil {
			t.Fatalf("v3 did not start: %v", err)
		}
		for _, name := range []string{"octogee-gateway", "octogee-gateway-edge"} {
			if c := h.docker.containers[name]; c == nil || !c.Running {
				t.Fatalf("%s is not running", name)
			}
		}
		if slices.Contains(disk.images(), mirrored) {
			t.Fatal("the failed gateway image stayed under its second name")
		}
		for _, ref := range ImagesToPull(fixed) {
			if disk.pulls[ref] != 1 {
				t.Fatalf("%s pulled %d times", ref, disk.pulls[ref])
			}
		}
	})

	t.Run("a disk filled by other data reports the shortfall without pulling again", func(t *testing.T) {
		h, disk, served := newComputer(28)
		working := release(disk, "v1")
		*served = working
		if err := converge(h); err != nil {
			t.Fatal(err)
		}
		disk.present[disk.add("registry.example/leftover", 2)] = true
		disk.otherData += 16 * agentTestGiB
		next := release(disk, "v2")
		*served = next
		for range 3 {
			if err := converge(h); err == nil || !strings.Contains(err.Error(), "boot disk needs at least 16 GiB free") {
				t.Fatalf("expected the headroom error, got %v", err)
			}
		}
		cached := []string{next.Init.Image, next.Containers[0].Image}
		for _, ref := range cached {
			if disk.pulls[ref] != 1 {
				t.Fatalf("%s pulled %d times", ref, disk.pulls[ref])
			}
		}
		want := sorted(append(cached, working.Containers[0].Image, working.Containers[1].Image)...)
		if got := disk.images(); !slices.Equal(got, want) {
			t.Fatalf("images on disk = %v, want %v", got, want)
		}
		if c := h.docker.containers["octogee-gateway"]; c == nil || !c.Running || c.Config["Image"] != working.Containers[0].Image {
			t.Fatal("the working gateway was stopped")
		}
	})

	t.Run("replacing one service keeps every image of the bundle", func(t *testing.T) {
		h, disk, served := newComputer(28)
		b := release(disk, "v1")
		*served = b
		if err := converge(h); err != nil {
			t.Fatal(err)
		}
		disk.present[disk.add("registry.example/leftover", 25)] = true
		b.Containers[1].Image = disk.add("registry.example/edge", 4)
		if err := converge(h); err != nil {
			t.Fatal(err)
		}
		if disk.pulls[b.Init.Image] != 1 || disk.pulls[b.Containers[0].Image] != 1 || !slices.Contains(disk.images(), b.Init.Image) {
			t.Fatalf("bundle images were not kept: %v", disk.images())
		}
	})

	t.Run("a delete that freed the disk counts even when its reply is lost", func(t *testing.T) {
		h, disk, served := newComputer(28)
		*served = release(disk, "v1")
		disk.present[disk.add("registry.example/leftover", 40)] = true
		disk.loseReply = true
		if err := converge(h); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("standby keeps its prefetched images", func(t *testing.T) {
		h, disk, _ := newComputer(28)
		h.d.GatewayID, h.d.APIUrl = "", ""
		prefetched := disk.add("registry.example/gateway", 12)
		offered := disk.add("registry.example/gateway", 12)
		disk.present[disk.add("registry.example/leftover", 26)] = true
		h.d.PrefetchImages = []string{prefetched}
		polls := 0
		h.d.WaitForBinding = func(context.Context) (*WarmStandbyBinding, error) {
			polls++
			return &WarmStandbyBinding{GatewayImage: offered}, nil
		}
		RunVmGatewayAgent(context.Background(), h.d, RunAgentOptions{
			Interval: time.Second,
			Sleep:    func(context.Context, time.Duration) {},
			Stop:     func() bool { return polls == 3 },
		})
		if got, want := disk.images(), sorted(prefetched, offered); !slices.Equal(got, want) {
			t.Fatalf("images on disk = %v, want %v", got, want)
		}
		if disk.pulls[prefetched] != 1 || disk.pulls[offered] != 1 {
			t.Fatalf("images were pulled again: %v", disk.pulls)
		}
	})
}
