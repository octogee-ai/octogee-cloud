package provisioner

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

func TestRsyncAttemptFence(t *testing.T) {
	m := &MigrationHTTPState{}
	p := transferRequest{transferScope: transferScope{"mig", "alice", "pre"}, body: map[string]any{}}
	for _, tc := range []struct {
		id     string
		seq    float64
		status int
	}{
		{"id", 0, 400}, {"id", 1.5, 400}, {"id", 1, 0}, {"id", 2, 409}, {"next", 1, 409}, {"", 2, 409}, {"next", 2, 0},
	} {
		p.attemptID = tc.id
		p.body["transferAttempt"] = tc.seq
		if got := m.admitAttempt(p); got != tc.status {
			t.Fatalf("attempt %v got %d", tc, got)
		}
	}
	if addr, err := transferBind(nil, ""); err != nil || addr.Port() != 30873 {
		t.Fatalf("port: %v %v", addr, err)
	}
}

func TestRsyncStagingScope(t *testing.T) {
	for rel, ok := range map[string]bool{"customers/alice/note": true, "customers/bob/note": false, "customer-keys/alice/key": false, "agents/octogee-bob-coach/note": false, "customers/alice/openclaw-agent.sqlite": false, "customers/alice/link": false} {
		s := &rsyncImportSession{transferScope: transferScope{"m", "alice", "pre"}, stage: t.TempDir()}
		stage := filepath.Join(s.stage, rel)
		if err := os.MkdirAll(filepath.Dir(stage), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(s.stage, "customers", "alice"), 0700); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(rel, "link") {
			if err := os.Symlink("other", stage); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(stage, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := checkedImportRoots(s); (err == nil) != ok {
			t.Errorf("%s: %v", rel, err)
		}
	}
}

func requireLinuxRsync(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux rsync 3 and openssl")
	}
	if _, err := os.Stat(rsyncBin); err != nil {
		t.Skip("requires rsync")
	}
}

type signedTransfer struct {
	from, to *MigrationHTTPState
	src, dst string
	call     func(*MigrationHTTPState, string, map[string]any, int) map[string]any
}

type platformAnswers func(path string) (status int, body string, err error)

func (answer platformAnswers) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_ = r.Body.Close()
	}
	status, body, err := answer(r.URL.Path)
	if errors.Is(err, context.DeadlineExceeded) {
		<-r.Context().Done()
	}
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// override may replace a platform answer: status zero keeps the usual one, and
// context.DeadlineExceeded leaves the request without an answer.
func newSignedTransfer(t *testing.T, override platformAnswers) signedTransfer {
	t.Helper()
	answers := map[string]string{
		"/internal/fleet/user-snapshot":      `{"user":{"uid":"u","slug":"alice","gatewayId":"src","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"test"}}`,
		"/internal/fleet/uid-for-slug":       `{"uid":"u"}`,
		"/internal/fleet/assignment-roster":  `{"assignments":[{"uid":"u","epoch":1,"state":"quiescing"}]}`,
		"/internal/fleet/agent-anchors/read": `{"anchors":[{"agentId":"octogee-alice-coach","storeId":"11111111-aaaa-bbbb-cccc-dddddddddddd","schema":"test"}]}`,
	}
	platform := &http.Client{Transport: platformAnswers(func(path string) (int, string, error) {
		if override != nil {
			if status, body, err := override(path); status != 0 || err != nil {
				return status, body, err
			}
		}
		if body, ok := answers[path]; ok {
			return http.StatusOK, body, nil
		}
		return http.StatusNotFound, "{}", nil
	})}
	fixture := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(fixture, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	reserve, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(reserve.Addr().(*net.TCPAddr).Port)
	_ = reserve.Close()
	env := func(k string) string {
		switch k {
		case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
			return fixture
		case "FLEET_BROKER_URL", "OCTOGEE_API_URL":
			return "http://platform.test"
		case "POD_UID":
			return "pod"
		case "MIGRATION_RSYNC_PORT":
			return port
		}
		return ""
	}
	pub, key := testEd25519Pair(t)
	state := func(id string, life *LifecycleService) *MigrationHTTPState {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return &MigrationHTTPState{GatewayID: id, OpenClawDir: dir, PublicKey: pub, LookupEnv: env, Runtime: NewRuntimeTracker(), Lifecycle: life, ReadImportPermit: func(context.Context, string) (string, error) { return "permitted", nil }}
	}
	from := state("src", &LifecycleService{Broker: NewProvisionerBroker("src", "r", env, platform)})
	to := state("dst", &LifecycleService{})
	t.Cleanup(to.closeAllReceiving)
	return signedTransfer{from, to, from.OpenClawDir, to.OpenClawDir, signedTransferCall(t, key)}
}

func TestNativeRsyncSigned(t *testing.T) {
	requireLinuxRsync(t)
	f := newSignedTransfer(t, nil)
	from, to, src, dst, call := f.from, f.to, f.src, f.dst, f.call
	for _, rel := range []string{"customers/alice/data", "customers/alice/workspace/.mounted", "customers/alice/.system/.mounted", "agents/octogee-alice-coach/openclaw-agent.sqlite", "customer-keys/alice/fixture", "customers/bob/other"} {
		p := filepath.Join(src, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const prepare = "prepare-rsync-import"
	const finish = "finish-rsync-import"
	const abort = "abort-rsync-import"
	const push = "push-rsync-state"
	for _, mode := range []string{"pre", "keys"} {
		request := func(op, id string) map[string]any {
			b := map[string]any{"migrationId": "mig", "slug": "alice", "mode": mode, "rpcPhase": op}
			if op != push {
				b["transferAttemptId"] = id
			}
			if op == prepare || op == push {
				b["transferUser"] = "test"
				b["transferKey"] = "fixture"
			}
			if op == prepare {
				b["sourcePodIp"] = "127.0.0.1"
				b["transferAttempt"] = map[string]int{"old": 1, "current": 2}[id]
			}
			return b
		}
		old := call(to, prepare, request(prepare, "old"), 200)
		call(to, prepare, request(prepare, "old"), 409)
		if mode == "pre" {
			interruptTransfer(t, to.getReceiving("alice").listener)
			call(to, finish, request(finish, "old"), 409)
			if to.getReceiving("alice") != nil || dirExists(filepath.Join(dst, "customers")) {
				t.Fatal("partial transfer survived an interruption")
			}
		}
		result := call(to, prepare, request(prepare, "current"), 200)
		if result["certificatePem"] == old["certificatePem"] {
			t.Fatal("attempt reused certificate")
		}
		call(to, abort, request(abort, "old"), 409)
		call(to, finish, request(finish, "old"), 409)
		send := request(push, "")
		send["targetHost"], send["targetPort"], send["targetCertificatePem"] = result["host"], result["port"], result["certificatePem"]
		call(from, push, send, 200)
		call(to, finish, request(finish, "current"), 200)
		call(to, finish, request(finish, "current"), 404)
		rel := "customers/alice/data"
		if mode == "keys" {
			rel = "customer-keys/alice/fixture"
		} else if dirExists(filepath.Join(dst, "customer-keys")) {
			t.Fatal("key files sent with pre-copy")
		}
		if raw, err := os.ReadFile(filepath.Join(dst, rel)); err != nil || string(raw) != "fixture" {
			t.Fatalf("%s: %s %v", mode, raw, err)
		}
	}
	for _, rel := range []string{"agents", "customers/bob", "customers/alice/.system/.mounted"} {
		if _, err := os.Lstat(filepath.Join(dst, rel)); !os.IsNotExist(err) {
			t.Fatalf("published %s during pre-copy", rel)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dst, "customers/alice/workspace/.mounted")); err != nil || string(data) != "fixture" {
		t.Fatal("lost a user workspace file", err)
	}
	if !IsMigratingInPinned(filepath.Join(dst, "customers"), "alice", 60000, time.Now().UnixMilli()) {
		t.Fatal("pre-copy is not pinned")
	}
	call(to, finish, map[string]any{"migrationId": "mig", "slug": "alice", "mode": "final", "rpcPhase": finish}, 409)
	call(to, "activate-import", map[string]any{"migrationId": "mig", "slug": "alice"}, 409)
	if len(to.Runtime.MountedUsers()) > 0 || HasMountedMarker(filepath.Join(dst, "customers"), "alice") {
		t.Fatal("unproven activation")
	}
}
func TestRsyncTargetClaimBinding(t *testing.T) {
	ctx := t.Context()
	var changed, changedOwner atomic.Bool
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "bad", 400)
			return
		}
		if r.URL.Path != "/internal/fleet/agent-anchors/read" || body["gatewayId"] != "dst" || body["revisionId"] != "dst" ||
			body["uid"] != nil || body["slug"] != "alice" || body["migrationId"] != "mig-test" {
			t.Error("unexpected target request", body)
			http.Error(w, "bad", 400)
			return
		}
		owner := "abcdefghijklmnopqrstuvwxyz"
		if changedOwner.Load() {
			owner = "zyxwvutsrqponmlkjihgfedcba"
		}
		started := 12345
		if changed.Load() {
			started++
		}
		fmt.Fprintf(w, `{"assignment":{"uid":"u1","state":"quiescing","epoch":0},"migration":{"migrationId":"mig-test","sourceGatewayId":"src","sourceEpoch":0,"claimStartedAt":%d},"mattermostUserId":%q,"sharedToShared":true,"anchors":[{"agentId":"octogee-alice-coach","storeId":"11111111-aaaa-bbbb-cccc-dddddddddddd","schema":"coach"}]}`, started, owner)
	}))
	defer broker.Close()
	fixture := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(fixture, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	env := func(key string) string {
		switch key {
		case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
			return fixture
		case "FLEET_BROKER_URL", "OCTOGEE_API_URL":
			return broker.URL
		case "POD_UID":
			return "pod1"
		}
		return ""
	}
	m := &MigrationHTTPState{GatewayID: "dst", LookupEnv: env, Lifecycle: &LifecycleService{Broker: NewProvisionerBroker("dst", "dst", env, broker.Client())}}
	scope := transferScope{"mig-test", "alice", "final"}
	claim, err := m.transferClaim(ctx, scope, false)
	handoff, workspace := m.handoff(scope, claim, t.TempDir())
	if err != nil || workspace.Custody.UID != "u1" || workspace.Custody.Epoch != nil || len(handoff.Anchors) != 1 || len(workspace.Agents) != 1 {
		t.Fatal(err, workspace)
	}
	if err := handoff.Current(ctx); err != nil {
		t.Fatal(err)
	}
	if claim.roster.MattermostUserID != "abcdefghijklmnopqrstuvwxyz" {
		t.Fatal("broker omitted the target owner")
	}
	old := claim
	old.roster.MattermostUserID = ""
	if rosterDigest(old) != rosterDigest(claim) {
		t.Fatal("owner metadata invalidated a pre-upgrade publication")
	}
	changedOwner.Store(true)
	if handoff.Current(ctx) == nil || workspace.Current(ctx) == nil {
		t.Fatal("accepted changed Mattermost owner")
	}
	changedOwner.Store(false)
	changed.Store(true)
	if handoff.Current(ctx) == nil || workspace.Current(ctx) == nil {
		t.Fatal("accepted a replaced migration claim")
	}
}

func signedTransferCall(t *testing.T, key ed25519.PrivateKey) func(*MigrationHTTPState, string, map[string]any, int) map[string]any {
	return func(m *MigrationHTTPState, op string, body map[string]any, status int) map[string]any {
		t.Helper()
		raw, path, signature := signedTransferRequest(t, key, m.GatewayID, op, body)
		r := httptest.NewRequest("POST", path, strings.NewReader(raw))
		r.Header.Set(SignatureHeader, signature)
		w := httptest.NewRecorder()
		NewHTTPHandler(ServerOptions{GatewayID: m.GatewayID, Migration: m}).ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: got %d want %d: %s", op, w.Code, status, w.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
}

func signedTransferRequest(t *testing.T, key ed25519.PrivateKey, id, op string, body map[string]any) (string, string, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	path := "/" + op + "/" + id
	return string(raw), path, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: "POST", Path: path, JobID: GatewayScopedJobID(body["migrationId"].(string), id), RawBody: string(raw)}, time.Now().UnixMilli())
}

func TestCopySharedSourceArgsUsesWholeFileWithoutCompression(t *testing.T) {
	args := copySharedSourceArgs("/tmp/rules", "/tmp/stage")
	for _, required := range []string{
		"--whole-file", "--no-owner", "--no-group", "--no-devices", "--no-specials", "--no-links",
		"--exclude=.octogee-snapshot", "--exclude=.octogee-codex-snapshots", "--exclude=/*/*/.system/.mounted",
		"--exclude=/*/*/.system/.migrating-in", "--exclude=/*/*/.mounted", "--exclude=/*/*/.migrating-in.json",
		"--recursive", "--from0", "--files-from=-", "--filter=merge /tmp/rules",
	} {
		if !slices.Contains(args, required) {
			t.Fatalf("missing required flag %q in %v", required, args)
		}
	}
	for _, forbidden := range []string{"--compress", "--compress-choice=zstd", "--checksum", "--inplace"} {
		if slices.Contains(args, forbidden) {
			t.Fatalf("unexpected flag %q in %v", forbidden, args)
		}
	}
}

func TestFinalStageReusesVerifiedPreCopyHardlinksAndPreservesSourceOnMutation(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(base, rel, body string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(root, "customers/alice/unchanged.bin", strings.Repeat("u", 4096), 0600)
	write(root, "customers/alice/modified.txt", "before", 0600)
	write(root, "customers/alice/chmod-only.sh", "#!/bin/sh\necho hi\n", 0600)
	write(root, "customers/alice/deleted.txt", "gone", 0600)
	write(root, "git-metadata/alice/HEAD", "ref: refs/heads/main\n", 0600)
	if err := WriteMigratingInPin(filepath.Join(root, "customers"), "alice", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	m := &MigrationHTTPState{
		GatewayID:   "dst",
		OpenClawDir: root,
		LookupEnv: func(k string) string {
			if k == "POD_UID" {
				return "pod-1"
			}
			return ""
		},
	}
	preScope := transferScope{"mig-1", "alice", "pre"}
	proof, err := m.preCopyReceipt(ctx, root, preScope)
	if err != nil {
		t.Fatal(err)
	}
	preFile, err := publicationFile(root, "alice", "pre.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeReceipt(preFile, proof); err != nil {
		t.Fatal(err)
	}

	if m.seedFinalStage(transferScope{"mig-other", "alice", "final"}, t.TempDir()) {
		t.Fatal("seeded final stage from mismatched migration receipt")
	}

	stage, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !m.seedFinalStage(transferScope{"mig-1", "alice", "final"}, stage) {
		t.Fatal("expected verified pre-copy to seed final stage")
	}

	if _, err := os.Lstat(filepath.Join(stage, "customers/alice", MigratingInPinFile)); !os.IsNotExist(err) {
		t.Fatalf("runtime marker leaked into seeded final stage: %v", err)
	}
	for _, rel := range []string{"customers/alice/unchanged.bin", "customers/alice/modified.txt", "customers/alice/chmod-only.sh", "git-metadata/alice/HEAD"} {
		srcInfo, err := os.Lstat(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		dstInfo, err := os.Lstat(filepath.Join(stage, rel))
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(srcInfo, dstInfo) {
			t.Fatalf("%s shared inode with pre-copy tree (must preserve Nlink == 1)", rel)
		}
		if stat, ok := dstInfo.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
			t.Fatalf("%s nlink = %v, want 1", rel, stat)
		}
		if dstInfo.Size() != srcInfo.Size() || dstInfo.Mode().Perm() != srcInfo.Mode().Perm() {
			t.Fatalf("%s metadata mismatch after seeding", rel)
		}
	}
	if _, _, err := sourcetransferstage.AdmitSourceTree(stage, "alice", []sourcetransferstage.TransferSource{
		{Cwd: stage, Path: filepath.Join("customers", "alice")},
		{Cwd: stage, Path: filepath.Join("git-metadata", "alice")},
	}); err != nil {
		t.Fatalf("AdmitSourceTree rejected seeded final stage: %v", err)
	}

	seededUnchanged, err := os.Lstat(filepath.Join(stage, "customers/alice/unchanged.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rsyncBin); err == nil {
		srcTree, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		write(srcTree, "customers/alice/unchanged.bin", strings.Repeat("u", 4096), 0600)
		if info, err := os.Lstat(filepath.Join(root, "customers/alice/unchanged.bin")); err == nil {
			_ = os.Chtimes(filepath.Join(srcTree, "customers/alice/unchanged.bin"), info.ModTime(), info.ModTime())
		}
		write(srcTree, "customers/alice/modified.txt", "after-final-update", 0600)
		write(srcTree, "customers/alice/chmod-only.sh", "#!/bin/sh\necho hi\n", 0755)
		write(srcTree, "git-metadata/alice/HEAD", "ref: refs/heads/main\n", 0600)
		if info, err := os.Lstat(filepath.Join(root, "git-metadata/alice/HEAD")); err == nil {
			_ = os.Chtimes(filepath.Join(srcTree, "git-metadata/alice/HEAD"), info.ModTime(), info.ModTime())
		}
		cmd := rsyncCommand(ctx, "-a", "--relative", "--delete-delay", "--checksum", "--", "./customers/alice", "./git-metadata/alice", stage+"/")
		cmd.Dir = srcTree
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("rsync final delta failed: %v: %s", err, out)
		}
		if err := os.Chmod(filepath.Join(stage, "customers/alice/chmod-only.sh"), 0755); err != nil {
			t.Fatal(err)
		}
	} else {
		tmpMod := filepath.Join(stage, "customers/alice/.modified.tmp")
		if err := os.WriteFile(tmpMod, []byte("after-final-update"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmpMod, filepath.Join(stage, "customers/alice/modified.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(stage, "customers/alice/deleted.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(stage, "customers/alice/chmod-only.sh"), 0755); err != nil {
			t.Fatal(err)
		}
	}

	dstUnchanged, err := os.Lstat(filepath.Join(stage, "customers/alice/unchanged.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(seededUnchanged, dstUnchanged) {
		t.Fatal("unchanged file was rewritten instead of reused from seeded basis during mode=final delta")
	}
	if got, err := os.ReadFile(filepath.Join(stage, "customers/alice/modified.txt")); err != nil || string(got) != "after-final-update" {
		t.Fatalf("final modified file = %q %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "customers/alice/modified.txt")); err != nil || string(got) != "before" {
		t.Fatalf("pre-copy modified file mutated = %q %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(stage, "customers/alice/deleted.txt")); !os.IsNotExist(err) {
		t.Fatalf("deleted file survived in final stage: %v", err)
	}
	if dstChmod, err := os.Lstat(filepath.Join(stage, "customers/alice/chmod-only.sh")); err != nil || dstChmod.Mode().Perm() != 0755 {
		t.Fatalf("final chmod-only file mode = %v %v", dstChmod, err)
	}
	if srcChmod, err := os.Lstat(filepath.Join(root, "customers/alice/chmod-only.sh")); err != nil || srcChmod.Mode().Perm() != 0600 {
		t.Fatalf("pre-copy chmod-only file mode mutated = %v %v", srcChmod, err)
	}
	afterProof, err := m.preCopyReceipt(ctx, root, preScope)
	if err != nil || afterProof != proof {
		t.Fatalf("pre-copy receipt drifted after final delta: got %+v want %+v err=%v", afterProof, proof, err)
	}

	if err := os.Symlink("/etc/passwd", filepath.Join(root, "customers/alice/evil-link")); err != nil {
		t.Fatal(err)
	}
	if m.seedFinalStage(transferScope{"mig-1", "alice", "final"}, t.TempDir()) {
		t.Fatal("seeded final stage despite symlink in pre-copy tree")
	}
	if err := os.Remove(filepath.Join(root, "customers/alice/evil-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(preFile); err != nil {
		t.Fatal(err)
	}
	if err := clearMigratingInPin(filepath.Join(root, "customers"), "alice"); err != nil {
		t.Fatal(err)
	}
	retained, err := checkoutTrees(ctx, root, root, "alice")
	if err != nil {
		t.Fatal(err)
	}
	incomingFile, err := publicationFile(root, "alice", "incoming.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeReceipt(incomingFile, incomingReceipt{
		Migration: "mig-retained",
		Gateway:   "dst",
		Pod:       "pod-1",
		Slug:      "alice",
		Retained:  &retained,
	}); err != nil {
		t.Fatal(err)
	}
	retainedStage, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !m.seedFinalStage(transferScope{"mig-retained", "alice", "final"}, retainedStage) {
		t.Fatal("expected verified retained checkout to seed final stage")
	}
	srcInfo, err := os.Lstat(filepath.Join(root, "customers/alice/unchanged.bin"))
	if err != nil {
		t.Fatal(err)
	}
	dstInfo, err := os.Lstat(filepath.Join(retainedStage, "customers/alice/unchanged.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(srcInfo, dstInfo) || dstInfo.Size() != srcInfo.Size() {
		t.Fatal("retained checkout file did not preserve Nlink == 1 copy in final stage")
	}
}
