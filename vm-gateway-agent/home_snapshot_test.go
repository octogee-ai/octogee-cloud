package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHomeSnapshotHelper(t *testing.T) {
	type fixture struct {
		deps                    SnapshotDeps
		calls                   []string
		bodies                  []map[string]any
		exitCode                int
		hangWait, cleanupFailed bool
	}
	newFixture := func() *fixture {
		f := &fixture{}
		fs := newMockHomeFs()
		fs.existsFn = func(string) (bool, error) { return true, nil }
		deletes := 0
		// A request that timed out may still be running when the next one starts.
		var mu sync.Mutex
		f.deps = SnapshotDeps{
			StateRoot: "/srv/octogee",
			Fs:        fs,
			Shell:     &mockShell{fn: func(string, ...string) (ShellResult, error) { return ShellResult{Code: 0}, nil }},
			Engine: snapshotMockEngine(func(ctx context.Context, method, reqPath string, body any) (int, string, error) {
				mu.Lock()
				f.calls = append(f.calls, method+" "+reqPath)
				mu.Unlock()
				switch {
				case strings.HasSuffix(reqPath, "/json"):
					return 200, `{"Image":"sha256:agent-image"}`, nil
				case method == http.MethodDelete:
					if deletes++; deletes > 1 && f.cleanupFailed {
						return 0, "", errors.New("remove failed")
					}
				case strings.HasSuffix(reqPath, "/wait"):
					if f.hangWait {
						<-ctx.Done()
						return 0, "", ctx.Err()
					}
					return 200, fmt.Sprintf(`{"StatusCode":%d}`, f.exitCode), nil
				case strings.HasPrefix(reqPath, "/containers/create"):
					f.bodies = append(f.bodies, body.(map[string]any))
					return 201, `{"Id":"helper"}`, nil
				}
				return 204, "", nil
			}),
		}
		return f
	}

	t.Run("captures read-only btrfs snapshot with running agent image", func(t *testing.T) {
		f := newFixture()
		var synced bool
		var mkdirPath string
		f.deps.Shell = &mockShell{fn: func(cmd string, args ...string) (ShellResult, error) {
			if cmd == "sync" && len(args) == 2 && args[0] == "-f" && args[1] == "/srv/octogee" {
				synced = true
			}
			return ShellResult{}, nil
		}}
		f.deps.Fs = &mockHomeFs{
			mkdirFn: func(p string, _ os.FileMode) error {
				mkdirPath = p
				return nil
			},
			existsFn: func(string) (bool, error) { return true, nil },
		}

		if err := CaptureHomeSnapshot(context.Background(), f.deps); err != nil {
			t.Fatalf("CaptureHomeSnapshot: %v", err)
		}
		if !synced {
			t.Fatal("expected sync -f /srv/octogee")
		}
		if mkdirPath != "/srv/octogee/.home-checkpoint" {
			t.Fatalf("mkdir = %q", mkdirPath)
		}
		if len(f.bodies) != 1 {
			t.Fatalf("expected 1 container create, got %d", len(f.bodies))
		}
		body := f.bodies[0]
		if body["Image"] != "sha256:agent-image" || body["User"] != "0:0" || body["NetworkDisabled"] != true {
			t.Fatalf("unexpected container create body: %+v", body)
		}
		hc := body["HostConfig"].(map[string]any)
		if !reflect.DeepEqual(hc["CapDrop"], []string{"ALL"}) || !reflect.DeepEqual(hc["CapAdd"], []string{"SYS_ADMIN"}) || hc["ReadonlyRootfs"] != true {
			t.Fatalf("unexpected HostConfig: %+v", hc)
		}
		if last := f.calls[len(f.calls)-1]; last != "DELETE /containers/"+HomeSnapshotContainer+"?force=true&v=false" {
			t.Fatalf("last call = %q", last)
		}
	})

	t.Run("deletes fixed snapshot and skips absent snapshot", func(t *testing.T) {
		f := newFixture()
		exists := true
		f.deps.Fs = &mockHomeFs{existsFn: func(string) (bool, error) { return exists, nil }}

		if err := DiscardHomeSnapshot(context.Background(), f.deps); err != nil {
			t.Fatalf("DiscardHomeSnapshot: %v", err)
		}
		if len(f.bodies) != 1 || !reflect.DeepEqual(f.bodies[0]["Cmd"], []string{"subvolume", "delete", "/octogee-home/.home-checkpoint/snapshot"}) {
			t.Fatalf("unexpected delete cmd: %+v", f.bodies)
		}
		f.calls = nil
		exists = false
		if err := DiscardHomeSnapshot(context.Background(), f.deps); err != nil {
			t.Fatalf("DiscardHomeSnapshot absent: %v", err)
		}
		if len(f.calls) != 0 {
			t.Fatalf("expected no docker calls when absent, got %+v", f.calls)
		}
	})

	t.Run("keeps snapshot failure and cleanup failure visible", func(t *testing.T) {
		f := newFixture()
		f.exitCode, f.cleanupFailed = 1, true
		err := CaptureHomeSnapshot(context.Background(), f.deps)
		if err == nil || !strings.Contains(err.Error(), "exited 1") || !strings.Contains(err.Error(), "remove failed") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("removes helper when wait exceeds deadline", func(t *testing.T) {
		f := newFixture()
		f.hangWait = true
		f.deps.SnapshotTimeout = 20 * time.Millisecond
		err := CaptureHomeSnapshot(context.Background(), f.deps)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timeout error, got %v", err)
		}
		last := f.calls[len(f.calls)-1]
		if !strings.HasPrefix(last, "DELETE ") {
			t.Fatalf("expected final DELETE cleanup, got %q", last)
		}
	})
}

type snapshotMockEngine func(ctx context.Context, method, reqPath string, body any) (int, string, error)

func (s snapshotMockEngine) Request(ctx context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, error) {
	status, raw, err := s(ctx, method, reqPath, body)
	return &DockerResponse{Status: status, Raw: []byte(raw), Body: parseDockerBody([]byte(raw))}, err
}
