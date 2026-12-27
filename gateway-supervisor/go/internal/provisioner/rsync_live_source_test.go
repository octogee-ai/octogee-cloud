package provisioner

import (
	"context"
	"errors"
	"io/fs"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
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
	"customers/alice/data":                             "fixture",
	"git-metadata/alice/workspace.git/HEAD":            "ref: refs/heads/main\n",
	"agents/octogee-alice-coach/openclaw-agent.sqlite": "fixture",
}

// A working agent and its git process create and remove files all the time.
func keepWorking(t *testing.T, dir string) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			for i := range 40 {
				_ = os.WriteFile(filepath.Join(dir, "index-"+strconv.Itoa(i)+".lock"), nil, 0600)
				_ = os.MkdirAll(filepath.Join(dir, "incoming-"+strconv.Itoa(i), "pack"), 0700)
			}
			for i := range 40 {
				_ = os.Remove(filepath.Join(dir, "index-"+strconv.Itoa(i)+".lock"))
				_ = os.RemoveAll(filepath.Join(dir, "incoming-"+strconv.Itoa(i)))
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
}

func TestPreCopyAdmitsASourceThatIsStillInUse(t *testing.T) {
	f := newSignedTransfer(t, nil)
	writeSource(t, f.src, liveSourceFiles)
	keepWorking(t, filepath.Join(f.src, "git-metadata/alice/workspace.git"))
	pre := transferRequest{transferScope: transferScope{"mig", "alice", "pre"}}
	for i := range 200 {
		if sources, err := f.from.exportSources(t.Context(), pre); err != nil || len(sources) != 3 {
			t.Fatalf("read %d of a source in use: %d sources, %v", i, len(sources), err)
		}
	}

	final := transferScope{"mig", "alice", "final"}
	claim, err := f.from.transferClaim(t.Context(), pre.transferScope, true)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; {
		if _, err := f.from.transferPaths(final, claim); errors.Is(err, fs.ErrNotExist) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the final copy accepted a source that kept changing")
		}
	}
}

func TestSourceRefusalNamesTheFailedCheck(t *testing.T) {
	const (
		snapshot = "/internal/fleet/user-snapshot"
		anchors  = "/internal/fleet/agent-anchors/read"
	)
	type spoil func(t *testing.T, src string)
	keep := func(*testing.T, string) {}
	for _, tc := range []struct {
		code   string
		spoil  spoil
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
		{code: "source-authority-refused", spoil: keep, path: snapshot, read: 1, status: 200, body: `{"user":{"uid":"u","slug":"alice","gatewayId":"other","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"test"}}`},
		{code: "source-authority-refused", spoil: keep, path: anchors, read: 1, status: 409, body: `{"error":"agent_anchor_conflict"}`},
		{code: "source-authority-unavailable", spoil: keep, path: snapshot, read: 1, status: 503, body: `{"error":"store_unavailable"}`},
		{code: "source-authority-unavailable", spoil: keep, path: anchors, read: 2, status: 503, body: `{"error":"store_unavailable"}`},
		{code: "source-authority-changed", spoil: keep, path: anchors, read: 2, status: 200, body: `{"anchors":[{"agentId":"octogee-alice-coach","storeId":"22222222-aaaa-bbbb-cccc-dddddddddddd","schema":"test"}]}`},
	} {
		t.Run(tc.code+"-"+strconv.Itoa(tc.status), func(t *testing.T) {
			var reads atomic.Int64
			f := newSignedTransfer(t, func(path string) (int, string) {
				if path != tc.path || reads.Add(1) != tc.read {
					return 0, ""
				}
				return tc.status, tc.body
			})
			writeSource(t, f.src, liveSourceFiles)
			tc.spoil(t, f.src)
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

// Remove a file that rsync has listed but not sent: the copy of the large file
// before it has already begun.
func removeDuringCopy(t *testing.T, src, stage string) <-chan error {
	t.Helper()
	large := make([]byte, 96<<20)
	_, _ = rand.NewChaCha8([32]byte{}).Read(large)
	writeSource(t, src, map[string]string{
		"customers/alice/a-large": string(large), "customers/alice/m-removed": "fixture", "customers/alice/z-kept": "fixture",
	})
	removed := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			if entries, _ := os.ReadDir(filepath.Join(stage, "customers/alice")); len(entries) > 0 {
				removed <- os.Remove(filepath.Join(src, "customers/alice/m-removed"))
				return
			}
			time.Sleep(time.Millisecond)
		}
		removed <- ctx.Err()
	}()
	return removed
}

func TestPreCopyFinishesWhenAFileDisappearsDuringTheCopy(t *testing.T) {
	requireLinuxRsync(t)
	f := newSignedTransfer(t, nil)
	writeSource(t, f.src, liveSourceFiles)
	request := func(op string) map[string]any {
		return map[string]any{"migrationId": "mig", "slug": "alice", "mode": "pre", "rpcPhase": op}
	}
	prepare := request("prepare-rsync-import")
	prepare["transferUser"], prepare["transferKey"], prepare["sourcePodIp"] = "test", "fixture", "127.0.0.1"
	prepare["transferAttemptId"], prepare["transferAttempt"] = "first", 1
	ready := f.call(f.to, "prepare-rsync-import", prepare, 200)
	removed := removeDuringCopy(t, f.src, f.to.getReceiving("alice").stage)

	push := request("push-rsync-state")
	push["transferUser"], push["transferKey"] = "test", "fixture"
	push["targetHost"], push["targetPort"], push["targetCertificatePem"] = ready["host"], ready["port"], ready["certificatePem"]
	f.call(f.from, "push-rsync-state", push, 200)
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	finish := request("finish-rsync-import")
	finish["transferAttemptId"] = "first"
	f.call(f.to, "finish-rsync-import", finish, 200)

	for rel, want := range map[string]bool{"a-large": true, "m-removed": false, "z-kept": true} {
		if _, err := os.Stat(filepath.Join(f.dst, "customers/alice", rel)); (err == nil) != want {
			t.Errorf("%s on the target: %v", rel, err)
		}
	}
}

func TestFinalCopyFailsWhenAFileDisappearsDuringTheCopy(t *testing.T) {
	requireLinuxRsync(t)
	src, stage := t.TempDir(), t.TempDir()
	bind := netip.MustParseAddrPort("127.0.0.1:0")
	credentials := transferCredentials{"test", "fixture"}
	receiver, err := openTransfer(t.TempDir(), stage, bind, bind.Addr(), credentials)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.stop()
	removed := removeDuringCopy(t, src, stage)
	target := transferDestination{bind.Addr().String(), int(receiver.addr.Port()), receiver.cert, credentials}
	err = target.push(t.Context(), "final", []sourcetransferstage.TransferSource{{Cwd: src, Path: "customers/alice"}})
	if err == nil {
		t.Fatal("the final copy accepted a missing file")
	}
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
}
