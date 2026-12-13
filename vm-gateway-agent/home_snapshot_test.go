package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHomeSnapshotHelper(t *testing.T) {
	newFixture := func() (*fakeDocker, SnapshotDeps, *sync.Mutex, *[]string, *bool, *int, *bool) {
		var mu sync.Mutex
		var callLog []string
		code := 0
		hangWait := false
		cleanupFailed := false
		deletes := 0
		existsVal := true
		var shellCalls []string

		eng := &fakeDocker{}
		var createBodies []map[string]any
		mfs := newMockHomeFs()
		mfs.existsFn = func(string) (bool, error) { return existsVal, nil }

		var mockReq func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (int, []byte, error)
		mockReq = func(ctx context.Context, method, reqPath string, body any, _ map[string]string) (int, []byte, error) {
			mu.Lock()
			callLog = append(callLog, method+" "+reqPath)
			isDel := method == http.MethodDelete
			delFail := cleanupFailed
			waitHang := hangWait
			statusCode := code
			if isDel {
				deletes++
			}
			curDeletes := deletes
			mu.Unlock()

			if strings.HasSuffix(reqPath, "/json") {
				b, _ := json.Marshal(map[string]any{"Image": "sha256:agent-image"})
				return 200, b, nil
			}
			if isDel {
				if curDeletes > 1 && delFail {
					return 0, nil, errors.New("remove failed")
				}
				return 204, nil, nil
			}
			if strings.HasSuffix(reqPath, "/wait") {
				if waitHang {
					<-ctx.Done()
					return 0, nil, ctx.Err()
				}
				b, _ := json.Marshal(map[string]any{"StatusCode": statusCode})
				return 200, b, nil
			}
			if strings.HasPrefix(reqPath, "/containers/create") {
				if m, ok := body.(map[string]any); ok {
					mu.Lock()
					createBodies = append(createBodies, m)
					mu.Unlock()
				}
				return 201, []byte(`{"Id":"helper"}`), nil
			}
			return 204, nil, nil
		}
		_ = mockReq

		customEng := &snapshotMockEngine{fn: func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (int, []byte, error) {
			return mockReq(ctx, method, reqPath, body, headers)
		}, bodies: &createBodies}

		deps := SnapshotDeps{
			Engine:    customEng,
			StateRoot: "/srv/octogee",
			Fs:        mfs,
			Shell: &mockShell{fn: func(cmd string, args ...string) (ShellResult, error) {
				mu.Lock()
				shellCalls = append(shellCalls, cmd+" "+strings.Join(args, " "))
				mu.Unlock()
				return ShellResult{Code: 0}, nil
			}},
		}
		return eng, deps, &mu, &callLog, &hangWait, &code, &cleanupFailed
	}

	t.Run("captures read-only btrfs snapshot with running agent image", func(t *testing.T) {
		_, deps, _, callLog, _, _, _ := newFixture()
		customEng := deps.Engine.(*snapshotMockEngine)
		var synced bool
		var mkdirPath string
		deps.Shell = &mockShell{fn: func(cmd string, args ...string) (ShellResult, error) {
			if cmd == "sync" && len(args) == 2 && args[0] == "-f" && args[1] == "/srv/octogee" {
				synced = true
			}
			return ShellResult{}, nil
		}}
		deps.Fs = &mockHomeFs{
			mkdirFn: func(p string, _ os.FileMode) error {
				mkdirPath = p
				return nil
			},
			existsFn: func(string) (bool, error) { return true, nil },
		}

		if err := CaptureHomeSnapshot(context.Background(), deps); err != nil {
			t.Fatalf("CaptureHomeSnapshot: %v", err)
		}
		if !synced {
			t.Fatal("expected sync -f /srv/octogee")
		}
		if mkdirPath != "/srv/octogee/.home-checkpoint" {
			t.Fatalf("mkdir = %q", mkdirPath)
		}
		if len(*customEng.bodies) != 1 {
			t.Fatalf("expected 1 container create, got %d", len(*customEng.bodies))
		}
		body := (*customEng.bodies)[0]
		if body["Image"] != "sha256:agent-image" || body["User"] != "0:0" || body["NetworkDisabled"] != true {
			t.Fatalf("unexpected container create body: %+v", body)
		}
		hc := body["HostConfig"].(map[string]any)
		if !reflect.DeepEqual(hc["CapDrop"], []string{"ALL"}) || !reflect.DeepEqual(hc["CapAdd"], []string{"SYS_ADMIN"}) || hc["ReadonlyRootfs"] != true {
			t.Fatalf("unexpected HostConfig: %+v", hc)
		}
		if last := (*callLog)[len(*callLog)-1]; last != "DELETE /containers/"+HomeSnapshotContainer+"?force=true&v=false" {
			t.Fatalf("last call = %q", last)
		}
	})

	t.Run("deletes fixed snapshot and skips absent snapshot", func(t *testing.T) {
		_, deps, _, callLog, _, _, _ := newFixture()
		customEng := deps.Engine.(*snapshotMockEngine)
		exists := true
		deps.Fs = &mockHomeFs{existsFn: func(string) (bool, error) { return exists, nil }}

		if err := DiscardHomeSnapshot(context.Background(), deps); err != nil {
			t.Fatalf("DiscardHomeSnapshot: %v", err)
		}
		if len(*customEng.bodies) != 1 || !reflect.DeepEqual((*customEng.bodies)[0]["Cmd"], []string{"subvolume", "delete", "/octogee-home/.home-checkpoint/snapshot"}) {
			t.Fatalf("unexpected delete cmd: %+v", *customEng.bodies)
		}
		*callLog = nil
		exists = false
		if err := DiscardHomeSnapshot(context.Background(), deps); err != nil {
			t.Fatalf("DiscardHomeSnapshot absent: %v", err)
		}
		if len(*callLog) != 0 {
			t.Fatalf("expected no docker calls when absent, got %+v", *callLog)
		}
	})

	t.Run("keeps snapshot failure and cleanup failure visible", func(t *testing.T) {
		_, deps, _, _, _, code, cleanupFailed := newFixture()
		*code = 1
		*cleanupFailed = true
		err := CaptureHomeSnapshot(context.Background(), deps)
		if err == nil || !strings.Contains(err.Error(), "exited 1") || !strings.Contains(err.Error(), "remove failed") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("removes helper when wait exceeds deadline", func(t *testing.T) {
		_, deps, mu, callLog, hangWait, _, _ := newFixture()
		mu.Lock()
		*hangWait = true
		mu.Unlock()
		deps.SnapshotTimeout = 20 * time.Millisecond
		err := CaptureHomeSnapshot(context.Background(), deps)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timeout error, got %v", err)
		}
		mu.Lock()
		last := (*callLog)[len(*callLog)-1]
		mu.Unlock()
		if !strings.HasPrefix(last, "DELETE ") {
			t.Fatalf("expected final DELETE cleanup, got %q", last)
		}
	})
}

type snapshotMockEngine struct {
	fn     func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (int, []byte, error)
	bodies *[]map[string]any
}

func (s *snapshotMockEngine) Request(ctx context.Context, method, reqPath string, body any, headers map[string]string) (*DockerResponse, error) {
	status, raw, err := s.fn(ctx, method, reqPath, body, headers)
	return &DockerResponse{Status: status, Raw: raw, Body: parseDockerBody(raw)}, err
}
