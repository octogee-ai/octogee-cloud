package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

	// k8s-api-token is mounted only by gateway-edge (UID 998:998).
	k8sDir := h.d.StateRoot + "/tokens/k8s-api-token"
	k8sFile := k8sDir + "/token"
	if uid, gid, ok := lastChown(k8sFile); !ok || uid != EdgeUID || gid != EdgeGID || h.afs.chmods[k8sFile] != 0o600 {
		t.Fatalf("k8s-api-token file owner/mode = (%d:%d ok=%v mode=%o), want %d:%d 0600", uid, gid, ok, h.afs.chmods[k8sFile], EdgeUID, EdgeGID)
	}
	if uid, gid, ok := lastChown(k8sDir); !ok || uid != EdgeUID || gid != EdgeGID || h.afs.chmods[k8sDir] != 0o700 {
		t.Fatalf("k8s-api-token dir owner/mode = (%d:%d ok=%v mode=%o), want %d:%d 0700", uid, gid, ok, h.afs.chmods[k8sDir], EdgeUID, EdgeGID)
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
	h.d.DesktopVNCAuthSourceDir = "/run/octogee-desktop/octogee-openclaw-vnc"
	h.d.DesktopVNCAuthTargetDir = GatewayMirroredDesktopAuthDir
	h.afs.files["/run/octogee-desktop/octogee-openclaw-vnc/password"] = fakeAgentFile{content: "AbCd1234\n", mode: 0o600}
	if err := SyncDesktopVNCAuth(h.d); err != nil {
		t.Fatalf("SyncDesktopVNCAuth initial: %v", err)
	}
	mirroredPath := GatewayMirroredDesktopAuthDir + "/password"
	vncUID, vncGID, hasVNCChown := lastChown(mirroredPath)
	if got, exists := h.afs.files[mirroredPath]; !exists || got.content != "AbCd1234\n" || !hasVNCChown || vncUID != GatewayUID || vncGID != GatewayGID || h.afs.chmods[mirroredPath] != 0o400 {
		t.Fatalf("mirrored VNC password = (exists=%v uid=%d gid=%d mode=%o content=%q)", exists, vncUID, vncGID, h.afs.chmods[mirroredPath], got.content)
	}
	h.afs.files["/run/octogee-desktop/octogee-openclaw-vnc/password"] = fakeAgentFile{content: "Rotated99\n", mode: 0o600}
	if err := SyncDesktopVNCAuth(h.d); err != nil {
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
	if err := SyncDesktopVNCAuth(h.d); err != nil {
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
					if canDir || canFile {
						t.Fatalf("desktop=%s mask=%03b non-consumer %s (%d:%d groups=%v) granted access on %d:%d dir=%04o file=%04o", desktop, mask, name, cUID, cGID, cGroups, vUID, vGID, dirMode, fileMode)
					}
				}
			}

			// Even when desktop-node joins SharedVolumeGID for a 3-way volume on non-X11,
			// it must remain excluded from a separate {gateway, edge}-only volume.
			if desktop != "x11" {
				geUID, geGID, geDirMode, geFileMode := volumeOwnerIDs(b, "gw-edge-only")
				dUID, dGID, dGroups := parsePlannedIdentity(t, plan.Services[2])
				if posixAllows(dUID, dGID, dGroups, geUID, geGID, geDirMode, 0o1) || posixAllows(dUID, dGID, dGroups, geUID, geGID, geFileMode, 0o4) {
					t.Fatalf("mask=%03b desktop-node (%d:%d groups=%v) leaked access to gw-edge-only (%d:%d)", mask, dUID, dGID, dGroups, geUID, geGID)
				}
			}
		}
	}
}

type hookedAgentFs struct {
	AgentFs
	readFileFn  func(p string) (*string, error)
	writeFileFn func(p, content string, mode os.FileMode) error
	lstatFn     func(p string) (fs.FileInfo, error)
	chownFn     func(p string, uid, gid int) error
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
			srcDir := "/run/octogee-desktop/octogee-openclaw-vnc"
			srcFile := srcDir + "/password"
			targetFile := GatewayMirroredDesktopAuthDir + "/password"
			h.d.DesktopVNCAuthSourceDir = srcDir
			h.d.DesktopVNCAuthTargetDir = GatewayMirroredDesktopAuthDir
			h.afs.files[srcFile] = fakeAgentFile{content: "old-pass\n", mode: 0o600}

			firstReadDone := make(chan struct{})
			releaseFirst := make(chan struct{})
			var srcReads atomic.Int32
			h.d.Fs = &hookedAgentFs{
				AgentFs: h.afs,
				readFileFn: func(p string) (*string, error) {
					val, err := h.afs.ReadFile(p)
					if p == srcFile && srcReads.Add(1) == 1 {
						close(firstReadDone)
						<-releaseFirst
					}
					return val, err
				},
			}

			err1 := make(chan error, 1)
			go func() { err1 <- SyncDesktopVNCAuth(h.d) }()
			<-firstReadDone

			// Mutate source while the first sync is mid-flight, then start a second sync.
			tc.mutateSrc(h.afs, srcFile)
			err2 := make(chan error, 1)
			go func() { err2 <- SyncDesktopVNCAuth(h.d) }()

			// The second caller must stay serialized behind the first caller's mutex.
			select {
			case err := <-err2:
				t.Fatalf("second SyncDesktopVNCAuth completed concurrently before first released (err=%v)", err)
			case <-time.After(25 * time.Millisecond):
			}

			close(releaseFirst)
			if err := <-err1; err != nil {
				t.Fatalf("first SyncDesktopVNCAuth: %v", err)
			}
			if err := <-err2; err != nil {
				t.Fatalf("second SyncDesktopVNCAuth: %v", err)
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
		h.d.DesktopVNCAuthSourceDir = "/run/octogee-desktop/octogee-openclaw-vnc"
		h.d.DesktopVNCAuthTargetDir = GatewayMirroredDesktopAuthDir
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
				if failVNC && strings.HasPrefix(p, h.d.DesktopVNCAuthSourceDir) {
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
				h.docker.mu.Lock()
				h.docker.volumes[name] = map[string]any{
					"Name":       name,
					"Driver":     m["Driver"],
					"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
					"Labels":     m["Labels"],
					"Options":    map[string]any{},
				}
				h.docker.mu.Unlock()
				return &DockerResponse{Status: 201, Body: h.docker.volumes[name]}, true, nil
			}
			mu.Lock()
			switch {
			case method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/octogee-gateway?"):
				events = append(events, "stop:octogee-gateway")
			case method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasSuffix(reqPath, "/start"):
				events = append(events, "start:scratch-helper")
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
		helperIdx := slices.Index(coldEvents, "start:scratch-helper")
		restartIdx := slices.Index(coldEvents, "start:octogee-gateway")
		if stopIdx < 0 || helperIdx < 0 || restartIdx < 0 || !(stopIdx < helperIdx && helperIdx < restartIdx) {
			t.Fatalf("expected gateway stopped before scratch helper and restarted after, got %v", coldEvents)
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
		if info, err := os.Stat(realRoot); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("realRoot perm = %v (err=%v), want 0700", info.Mode(), err)
		}
		if info, err := os.Stat(realOutside); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("realOutside mutated via symlink: mode=%v err=%v", info.Mode(), err)
		}
	})

	t.Run("shared Documents on non-X11 sets 999:1000 setgid 02770 and migrates children for bidirectional write", func(t *testing.T) {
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

		b := &GatewayVmRuntimeBundle{
			GatewayID:  "b-x",
			Desktop:    strPtr("omarchy"),
			Containers: []GatewayVmRuntimeContainer{{Name: "gateway"}},
		}
		if err := EnsureVolumes(t.Context(), h.d, b, "vm-1"); err != nil {
			t.Fatalf("EnsureVolumes(non-X11 Documents): %v", err)
		}
		for _, target := range []string{docsDir, subDir, f600, f644, f400} {
			uid, gid, ok := lastChownOf(h.afs, target)
			if !ok || uid != GatewayUID || gid != DesktopGID {
				t.Fatalf("%s owner = (%d:%d ok=%v), want %d:%d", target, uid, gid, ok, GatewayUID, DesktopGID)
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
			if err != nil || info.Mode().Perm() != want {
				t.Fatalf("%s perm = %04o (err=%v), want %04o", name, info.Mode().Perm(), err, want)
			}
		}
		if info, err := os.Stat(realOutside); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("realOutside mutated via Documents symlink: mode=%v err=%v", info.Mode(), err)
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
