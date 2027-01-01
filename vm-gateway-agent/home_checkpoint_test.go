package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

type mockShell struct {
	fn func(command string, args ...string) (ShellResult, error)
}

func (s *mockShell) Run(command string, args ...string) (ShellResult, error) {
	return s.fn(command, args...)
}

type mockHomeFs struct {
	listDirFn                func(string) ([]string, error)
	freeBytesFn              func(string) (int64, error)
	existsFn                 func(string) (bool, error)
	fileSizeFn               func(string) (int64, error)
	sha256Fn                 func(string) (string, error)
	mkdtempFn                func(string) (string, error)
	rmFn                     func(string) error
	touchFn                  func(string, int64) error
	uploadBodyFn             func(string) (io.ReadCloser, int64, error)
	saveResponseFn           func(*http.Response, string) error
	mkdirFn                  func(string, os.FileMode) error
	replaceDirectoryFn       func(string, string) error
	retainToolStorageFn      func(string, string) error
	replaceDirectoryContentF func(string, string, []string, []string) error
}

func newMockHomeFs() *mockHomeFs {
	return &mockHomeFs{}
}

func (m *mockHomeFs) ListDir(p string) ([]string, error) {
	if m.listDirFn != nil {
		return m.listDirFn(p)
	}
	return []string{}, nil
}

func (m *mockHomeFs) FreeBytes(p string) (int64, error) {
	if m.freeBytesFn != nil {
		return m.freeBytesFn(p)
	}
	return 1024 * 1024 * 1024 * 1024, nil
}

func (m *mockHomeFs) Exists(p string) (bool, error) {
	if m.existsFn != nil {
		return m.existsFn(p)
	}
	return false, nil
}

func (m *mockHomeFs) FileSize(p string) (int64, error) {
	if m.fileSizeFn != nil {
		return m.fileSizeFn(p)
	}
	return 2048, nil
}

func (m *mockHomeFs) SHA256(p string) (string, error) {
	if m.sha256Fn != nil {
		return m.sha256Fn(p)
	}
	return strings.Repeat("c", 64), nil
}

func (m *mockHomeFs) Mkdtemp(prefix string) (string, error) {
	if m.mkdtempFn != nil {
		return m.mkdtempFn(prefix)
	}
	return "/tmp/" + prefix + "xyz", nil
}

func (m *mockHomeFs) Rm(p string) error {
	if m.rmFn != nil {
		return m.rmFn(p)
	}
	return nil
}

func (m *mockHomeFs) Touch(p string, at int64) error {
	if m.touchFn != nil {
		return m.touchFn(p, at)
	}
	return nil
}

func (m *mockHomeFs) UploadBody(p string) (io.ReadCloser, int64, error) {
	if m.uploadBodyFn != nil {
		return m.uploadBodyFn(p)
	}
	body := "body:" + p
	return io.NopCloser(strings.NewReader(body)), int64(len(body)), nil
}

func (m *mockHomeFs) SaveResponse(resp *http.Response, p string) error {
	if m.saveResponseFn != nil {
		return m.saveResponseFn(resp, p)
	}
	if resp != nil && resp.Body != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	return nil
}

func (m *mockHomeFs) Mkdir(p string, mode os.FileMode) error {
	if m.mkdirFn != nil {
		return m.mkdirFn(p, mode)
	}
	return nil
}

func (m *mockHomeFs) ReplaceDirectory(src, dst string) error {
	if m.replaceDirectoryFn != nil {
		return m.replaceDirectoryFn(src, dst)
	}
	return nil
}

func (m *mockHomeFs) RetainToolStorage(src, dst string) error {
	if m.retainToolStorageFn != nil {
		return m.retainToolStorageFn(src, dst)
	}
	return nil
}

func (m *mockHomeFs) ReplaceDirectoryContents(src, dst string, preserved, metadataPreserved []string) error {
	if m.replaceDirectoryContentF != nil {
		return m.replaceDirectoryContentF(src, dst, preserved, metadataPreserved)
	}
	return nil
}

const (
	testCheckpointSHA  = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	testCheckpointName = "20260905T101500Z.tar.gz"
)

type fakeHomeWorld struct {
	dataEntries  []string
	markerExists bool
	dirty        bool
	archiveSize  int64
	tarCode      int
	savedSize    int64
	freeBytes    int64
	dirs         map[string][]string
}

type recordedFetch struct {
	url     string
	method  string
	headers http.Header
	body    string
}

type fakeHomeHarness struct {
	deps    *HomeCheckpointDeps
	scope   HomeScope
	shell   []string
	fetches []recordedFetch
	touched []struct {
		path string
		at   int64
	}
	removed []string
	files   map[string]bool
	world   *fakeHomeWorld
	routes  map[string]func() (int, any)
	logs    *logCapture
	errs    *logCapture
	mfs     *mockHomeFs
}

func newFakeHome(worldOverrides *fakeHomeWorld, routes map[string]func() (int, any)) *fakeHomeHarness {
	world := &fakeHomeWorld{
		dataEntries:  []string{"README.md"},
		markerExists: true,
		dirty:        true,
		archiveSize:  2048,
		tarCode:      0,
		savedSize:    2048,
		freeBytes:    1024 * 1024 * 1024 * 1024,
		dirs:         map[string][]string{},
	}
	if worldOverrides != nil {
		if worldOverrides.dataEntries != nil {
			world.dataEntries = worldOverrides.dataEntries
		}
		world.markerExists = worldOverrides.markerExists
		world.dirty = worldOverrides.dirty
		if worldOverrides.archiveSize >= 0 {
			world.archiveSize = worldOverrides.archiveSize
		}
		world.tarCode = worldOverrides.tarCode
		if worldOverrides.savedSize > 0 {
			world.savedSize = worldOverrides.savedSize
		}
		if worldOverrides.freeBytes > 0 {
			world.freeBytes = worldOverrides.freeBytes
		}
		if worldOverrides.dirs != nil {
			world.dirs = worldOverrides.dirs
		}
	}

	h := &fakeHomeHarness{
		world:  world,
		files:  map[string]bool{},
		routes: routes,
		logs:   &logCapture{},
		errs:   &logCapture{},
	}
	if h.routes == nil {
		h.routes = map[string]func() (int, any){}
	}

	mfs := newMockHomeFs()
	mfs.listDirFn = func(p string) ([]string, error) {
		if entries, ok := world.dirs[p]; ok {
			return entries, nil
		}
		return world.dataEntries, nil
	}
	mfs.freeBytesFn = func(string) (int64, error) { return world.freeBytes, nil }
	mfs.existsFn = func(p string) (bool, error) {
		if h.files[p] || strings.HasSuffix(p, "/data") || strings.HasSuffix(p, "/desktop-home") {
			return true, nil
		}
		return strings.HasSuffix(p, HomeCheckpointMarker) && world.markerExists, nil
	}
	mfs.fileSizeFn = func(p string) (int64, error) {
		if strings.Contains(p, "home-restore") {
			return world.savedSize, nil
		}
		return world.archiveSize, nil
	}
	mfs.sha256Fn = func(string) (string, error) { return testCheckpointSHA, nil }
	mfs.rmFn = func(p string) error {
		h.removed = append(h.removed, p)
		delete(h.files, p)
		return nil
	}
	mfs.touchFn = func(p string, at int64) error {
		h.touched = append(h.touched, struct {
			path string
			at   int64
		}{p, at})
		h.files[p] = true
		return nil
	}
	h.mfs = mfs

	deps := &HomeCheckpointDeps{
		BrokerClientDeps: BrokerClientDeps{
			GatewayID: "b-x",
			APIUrl:    "http://10.128.9.9:3001",
			Metadata: &fakeMetadata{
				identityTokenFn: func(_ context.Context, aud string) (string, error) { return "id-" + aud, nil },
			},
			HTTPClient: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var bodyStr string
				if req.Body != nil {
					b, _ := io.ReadAll(req.Body)
					bodyStr = string(b)
				}
				h.fetches = append(h.fetches, recordedFetch{
					url:     req.URL.String(),
					method:  req.Method,
					headers: req.Header.Clone(),
					body:    bodyStr,
				})
				routeFn, ok := h.routes[req.URL.Path]
				if !ok {
					return jsonResponse(200, map[string]any{}), nil
				}
				st, respBody := routeFn()
				return jsonResponse(st, respBody), nil
			}),
		},
		StateRoot: "/srv/octogee",
		Desktop: DesktopControl{
			Tools: func(context.Context) (*DesktopToolsStatus, error) {
				return &DesktopToolsStatus{Rebuildable: true}, nil
			},
			Run: func(context.Context, string) error { return nil },
		},
		Snapshot:        func(_ context.Context, work func() error) error { return work() },
		CaptureSnapshot: func(context.Context) error { return nil },
		DiscardSnapshot: func(context.Context) error { return nil },
		Shell: &mockShell{fn: func(command string, args ...string) (ShellResult, error) {
			h.shell = append(h.shell, command+" "+strings.Join(args, " "))
			if command == "sync" {
				return ShellResult{}, nil
			}
			if command == "find" {
				if world.dirty {
					return ShellResult{Stdout: "/srv/octogee/volumes/data/x\n"}, nil
				}
				return ShellResult{}, nil
			}
			stderr := ""
			if world.tarCode > 1 {
				stderr = "tar: boom"
			}
			return ShellResult{Code: world.tarCode, Stderr: stderr}, nil
		}},
		Fs:       mfs,
		Now:      func() int64 { return 1_700_000_000_000 },
		Log:      h.logs.fn(),
		LogError: h.errs.fn(),
	}

	b := bundleFixture()
	b.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-user1", BuilderSlug: "user1"}
	scope, err := GetHomeScope("/srv/octogee", b)
	if err != nil || scope == nil {
		panic("failed to derive fixture home scope")
	}
	scope.DesktopToolsRebuildable = true
	h.deps = deps
	h.scope = *scope
	return h
}

func signedUploadBody() map[string]any {
	return map[string]any{
		"url":             "https://storage.example/customers/user1/computer-home/checkpoints/x",
		"method":          "PUT",
		"gcsPath":         "p",
		"expiresAt":       "e",
		"requiredHeaders": map[string]string{"x-goog-if-generation-match": "0"},
	}
}

func TestHomeScope(t *testing.T) {
	b := bundleFixture()
	b.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-user1", BuilderSlug: "user1"}
	scope, err := GetHomeScope("/srv/octogee", b)
	if err != nil || scope == nil {
		t.Fatalf("GetHomeScope = %+v, %v", scope, err)
	}
	if scope.Slug != "user1" || scope.DataDir != "/srv/octogee/volumes/data" ||
		scope.Marker != "/srv/octogee/home-checkpoint.marker" ||
		scope.DesktopDir != "/srv/octogee/desktop-home" ||
		!scope.HostToolInventory {
		t.Fatalf("unexpected scope: %+v", *scope)
	}

	bNoID := bundleFixture()
	if s, err := GetHomeScope("/srv/octogee", bNoID); err != nil || s != nil {
		t.Fatalf("expected nil without builderIdentity, got %+v, %v", s, err)
	}
	bNoEmptyDir := bundleFixture()
	bNoEmptyDir.BuilderIdentity = b.BuilderIdentity
	bNoEmptyDir.Volumes = []GatewayVmRuntimeVolume{{Name: "data", Kind: "identityToken", Audience: "x"}}
	if s, err := GetHomeScope("/srv/octogee", bNoEmptyDir); err != nil || s != nil {
		t.Fatalf("expected nil without emptyDir data volume, got %+v, %v", s, err)
	}
}

func assertHomeIdentity(t *testing.T, call recordedFetch) {
	t.Helper()
	if call.headers.Get("x-octogee-vm-home-token") != "id-octogee-api-vm-home" || call.headers.Get("x-octogee-sidecar-broker-token") != "" || call.headers.Get("x-k8s-sa-token") != "id-octogee-api" {
		t.Fatal("expected tenant and dedicated VM home credentials only")
	}
}

func TestCheckpointHome(t *testing.T) {
	t.Run("records phase timings", func(t *testing.T) {
		var now int64 = 12_000
		requestedAt := int64(10_000)
		h := newFakeHome(&fakeHomeWorld{archiveSize: 2048, dirty: true, markerExists: true}, map[string]func() (int, any){
			"/internal/fleet/computer-home/checkpoint-url": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName, "upload": signedUploadBody()}
			},
			"/customers/user1/computer-home/checkpoints/x": func() (int, any) {
				now += 13
				return 200, map[string]any{}
			},
			"/internal/fleet/computer-home/commit": func() (int, any) {
				now += 17
				return 200, map[string]any{"name": testCheckpointName}
			},
		})
		h.deps.Now = func() int64 { return now }
		h.deps.Desktop.Tools = func(context.Context) (*DesktopToolsStatus, error) {
			now += 2
			return &DesktopToolsStatus{Rebuildable: true}, nil
		}
		h.deps.CaptureSnapshot = func(context.Context) error { now += 3; return nil }
		h.deps.Shell = &mockShell{fn: func(string, ...string) (ShellResult, error) { now += 5; return ShellResult{}, nil }}
		h.mfs.sha256Fn = func(string) (string, error) { now += 7; return testCheckpointSHA, nil }

		if _, err := CheckpointHome(context.Background(), h.deps, h.scope, true, &requestedAt); err != nil {
			t.Fatalf("CheckpointHome: %v", err)
		}
		var phases []string
		var donePhases []LogContext
		for _, e := range h.logs.entries {
			if e.fields != nil && e.fields["category"] == "home-checkpoint" {
				phases = append(phases, e.fields["phase"].(string)+":"+e.fields["status"].(string))
				if e.fields["status"] == "done" {
					donePhases = append(donePhases, e.fields)
				}
			}
		}
		wantPhases := []string{
			"snapshot:running", "inventory-in-snapshot:running", "inventory-in-snapshot:done", "snapshot:done",
			"archive:running", "archive:done", "hash:running", "hash:done",
			"upload:running", "upload:done", "commit:running", "commit:done",
		}
		if !reflect.DeepEqual(phases, wantPhases) {
			t.Fatalf("phases = %v, want %v", phases, wantPhases)
		}
		wantDurations := []int64{2, 5, 5, 7, 13, 17}
		for i, d := range donePhases {
			if d["durationMs"] != wantDurations[i] {
				t.Fatalf("phase %v duration = %v, want %d", d["phase"], d["durationMs"], wantDurations[i])
			}
		}
	})

	t.Run("preserves archive error when cleanup also fails", func(t *testing.T) {
		h := newFakeHome(&fakeHomeWorld{tarCode: 2, archiveSize: 2048, dirty: true, markerExists: true}, nil)
		cleanups := 0
		h.deps.DiscardSnapshot = func(context.Context) error {
			cleanups++
			if cleanups == 2 {
				return errors.New("snapshot deletion failed")
			}
			return nil
		}
		_, err := CheckpointHome(context.Background(), h.deps, h.scope, true, nil)
		if err == nil || !strings.Contains(err.Error(), "tar --create exited 2") || !strings.Contains(err.Error(), "snapshot deletion failed") {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(h.removed, []string{"/tmp/octogee-home-checkpoint-xyz"}) {
			t.Fatalf("removed = %v", h.removed)
		}
	})

	t.Run("thaws writers before compression and archives only snapshot", func(t *testing.T) {
		h := newFakeHome(&fakeHomeWorld{archiveSize: 2048, dirty: true, markerExists: true}, map[string]func() (int, any){
			"/internal/fleet/computer-home/checkpoint-url": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName, "upload": signedUploadBody()}
			},
			"/internal/fleet/computer-home/commit": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName, "size": 2048, "sha256": testCheckpointSHA}
			},
		})
		frozen := false
		var events []string
		h.deps.Snapshot = func(_ context.Context, work func() error) error {
			frozen = true
			defer func() {
				frozen = false
				events = append(events, "thaw")
			}()
			return work()
		}
		h.deps.CaptureSnapshot = func(context.Context) error {
			if !frozen {
				t.Fatal("expected frozen during snapshot capture")
			}
			events = append(events, "snapshot-home")
			return nil
		}
		h.deps.DiscardSnapshot = func(context.Context) error {
			events = append(events, "discard-home-snapshot")
			return nil
		}
		baseShell := h.deps.Shell
		h.deps.Shell = &mockShell{fn: func(cmd string, args ...string) (ShellResult, error) {
			if cmd == "tar" {
				if frozen {
					t.Fatal("expected thawed during tar")
				}
				events = append(events, "compress")
			}
			return baseShell.Run(cmd, args...)
		}}
		if _, err := CheckpointHome(context.Background(), h.deps, h.scope, true, nil); err != nil {
			t.Fatalf("CheckpointHome: %v", err)
		}
		want := []string{"discard-home-snapshot", "snapshot-home", "thaw", "compress", "discard-home-snapshot"}
		if !reflect.DeepEqual(events, want) {
			t.Fatalf("events = %v, want %v", events, want)
		}
	})

	t.Run("no-op when clean", func(t *testing.T) {
		h := newFakeHome(&fakeHomeWorld{dirty: false, markerExists: true, archiveSize: 2048}, nil)
		res, err := CheckpointHome(context.Background(), h.deps, h.scope, false, nil)
		if err != nil || res.Status != "clean" {
			t.Fatalf("got (%+v, %v)", res, err)
		}
		if len(h.shell) != 2 || !strings.HasPrefix(h.shell[0], "find /srv/octogee/volumes/data ") || !strings.HasPrefix(h.shell[1], "find /srv/octogee/desktop-home ") {
			t.Fatalf("shell = %v", h.shell)
		}
		if len(h.fetches) != 0 {
			t.Fatalf("expected no fetches when clean, got %d", len(h.fetches))
		}
	})

	t.Run("uses inline archive hash when shell streams directly to disk", func(t *testing.T) {
		h := newFakeHome(&fakeHomeWorld{dirty: true, markerExists: true, archiveSize: 2048}, map[string]func() (int, any){
			"/internal/fleet/computer-home/checkpoint-url": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName, "upload": signedUploadBody()}
			},
			"/internal/fleet/computer-home/commit": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName, "size": 2048, "sha256": testCheckpointSHA}
			},
		})
		shaCalls := 0
		h.mfs.sha256Fn = func(string) (string, error) {
			shaCalls++
			return testCheckpointSHA, nil
		}
		streamed := false
		h.deps.Shell = &streamingMockShell{
			base: h.deps.Shell,
			streamFn: func(command string, args []string, destPath string) (int64, string, error) {
				streamed = true
				if command != "tar" || !strings.Contains(strings.Join(args, " "), "--file=-") {
					t.Fatalf("unexpected streaming args: %s %v", command, args)
				}
				return 2048, testCheckpointSHA, nil
			},
		}
		res, err := CheckpointHome(context.Background(), h.deps, h.scope, true, nil)
		if err != nil || res.Status != "uploaded" {
			t.Fatalf("got (%+v, %v)", res, err)
		}
		if !streamed || shaCalls != 0 {
			t.Fatalf("expected inline streaming without SHA256 re-read, streamed=%v shaCalls=%d", streamed, shaCalls)
		}
	})

	t.Run("retries with standard gzip compression after size cap or scratch disk full", func(t *testing.T) {
		for _, reason := range []string{"size cap", "scratch disk full"} {
			h := newFakeHome(&fakeHomeWorld{dirty: true, markerExists: true, archiveSize: 2048}, map[string]func() (int, any){
				"/internal/fleet/computer-home/checkpoint-url": func() (int, any) {
					return 200, map[string]any{"name": testCheckpointName, "upload": signedUploadBody()}
				},
				"/internal/fleet/computer-home/commit": func() (int, any) {
					return 200, map[string]any{"name": testCheckpointName}
				},
			})
			var standardCompression []bool
			baseShell := h.deps.Shell
			h.deps.Shell = &mockShell{fn: func(cmd string, args ...string) (ShellResult, error) {
				if cmd == "tar" {
					std := false
					for _, a := range args {
						if a == "--gzip" {
							std = true
						}
					}
					standardCompression = append(standardCompression, std)
					if len(standardCompression) == 1 {
						if reason == "scratch disk full" {
							return ShellResult{Code: 2, Stderr: "gzip: stdout: No space left on device"}, nil
						}
						h.world.archiveSize = VMHomeCheckpointMaxBytes + 1
					} else {
						h.world.archiveSize = 2048
					}
				}
				return baseShell.Run(cmd, args...)
			}}
			reqAt := int64(1234)
			res, err := CheckpointHome(context.Background(), h.deps, h.scope, true, &reqAt)
			if err != nil || res.Status != "uploaded" || res.Size != 2048 {
				t.Fatalf("%s: got (%+v, %v)", reason, res, err)
			}
			if !reflect.DeepEqual(standardCompression, []bool{false, true}) {
				t.Fatalf("%s: compression attempts = %v", reason, standardCompression)
			}
		}
	})

	t.Run("archives excludes uploads commits touches marker and prunes", func(t *testing.T) {
		h := newFakeHome(&fakeHomeWorld{dirty: true, markerExists: true, archiveSize: 2048}, map[string]func() (int, any){
			"/internal/fleet/computer-home/checkpoint-url": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName, "upload": signedUploadBody()}
			},
			"/internal/fleet/computer-home/commit": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName, "size": 2048, "sha256": testCheckpointSHA, "completedAt": 5}
			},
			"/internal/fleet/computer-home/prune": func() (int, any) {
				return 200, map[string]any{"deleted": 2}
			},
		})
		res, err := CheckpointHome(context.Background(), h.deps, h.scope, false, nil)
		if err != nil || res.Status != "uploaded" || res.Pruned == nil || *res.Pruned != 2 {
			t.Fatalf("got (%+v, %v)", res, err)
		}
		if len(h.fetches) != 4 {
			t.Fatalf("expected 4 fetches, got %d", len(h.fetches))
		}
		for _, i := range []int{0, 2, 3} {
			assertHomeIdentity(t, h.fetches[i])
		}
		if h.fetches[1].headers.Get("x-octogee-vm-home-token") != "" {
			t.Fatal("home identity sent to object storage")
		}
		if h.fetches[1].headers.Get("x-goog-if-generation-match") != "0" {
			t.Fatalf("missing required header on upload: %v", h.fetches[1].headers)
		}
		if len(h.touched) != 1 || h.touched[0].path != "/srv/octogee/home-checkpoint.marker" {
			t.Fatalf("touched = %+v", h.touched)
		}
		if !reflect.DeepEqual(h.removed, []string{"/tmp/octogee-home-checkpoint-xyz"}) {
			t.Fatalf("removed = %v", h.removed)
		}
	})

	t.Run("refuses oversized empty tar and upload errors with cleanup", func(t *testing.T) {
		big := newFakeHome(&fakeHomeWorld{dirty: true, markerExists: true, archiveSize: VMHomeCheckpointMaxBytes + 1}, nil)
		if _, err := CheckpointHome(context.Background(), big.deps, big.scope, true, nil); err == nil || !strings.Contains(err.Error(), "byte cap") {
			t.Fatalf("expected cap error, got %v", err)
		}
		if len(big.fetches) != 0 || !reflect.DeepEqual(big.removed, []string{"/tmp/octogee-home-checkpoint-xyz"}) {
			t.Fatalf("expected no fetches and temp removed")
		}

		empty := newFakeHome(&fakeHomeWorld{dirty: true, markerExists: true, archiveSize: 0}, nil)
		if _, err := CheckpointHome(context.Background(), empty.deps, empty.scope, true, nil); err == nil || !strings.Contains(err.Error(), "archive is empty") {
			t.Fatalf("expected empty error, got %v", err)
		}

		uploadFail := newFakeHome(&fakeHomeWorld{dirty: true, markerExists: true, archiveSize: 2048}, map[string]func() (int, any){
			"/internal/fleet/computer-home/checkpoint-url": func() (int, any) {
				u := signedUploadBody()
				u["url"] = "https://storage.example/fail"
				return 200, map[string]any{"name": testCheckpointName, "upload": u}
			},
			"/fail": func() (int, any) { return 412, map[string]any{} },
		})
		if _, err := CheckpointHome(context.Background(), uploadFail.deps, uploadFail.scope, true, nil); err == nil || !strings.Contains(err.Error(), "upload: HTTP 412") {
			t.Fatalf("expected upload 412 error, got %v", err)
		}
		if len(uploadFail.touched) != 0 {
			t.Fatalf("expected marker untouched on failure")
		}
	})

	t.Run("handles unreadable optional tool inventory and skips inventory for x11", func(t *testing.T) {
		h := newFakeHome(&fakeHomeWorld{dirty: true, markerExists: true, archiveSize: 2048}, map[string]func() (int, any){
			"/internal/fleet/computer-home/checkpoint-url": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName, "upload": signedUploadBody()}
			},
			"/internal/fleet/computer-home/commit": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName}
			},
		})
		h.deps.Desktop.Tools = func(context.Context) (*DesktopToolsStatus, error) {
			return nil, errors.New("optional cache unreadable")
		}
		if res, err := CheckpointHome(context.Background(), h.deps, h.scope, true, nil); err != nil || res.Status != "uploaded" {
			t.Fatalf("got (%+v, %v)", res, err)
		}
		if !h.logs.contains("retaining tool storage") {
			t.Fatalf("expected retaining tool storage log, got %+v", h.logs.entries)
		}

		hX11 := newFakeHome(&fakeHomeWorld{dirty: true, markerExists: true, archiveSize: 2048}, map[string]func() (int, any){
			"/internal/fleet/computer-home/checkpoint-url": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName, "upload": signedUploadBody()}
			},
			"/internal/fleet/computer-home/commit": func() (int, any) {
				return 200, map[string]any{"name": testCheckpointName}
			},
		})
		toolsCalled := false
		hX11.deps.Desktop.Tools = func(context.Context) (*DesktopToolsStatus, error) {
			toolsCalled = true
			return &DesktopToolsStatus{Rebuildable: true}, nil
		}
		hX11.scope.HostToolInventory = false
		if _, err := CheckpointHome(context.Background(), hX11.deps, hX11.scope, true, nil); err != nil {
			t.Fatalf("x11 CheckpointHome: %v", err)
		}
		if toolsCalled {
			t.Fatal("expected Desktop.Tools not called when HostToolInventory=false")
		}
	})
}

func TestRestoreAndFreshCheckpointBackedHome(t *testing.T) {
	recordBody := func() map[string]any {
		return map[string]any{
			"name":        testCheckpointName,
			"size":        2048,
			"sha256":      testCheckpointSHA,
			"completedAt": 5,
			"download":    map[string]any{"url": "https://storage.example/download", "method": "GET", "gcsPath": "p", "expiresAt": "e"},
		}
	}

	t.Run("preserved home and fresh 404", func(t *testing.T) {
		h := newFakeHome(nil, nil)
		res, err := RestoreHome(context.Background(), h.deps, h.scope)
		if err != nil || res.Status != "preserved" || len(h.fetches) != 0 {
			t.Fatalf("preserved got (%+v, %v)", res, err)
		}

		h404 := newFakeHome(&fakeHomeWorld{dataEntries: []string{}, archiveSize: 2048}, map[string]func() (int, any){
			"/internal/fleet/computer-home/download-url": func() (int, any) { return 404, map[string]any{"error": "no_checkpoint"} },
		})
		res404, err := RestoreHome(context.Background(), h404.deps, h404.scope)
		assertHomeIdentity(t, h404.fetches[0])
		if err != nil || res404.Status != "none" {
			t.Fatalf("fresh 404 got (%+v, %v)", res404, err)
		}
	})

	t.Run("times restore phases without logging signed URL and preserves tools", func(t *testing.T) {
		var now int64 = 12_000
		h := newFakeHome(&fakeHomeWorld{dataEntries: []string{}, archiveSize: 2048}, map[string]func() (int, any){
			"/internal/fleet/computer-home/download-url": func() (int, any) {
				b := recordBody()
				b["coverage"] = "builder-home-v2"
				b["writerProtocol"] = 2
				return 200, b
			},
		})
		h.deps.Now = func() int64 { return now }
		h.mfs.saveResponseFn = func(*http.Response, string) error { now += 7; return nil }
		h.mfs.sha256Fn = func(string) (string, error) { now += 5; return testCheckpointSHA, nil }
		h.deps.Shell = &mockShell{fn: func(string, ...string) (ShellResult, error) { now += 13; return ShellResult{}, nil }}
		var actions []string
		h.deps.Desktop.Run = func(_ context.Context, action string) error {
			actions = append(actions, action)
			now += 3
			return nil
		}
		h.mfs.replaceDirectoryFn = func(string, string) error { now += 17; return nil }
		var preservedArg []string
		h.mfs.replaceDirectoryContentF = func(_, _ string, preserved, _ []string) error {
			preservedArg = preserved
			return nil
		}

		res, err := RestoreHome(context.Background(), h.deps, h.scope)
		if err != nil || res.Status != "restored" {
			t.Fatalf("got (%+v, %v)", res, err)
		}
		if !reflect.DeepEqual(actions, []string{"stop-home", "reconcile-tools"}) {
			t.Fatalf("desktop actions = %v", actions)
		}
		wantPreserved := append(append([]string{}, HomeMetadataAuthorization...), HomeDesktopToolPaths...)
		if !reflect.DeepEqual(preservedArg, wantPreserved) {
			t.Fatalf("preserved = %v, want %v", preservedArg, wantPreserved)
		}
		for _, e := range h.logs.entries {
			raw, _ := json.Marshal(e.fields)
			if strings.Contains(e.msg, "https://storage.example/download") || strings.Contains(string(raw), "https://storage.example/download") {
				t.Fatalf("signed URL leaked in logs: %+v", e)
			}
		}
	})

	t.Run("fresh checkpoint gate order, insufficient space, 409 and admit", func(t *testing.T) {
		expected := &GatewayVmHomeCheckpoint{
			Name: testCheckpointName, Size: 2048, SHA256: testCheckpointSHA, InstanceID: strPtr("4242"),
			CompletedAt: 1000, Generation: strPtr("9007199254740993"), Coverage: strPtr("builder-home-v2"), WriterProtocol: intPtr(2),
		}
		current := recordBody()
		current["instanceId"] = expected.InstanceID
		current["completedAt"] = expected.CompletedAt
		current["generation"] = expected.Generation
		current["coverage"] = "builder-home-v2"
		current["writerProtocol"] = 2

		h := newFakeHome(&fakeHomeWorld{dataEntries: []string{}, archiveSize: 2048, freeBytes: 4095}, map[string]func() (int, any){
			"/internal/fleet/computer-home/download-url": func() (int, any) { return 200, current },
		})
		h.scope.RestoreCheckpoint = expected
		h.files[h.scope.RestoreGate] = true

		if _, err := RestoreHome(context.Background(), h.deps, h.scope); err == nil || !strings.Contains(err.Error(), "needs 4096 bytes free") {
			t.Fatalf("expected insufficient space error, got %v", err)
		}
		if !h.files[h.scope.RestoreGate] {
			t.Fatal("expected gate preserved on space error")
		}

		h.world.freeBytes = 1024 * 1024 * 1024 * 1024
		if res, err := RestoreHome(context.Background(), h.deps, h.scope); err != nil || res.Status != "restored" {
			t.Fatalf("RestoreHome: %+v, %v", res, err)
		}
		if !h.files[h.scope.RestoreGate] {
			t.Fatal("expected gate closed until admitHome")
		}
		if err := AdmitHome(context.Background(), h.deps, h.scope); err != nil {
			t.Fatalf("AdmitHome: %v", err)
		}
		if h.files[h.scope.RestoreGate] {
			t.Fatal("expected gate removed after admitHome")
		}

		h409 := newFakeHome(&fakeHomeWorld{dataEntries: []string{}, archiveSize: 2048}, map[string]func() (int, any){
			"/internal/fleet/computer-home/download-url": func() (int, any) {
				return 409, map[string]any{"error": "home_restore_checkpoint_unavailable"}
			},
		})
		h409.scope.RestoreCheckpoint = expected
		h409.files[h409.scope.RestoreGate] = true
		if _, err := RestoreHome(context.Background(), h409.deps, h409.scope); err == nil || !strings.Contains(err.Error(), "HTTP 409") {
			t.Fatalf("expected HTTP 409, got %v", err)
		}
		if !h409.files[h409.scope.RestoreGate] {
			t.Fatal("expected gate kept on 409")
		}
	})

	t.Run("required disposable checkpoint validation", func(t *testing.T) {
		expected := &GatewayVmHomeCheckpoint{
			Name: testCheckpointName, Size: 2048, SHA256: testCheckpointSHA,
			InstanceID: strPtr("4242"), CompletedAt: 1000, Generation: strPtr("9007199254740993"),
		}
		for _, field := range []string{"generation", "instanceId", "sha256", "name", "size", "completedAt"} {
			h := newFakeHome(&fakeHomeWorld{archiveSize: 2048}, map[string]func() (int, any){
				"/internal/fleet/computer-home/download-url": func() (int, any) {
					m := map[string]any{
						"name": expected.Name, "size": expected.Size, "sha256": expected.SHA256,
						"instanceId": expected.InstanceID, "completedAt": expected.CompletedAt, "generation": expected.Generation,
						"download": map[string]any{"url": "https://storage.example/download", "method": "GET"},
					}
					if field == "size" || field == "completedAt" {
						m[field] = 7
					} else {
						m[field] = "different"
					}
					return 200, m
				},
			})
			h.scope.RestoreCheckpoint = expected
			if _, err := RestoreHome(context.Background(), h.deps, h.scope); err == nil || (!strings.Contains(err.Error(), "invalid checkpoint") && !strings.Contains(err.Error(), "required checkpoint")) {
				t.Fatalf("field %s: expected validation error, got %v", field, err)
			}
		}
	})
}

func TestHomeDiagnosticsBoundary(t *testing.T) {
	if runtime.GOOS != "linux" {
		args := TarCreateArgs("/tmp/home.tar.gz", HomeScope{
			Slug: "user1", DataDir: "/srv/octogee/volumes/data", DesktopDir: "/srv/octogee/desktop-home",
			DesktopToolsRebuildable: true,
		}, false)
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "--exclude=data/.octogee-source-doctor-diagnostics") {
			t.Fatalf("missing doctor diagnostics exclusion in %v", args)
		}
		return
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar unavailable")
	}
	for _, diag := range []string{SourceDoctorDiagnosticsHomePath, CarriedAgentDiagnosticsHomePath} {
		root := t.TempDir()
		data := filepath.Join(root, "data")
		desktop := filepath.Join(root, "desktop-home")
		privateFile := filepath.Join(data, diag, "slot-0", "stdout.bin")
		persona := filepath.Join(data, ".openclaw", "customers", "user1", "AGENTS.md")
		userFile := filepath.Join(data, "Documents", diag, "notes.txt")
		adjacentFile := filepath.Join(data, diag+"-user", "notes.txt")
		desktopFile := filepath.Join(desktop, "Documents", "notes.txt")
		for _, pair := range [][2]string{
			{privateFile, "operator-private-output"},
			{persona, "original persona"},
			{userFile, "user file with the same directory name"},
			{adjacentFile, "adjacent user directory"},
			{desktopFile, "desktop notes"},
		} {
			_ = os.MkdirAll(filepath.Dir(pair[0]), 0o755)
			_ = os.WriteFile(pair[0], []byte(pair[1]), 0o644)
		}
		scope := HomeScope{
			Slug: "user1", DataDir: data, DesktopDir: desktop,
			Marker: filepath.Join(root, "marker"), RestorePending: filepath.Join(root, "pending"), RestoreGate: filepath.Join(root, "gate"),
			HostToolInventory: true,
		}
		archive := filepath.Join(root, "checkpoint.tar.gz")
		out, err := exec.Command("tar", TarCreateArgs(archive, scope, true)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tar create failed: %v\n%s", err, string(out))
		}
		listed, _ := exec.Command("tar", "--list", "--gzip", "--file="+archive).CombinedOutput()
		if strings.Contains(string(listed), "data/"+diag+"/") {
			t.Fatalf("archive leaked diagnostic path: %s", string(listed))
		}
		if !strings.Contains(string(listed), "data/Documents/"+diag+"/notes.txt") || !strings.Contains(string(listed), "data/"+diag+"-user/notes.txt") {
			t.Fatalf("archive missing allowed user paths: %s", string(listed))
		}

		old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		marker := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
		changed := time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
		_ = filepath.Walk(data, func(p string, _ os.FileInfo, _ error) error {
			_ = os.Chtimes(p, old, old)
			return nil
		})
		_ = os.WriteFile(scope.Marker, []byte("marker"), 0o644)
		_ = os.Chtimes(scope.Marker, marker, marker)
		_ = os.Chtimes(privateFile, changed, changed)
		_ = os.Chtimes(filepath.Join(data, diag), changed, changed)
		findOut, _ := exec.Command("find", FindDirtyArgs(data, scope.Marker, true, false)...).CombinedOutput()
		if strings.TrimSpace(string(findOut)) != "" {
			t.Fatalf("diagnostics change triggered dirty check: %q", string(findOut))
		}
		_ = os.Chtimes(userFile, changed, changed)
		findOut, _ = exec.Command("find", FindDirtyArgs(data, scope.Marker, true, false)...).CombinedOutput()
		if strings.TrimSpace(string(findOut)) != userFile {
			t.Fatalf("user file change missed: %q", string(findOut))
		}
	}
}

type streamingMockShell struct {
	base     HomeShell
	streamFn func(command string, args []string, destPath string) (int64, string, error)
}

func (s *streamingMockShell) Run(command string, args ...string) (ShellResult, error) {
	return s.base.Run(command, args...)
}

func (s *streamingMockShell) StreamCommandToFileAndHash(command string, args []string, destPath string) (int64, string, error) {
	return s.streamFn(command, args, destPath)
}
