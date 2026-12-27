package prestopflush

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (c *callLog) add(name string) {
	c.mu.Lock()
	c.calls = append(c.calls, name)
	c.mu.Unlock()
}

func (c *callLog) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.calls))
	copy(out, c.calls)
	return out
}

func (c *callLog) joined() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.calls, ",")
}

func TestPreStopFlushRunsDurableSavesInOrderAndReportsEveryFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failing string
	}{
		{"nothing fails", ""},
		{"quiescence fails", "quiesce"},
		{"workspace flush fails", "workspace"},
		{"blob sync fails", "blobs"},
		{"system config fails", "system-config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &callLog{}
			step := func(name string) func(context.Context) error {
				return func(context.Context) error {
					log.add(name)
					if name == tc.failing {
						return errors.New(name + " failed")
					}
					return nil
				}
			}
			commit := strings.Repeat("a", 40)
			res := RunGatewayPreStopFlush(context.Background(), GatewayPreStopFlushDeps{
				GatewayID:       "builder-a",
				GatewayClass:    "isolated",
				QuiesceSessions: step("quiesce"),
				FlushFiles:      step("workspace"),
				SyncBlobs:       step("blobs"),
				SyncSystemConfig: func(ctx context.Context) (string, error) {
					if err := step("system-config")(ctx); err != nil {
						return "", err
					}
					return commit, nil
				},
			})
			calls := log.snapshot()
			indexOf := func(name string) int {
				for i, c := range calls {
					if c == name {
						return i
					}
				}
				return -1
			}
			qIdx, wIdx, bIdx, sIdx := indexOf("quiesce"), indexOf("workspace"), indexOf("blobs"), indexOf("system-config")
			if len(calls) != 4 || qIdx != 0 || wIdx < 0 || bIdx < 0 || sIdx < 0 || wIdx >= bIdx {
				t.Fatalf("calls %v", calls)
			}
			if res.OK != (tc.failing == "") {
				t.Fatalf("ok=%v with %q failing", res.OK, tc.failing)
			}
			for _, s := range res.Steps {
				failed := s.Status == "failed"
				wantFailed := tc.failing != "" && strings.HasPrefix(s.Error, tc.failing)
				if failed != wantFailed {
					t.Fatalf("step %+v", s)
				}
			}
			if wantCommit := map[bool]string{true: commit, false: ""}[tc.failing != "system-config"]; res.SystemConfigCommit != wantCommit {
				t.Fatalf("commit %q", res.SystemConfigCommit)
			}
		})
	}
}

func TestPreStopFlushStartsTheRuntimeSnapshotAfterQuiescenceAlongsideRepositoryFlushes(t *testing.T) {
	log := &callLog{}
	runtimeStarted := make(chan struct{})
	releaseRuntime := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		res := RunGatewayPreStopFlush(context.Background(), GatewayPreStopFlushDeps{
			GatewayID:       "builder-a",
			GatewayClass:    "isolated",
			QuiesceSessions: func(context.Context) error { log.add("quiesce"); return nil },
			SyncRuntimeState: func(context.Context) error {
				log.add("runtime")
				close(runtimeStarted)
				<-releaseRuntime
				return nil
			},
			FlushFiles: func(context.Context) error {
				select {
				case <-runtimeStarted:
				case <-time.After(2 * time.Second):
					return errors.New("the runtime snapshot was serialized behind the workspace flush")
				}
				log.add("workspace")
				return nil
			},
		})
		done <- res.OK
	}()
	select {
	case <-done:
		t.Fatal("the flush finished before its runtime snapshot")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseRuntime)
	if ok := <-done; !ok || log.joined() != "quiesce,runtime,workspace" {
		t.Fatalf("ok=%v calls=%s", ok, log.joined())
	}
}

func TestPreStopFlushResolvesItsGatewayAndOnlyCheckpointsADedicatedUsersConfig(t *testing.T) {
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	if cfg := ResolveConfig(env(map[string]string{})); cfg.GatewayID != "default" || cfg.BuilderSlug != "" {
		t.Fatalf("%+v", cfg)
	}
	if cfg := ResolveConfig(env(map[string]string{"GATEWAY_ID": "local"})); cfg.GatewayID != "default" {
		t.Fatalf("%+v", cfg)
	}
	if cfg := ResolveConfig(env(map[string]string{"GATEWAY_ID": "gw-shared-1", "GATEWAY_CLASS": "shared"})); cfg.GatewayID != "gw-shared-1" || cfg.BuilderSlug != "" {
		t.Fatalf("a shared pod claimed a user: %+v", cfg)
	}
}

func TestPreStopFlushGoesOnWhenItCannotMarkThatItStarted(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenPath, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	lookup := func(k string) string {
		return map[string]string{
			"GATEWAY_ID": "gw-dedicated-1", "GATEWAY_CLASS": "dedicated", "OPENCLAW_DIR": dir, "FLEET_BROKER_URL": "http://broker.local",
			"OCTOGEE_API_SA_TOKEN_PATH": tokenPath, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": tokenPath,
		}[k]
	}
	reports := &callLog{}
	broker := fleetbroker.NewClient("gw-dedicated-1", "rev-1", fleetbroker.ClientOptions{
		LookupEnv: lookup,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			reports.add(r.URL.Path + " " + string(raw))
			return jsonResponse(http.StatusOK, map[string]any{"ok": true}, nil), nil
		})},
	})
	logs := &callLog{}
	res, err := RunFullFlush(context.Background(), FullFlushOptions{
		LookupEnv:        lookup,
		Broker:           broker,
		SessionReader:    &fakeSessionReader{},
		MarkPreStop:      func() error { return errors.New("read-only filesystem") },
		SyncPath:         func(context.Context, string) error { return nil },
		BlobStoreForSlug: func(string) BlobStore { return nil },
		Log:              logs.add,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.joined(), "could not tell the supervisor that the flush started") {
		t.Fatalf("logs %s", logs.joined())
	}
	if got := reports.joined(); !strings.Contains(got, `"phase":"started"`) || !strings.Contains(got, `"phase":"completed"`) {
		t.Fatalf("broker reports %s", got)
	}
	for _, s := range res.Steps {
		if s.Name == "system-config" && s.Status != "skipped" {
			t.Fatalf("a pod without a claimed user checkpointed system config: %+v", s)
		}
	}
}

func TestPreStopFlushRunsSystemConfigConcurrentlyWithWorkspaceFlush(t *testing.T) {
	sysCfgStarted := make(chan struct{})
	releaseSysCfg := make(chan struct{})
	var blobSawWorkspace bool
	var mu sync.Mutex
	var workspaceDone bool
	commit := strings.Repeat("b", 40)

	done := make(chan fleetbroker.PreStopFlushResult, 1)
	go func() {
		done <- RunGatewayPreStopFlush(context.Background(), GatewayPreStopFlushDeps{
			GatewayID:       "builder-a",
			GatewayClass:    "isolated",
			QuiesceSessions: func(context.Context) error { return nil },
			SyncSystemConfig: func(context.Context) (string, error) {
				close(sysCfgStarted)
				<-releaseSysCfg
				return commit, nil
			},
			FlushFiles: func(context.Context) error {
				select {
				case <-sysCfgStarted:
				case <-time.After(2 * time.Second):
					return errors.New("system-config was serialized behind workspace flush")
				}
				mu.Lock()
				workspaceDone = true
				mu.Unlock()
				return nil
			},
			SyncBlobs: func(context.Context) error {
				mu.Lock()
				blobSawWorkspace = workspaceDone
				mu.Unlock()
				return nil
			},
		})
	}()

	select {
	case <-done:
		t.Fatal("flush finished before system-config completed")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseSysCfg)
	res := <-done
	if !res.OK || res.SystemConfigCommit != commit || !blobSawWorkspace {
		t.Fatalf("ok=%v commit=%q blobSawWorkspace=%v steps=%+v", res.OK, res.SystemConfigCommit, blobSawWorkspace, res.Steps)
	}
}
