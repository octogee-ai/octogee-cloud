package provisioner

import (
	"context"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

func writeSource(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		file := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

var liveSourceFiles = map[string]string{
	"customer-keys/alice/key":                          "fixture",
	"customers/alice/data":                             "fixture",
	"git-metadata/alice/workspace.git/HEAD":            "ref: refs/heads/main\n",
	"agents/octogee-alice-coach/openclaw-agent.sqlite": "fixture",
}

func TestOnlyThePreCopyAdmitsAFileThatDisappearsDuringTheCheck(t *testing.T) {
	for _, tc := range []struct{ mode, listed, removed, code string }{
		{"pre", "git-metadata/alice/workspace.git", "git-metadata/alice/workspace.git/HEAD", ""},
		{"pre", "git-metadata/alice", "git-metadata/alice/workspace.git", ""},
		{"pre", "git-metadata/alice", "git-metadata/alice", "source-inventory-missing"},
		{"pre", "customers/alice", "customers", "source-inventory-missing"},
		{"keys", "customer-keys/alice", "customer-keys/alice/key", "source-inventory-missing"},
		{"final", "git-metadata/alice/workspace.git", "git-metadata/alice/workspace.git/HEAD", "source-inventory-missing"},
	} {
		t.Run(tc.mode+" "+tc.removed, func(t *testing.T) {
			f := newSignedTransfer(t, nil)
			writeSource(t, f.src, liveSourceFiles)
			claim, err := f.from.transferClaim(t.Context(), transferScope{"mig", "alice", "pre"}, true)
			if err != nil {
				t.Fatal(err)
			}
			list := sourcetransferstage.ReadSourceDir
			t.Cleanup(func() { sourcetransferstage.ReadSourceDir = list })
			removed := false
			sourcetransferstage.ReadSourceDir = func(dir string) ([]os.DirEntry, error) {
				entries, err := list(dir)
				if dir == filepath.Join(f.src, tc.listed) {
					removed = true
					if err := os.RemoveAll(filepath.Join(f.src, tc.removed)); err != nil {
						t.Error(err)
					}
				}
				return entries, err
			}
			_, err = f.from.transferPaths(transferScope{"mig", "alice", tc.mode}, claim)
			if !removed || tc.code == "" && err != nil || tc.code != "" && (err == nil || inventoryRefusal(err) != tc.code) {
				t.Fatalf("removed %v: %v", removed, err)
			}
		})
	}
}

func TestSourceRefusalNamesTheFailedCheck(t *testing.T) {
	const (
		snapshot = "/internal/fleet/user-snapshot"
		anchors  = "/internal/fleet/agent-anchors/read"
	)
	for _, tc := range []struct {
		code   string
		spoil  func(t *testing.T, src string)
		path   string
		read   int64
		status int
		body   string
	}{
		{code: "source-inventory-type", spoil: func(t *testing.T, src string) {
			if err := os.Symlink("/tmp", filepath.Join(src, "customers/alice/link")); err != nil {
				t.Fatal(err)
			}
		}},
		{code: "source-inventory-limit", spoil: func(t *testing.T, src string) {
			if err := os.Truncate(filepath.Join(src, "customers/alice/data"), 256<<20+1); err != nil {
				t.Fatal(err)
			}
		}},
		{code: "source-inventory-missing", spoil: func(t *testing.T, src string) {
			if err := os.RemoveAll(filepath.Join(src, "agents/octogee-alice-coach")); err != nil {
				t.Fatal(err)
			}
		}},
		{code: "source-inventory-path", spoil: func(t *testing.T, src string) {
			agent := filepath.Join(src, "agents/octogee-alice-coach")
			if err := os.RemoveAll(agent); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(src, "customers/alice"), agent); err != nil {
				t.Fatal(err)
			}
		}},
		{code: "source-authority-refused", path: snapshot, read: 1, status: 200, body: `{"user":{"uid":"u","slug":"alice","gatewayId":"other","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"test"}}`},
		{code: "source-authority-refused", path: anchors, read: 1, status: 409, body: `{"error":"agent_anchor_conflict"}`},
		{code: "source-authority-changed", path: anchors, read: 2, status: 200, body: `{"anchors":[{"agentId":"octogee-alice-coach","storeId":"22222222-aaaa-bbbb-cccc-dddddddddddd","schema":"test"}]}`},
	} {
		t.Run(tc.code+"-"+strconv.Itoa(tc.status), func(t *testing.T) {
			var reads atomic.Int64
			f := newSignedTransfer(t, func(path string) (int, string, error) {
				if path != tc.path || reads.Add(1) != tc.read {
					return 0, "", nil
				}
				return tc.status, tc.body, nil
			})
			writeSource(t, f.src, liveSourceFiles)
			if tc.spoil != nil {
				tc.spoil(t, f.src)
			}
			var logged []string
			f.from.Log = func(line string) { logged = append(logged, line) }
			_, cert, err := migrationCertificate()
			if err != nil {
				t.Fatal(err)
			}
			answer := f.call(f.from, "push-rsync-state", map[string]any{
				"migrationId": "mig", "slug": "alice", "mode": "pre", "rpcPhase": "push-rsync-state", "transferUser": "test", "transferKey": "fixture",
				"targetHost": "127.0.0.1", "targetPort": 12345, "targetCertificatePem": cert,
			}, 409)
			if answer["error"] != "source ownership or inventory unavailable" || !slices.Equal(logged, []string{"[native-sync] " + tc.code + " failed"}) {
				t.Fatalf("answered %v, logged %q", answer, logged)
			}
		})
	}
}

// The platform refuses its answer while one of its own dependencies restarts.
func platformOutage(length time.Duration, failure func() (int, string, error)) platformAnswers {
	var reads int
	var began time.Time
	return func(path string) (int, string, error) {
		if path != "/internal/fleet/user-snapshot" {
			return 0, "", nil
		}
		if reads++; reads == 2 {
			began = time.Now()
		}
		if reads < 2 || time.Since(began) >= length {
			return 0, "", nil
		}
		return failure()
	}
}

func TestSourceCheckOutlastsAPlatformRestart(t *testing.T) {
	for name, failure := range map[string]func() (int, string, error){
		"unavailable": func() (int, string, error) {
			time.Sleep(3 * time.Second)
			return http.StatusServiceUnavailable, `{"error":"runtime_model_policy_unavailable"}`, nil
		},
		"refused connection": func() (int, string, error) { return 0, "", syscall.ECONNREFUSED },
		"no answer":          func() (int, string, error) { return 0, "", context.DeadlineExceeded },
	} {
		for _, mode := range []string{"keys", "pre"} {
			t.Run(name+" "+mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := newSignedTransfer(t, platformOutage(8*time.Second, failure))
					writeSource(t, f.src, liveSourceFiles)
					request := transferRequest{transferScope: transferScope{"mig", "alice", mode}}
					if sources, err := f.from.exportSources(t.Context(), request); err != nil || len(sources) == 0 {
						t.Fatalf("a short outage cancelled the copy: %d sources, %v", len(sources), err)
					}
				})
			})
		}
	}
}

func TestSourceCheckGivesUpOnALongOutage(t *testing.T) {
	for name, failure := range map[string]func() (int, string, error){
		"unavailable": func() (int, string, error) { return http.StatusServiceUnavailable, "{}", nil },
		"no answer":   func() (int, string, error) { return 0, "", context.DeadlineExceeded },
	} {
		for _, mode := range []string{"keys", "pre"} {
			t.Run(name+" "+mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := newSignedTransfer(t, platformOutage(time.Hour, failure))
					writeSource(t, f.src, liveSourceFiles)
					var logged []string
					f.from.Log = func(line string) { logged = append(logged, line) }
					start := time.Now()
					_, err := f.from.exportSources(t.Context(), transferRequest{transferScope: transferScope{"mig", "alice", mode}})
					if waited := time.Since(start); err == nil || waited != 30*time.Second {
						t.Fatalf("stopped after %v: %v", waited, err)
					}
					if !slices.Equal(logged, []string{"[native-sync] waiting for the platform", "[native-sync] source-authority-unavailable failed"}) {
						t.Fatalf("logged %q", logged)
					}
				})
			})
		}
	}
}

func TestSourceCheckStillRefusesAChangeDuringAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outage := platformOutage(8*time.Second, func() (int, string, error) { return http.StatusServiceUnavailable, "{}", nil })
		down := false
		f := newSignedTransfer(t, func(path string) (int, string, error) {
			status, body, err := outage(path)
			down = down || status != 0
			if down && path == "/internal/fleet/assignment-roster" {
				return http.StatusOK, `{"assignments":[{"uid":"u","epoch":2,"state":"quiescing"}]}`, nil
			}
			return status, body, err
		})
		writeSource(t, f.src, liveSourceFiles)
		var logged []string
		f.from.Log = func(line string) { logged = append(logged, line) }
		if _, err := f.from.exportSources(t.Context(), transferRequest{transferScope: transferScope{"mig", "alice", "pre"}}); err == nil {
			t.Fatal("accepted a source that was reassigned during the outage")
		}
		if len(logged) == 0 || logged[len(logged)-1] != "[native-sync] source-authority-changed failed" {
			t.Fatalf("logged %q", logged)
		}
	})
}

func TestPausedOwnerDoesNotWaitForThePlatform(t *testing.T) {
	export := func(scope transferScope) func(*MigrationHTTPState, context.Context) error {
		return func(m *MigrationHTTPState, ctx context.Context) error {
			_, err := m.exportSources(ctx, transferRequest{transferScope: scope})
			return err
		}
	}
	for name, read := range map[string]func(*MigrationHTTPState, context.Context) error{
		"final copy": export(transferScope{"mig", "alice", "final"}),
		"surge keys": export(transferScope{"surge-src-dst", "alice", "keys"}),
		"resume": func(m *MigrationHTTPState, ctx context.Context) error {
			_, err := m.readDelivery(ctx, transferScope{"mig", "alice", "final"}, true, nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reads := 0
				f := newSignedTransfer(t, func(path string) (int, string, error) {
					if path != "/internal/fleet/user-snapshot" {
						return 0, "", nil
					}
					reads++
					return http.StatusServiceUnavailable, "{}", nil
				})
				start := time.Now()
				if err := read(f.from, t.Context()); err == nil || reads != 1 || time.Since(start) != 0 {
					t.Fatalf("%d reads in %v: %v", reads, time.Since(start), err)
				}
			})
		})
	}
}

func TestIsolatedTargetOutlastsAPlatformRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		f := newSignedTransfer(t, func(path string) (int, string, error) {
			if reads++; reads <= 3 {
				return http.StatusServiceUnavailable, "{}", nil
			}
			return 0, "", nil
		})
		target := f.from
		target.GatewayID, target.ProcessGate = "dst", &surgeopenclaw.Gate{}
		target.Lifecycle.Isolated, target.Lifecycle.BuilderSlug = true, "alice"
		at := int64(1700000000000)
		if _, err := identity.WriteUserClaim(f.src, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "dst", OwnerUID: "u", BuilderSlug: "alice", ClaimedAt: at, OverlayAppliedAt: &at}); err != nil {
			t.Fatal(err)
		}
		claim, err := target.awaitClaim(t.Context(), transferScope{"mig", "alice", "pre"}, false)
		if err != nil || claim.preSource != "src" {
			t.Fatalf("source %q, %v", claim.preSource, err)
		}
	})
}

// Remove a file that rsync has listed but not sent: the copy of the large file
// before it has already begun.
func removeDuringCopy(t *testing.T, src, stage, rel string) <-chan error {
	t.Helper()
	large := make([]byte, 48<<20)
	_, _ = rand.NewChaCha8([32]byte{}).Read(large)
	writeSource(t, src, map[string]string{
		filepath.Join(rel, "a-large"): string(large), filepath.Join(rel, "m-removed"): "fixture", filepath.Join(rel, "z-kept"): "fixture",
	})
	removed := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			if entries, _ := os.ReadDir(filepath.Join(stage, rel)); len(entries) > 0 {
				removed <- os.Remove(filepath.Join(src, rel, "m-removed"))
				return
			}
			time.Sleep(time.Millisecond)
		}
		removed <- ctx.Err()
	}()
	return removed
}

func TestOnlyThePreCopyFinishesWhenAFileDisappearsDuringTheCopy(t *testing.T) {
	requireLinuxRsync(t)
	for _, tc := range []struct {
		mode, rel    string
		push, finish int
		arrived      map[string]bool
	}{
		{"pre", "customers/alice", 200, 200, map[string]bool{"a-large": true, "m-removed": false, "z-kept": true}},
		{"keys", "customer-keys/alice", 500, 409, map[string]bool{"a-large": false, "m-removed": false, "z-kept": false}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newSignedTransfer(t, nil)
			writeSource(t, f.src, liveSourceFiles)
			request := func(op string) map[string]any {
				return map[string]any{"migrationId": "mig", "slug": "alice", "mode": tc.mode, "rpcPhase": op}
			}
			prepare := request("prepare-rsync-import")
			prepare["transferUser"], prepare["transferKey"], prepare["sourcePodIp"] = "test", "fixture", "127.0.0.1"
			prepare["transferAttemptId"], prepare["transferAttempt"] = "first", 1
			ready := f.call(f.to, "prepare-rsync-import", prepare, 200)
			removed := removeDuringCopy(t, f.src, f.to.getReceiving("alice").stage, tc.rel)

			push := request("push-rsync-state")
			push["transferUser"], push["transferKey"] = "test", "fixture"
			push["targetHost"], push["targetPort"], push["targetCertificatePem"] = ready["host"], ready["port"], ready["certificatePem"]
			f.call(f.from, "push-rsync-state", push, tc.push)
			if err := <-removed; err != nil {
				t.Fatal(err)
			}
			finish := request("finish-rsync-import")
			finish["transferAttemptId"] = "first"
			f.call(f.to, "finish-rsync-import", finish, tc.finish)
			for name, want := range tc.arrived {
				if _, err := os.Stat(filepath.Join(f.dst, tc.rel, name)); (err == nil) != want {
					t.Errorf("%s on the target: %v", name, err)
				}
			}
		})
	}
}
