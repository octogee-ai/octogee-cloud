package sourcetransferstage

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

func sampleRequest(t *testing.T) map[string]any {
	t.Helper()
	return map[string]any{
		"resourceAdmission": map[string]any{
			"observedAt":          float64(time.Now().UnixMilli()),
			"sourceMemoryMax":     float64(8 * 1024 * 1024 * 1024),
			"sourceMemoryCurrent": float64(3 * 1024 * 1024 * 1024),
		},
		"version":                   1,
		"executionId":               "transfer-123",
		"operationId":               "op-123",
		"claimStartedAt":            123,
		"migrationId":               "migration-123",
		"uid":                       "user-123",
		"slug":                      "alice",
		"sourceGatewayId":           "shared-123",
		"sourcePodUid":              "pod-123",
		"assignmentEpoch":           4,
		"mode":                      "final",
		"includeActivationManifest": true,
		"targetHost":                "10.1.2.3",
		"targetPort":                8873,
		"targetCertificatePem":      "-----BEGIN CERTIFICATE-----\nYWJj\n-----END CERTIFICATE-----\n",
		"transferUser":              "migration",
		"transferKey":               "private-transfer-key",
	}
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func makeScratchDir(t *testing.T) string {
	t.Helper()
	scratch, err := os.MkdirTemp("/tmp", "octogee-source-transfer-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	return scratch
}

func TestParseRequestAndAdmission(t *testing.T) {
	reqBytes, _ := json.Marshal(sampleRequest(t))
	if _, err := ParseSourceTransferRequest(reqBytes, "transfer-123", "pod-123"); err != nil {
		t.Fatalf("expected valid request, got %v", err)
	}
	if _, err := ParseSourceTransferRequest(reqBytes, "other", "pod-123"); err == nil {
		t.Fatal("expected executionId mismatch")
	}
	if _, err := ParseSourceTransferRequest(reqBytes, "transfer-123", "other"); err == nil {
		t.Fatal("expected podUid mismatch")
	}
	bad := sampleRequest(t)
	bad["transferKey"] = "line\nbreak"
	badBytes, _ := json.Marshal(bad)
	if _, err := ParseSourceTransferRequest(badBytes, "transfer-123", "pod-123"); err == nil {
		t.Fatal("expected newline transferKey rejection")
	}

	root := canonicalTempDir(t)
	cust := filepath.Join(root, "customers", "alice")
	if err := os.MkdirAll(cust, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cust, "file"), []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AdmitSourceTree(root, "alice", []TransferSource{{Cwd: root, Path: filepath.Join("customers", "alice")}}); err != nil {
		t.Fatalf("AdmitSourceTree failed: %v", err)
	}
	if err := os.Symlink("/tmp", filepath.Join(cust, "link")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AdmitSourceTree(root, "alice", []TransferSource{{Cwd: root, Path: filepath.Join("customers", "alice")}}); err == nil {
		t.Fatal("expected symlink rejection")
	}
}

func TestPlanAndFinishWithActivationManifestAndCodex(t *testing.T) {
	state := canonicalTempDir(t)
	scratch := makeScratchDir(t)

	if err := os.MkdirAll(filepath.Join(state, "customers", "alice"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "customers", "alice", "file"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	codexHome := filepath.Join(state, "agents", "octogee-alice-coach", "agent", "codex-home")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "goals_1.sqlite"), []byte("sqlite-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "applied-fingerprints.json"), []byte(`{"alice":"actual-applied-fingerprint"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "secrets", "mattermost-accounts.json"), []byte(`{"alice-coach":"synthetic-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	openclawJSON := `{"agents":{"list":[{"id":"octogee-alice-coach"}]},"channels":{"mattermost":{"accounts":{"alice-coach":{"botToken":"synthetic-token"}}}},"bindings":[{"agentId":"octogee-alice-coach","match":{"channel":"mattermost","accountId":"alice-coach"}}]}`
	if err := os.WriteFile(filepath.Join(state, "openclaw.json"), []byte(openclawJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	reqBytes, _ := json.Marshal(sampleRequest(t))
	if err := os.WriteFile(filepath.Join(scratch, "request.json"), reqBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	opts := StageOptions{
		CheckPostgresAnchor: func(context.Context, string) (bool, error) { return false, nil },
		ExportCodexSnapshot: func(_ context.Context, _, target string, _ int64) (codexArtifact, error) {
			if err := os.WriteFile(target, []byte("backup-bytes"), 0o600); err != nil {
				return codexArtifact{}, err
			}
			return codexArtifact{SHA256: strings.Repeat("a", 64), Size: 12}, nil
		},
		Log: func(string) {},
	}

	if err := Prepare(context.Background(), "plan", scratch, "transfer-123", "pod-123", state, opts); err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	planRaw, err := os.ReadFile(filepath.Join(scratch, "plan.json"))
	if err != nil || string(planRaw) != `{"snapshots":[]}` {
		t.Fatalf("plan.json = %q err=%v", planRaw, err)
	}

	if err := Prepare(context.Background(), "finish", scratch, "transfer-123", "pod-123", state, opts); err != nil {
		t.Fatalf("finish failed: %v", err)
	}
	transferRaw, err := os.ReadFile(filepath.Join(scratch, "transfer.json"))
	if err != nil {
		t.Fatal(err)
	}
	var transfer struct {
		Args           []string `json:"args"`
		ConnectProgram string   `json:"connectProgram"`
	}
	if err := json.Unmarshal(transferRaw, &transfer); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(transfer.Args, " ")
	if !strings.Contains(joined, state+"/./customers/alice") {
		t.Fatalf("missing customers/alice in args: %v", transfer.Args)
	}
	if !strings.Contains(joined, scratch+"/snapshots/./agents/octogee-alice-coach/agent/codex-home/.octogee-codex-snapshots") {
		t.Fatalf("missing codex snapshot in args: %v", transfer.Args)
	}
	if strings.Contains(joined, "private-transfer-key") {
		t.Fatalf("transferKey leaked into rsync args: %v", transfer.Args)
	}
	passRaw, err := os.ReadFile(filepath.Join(scratch, "rsync.pass"))
	if err != nil || string(passRaw) != "private-transfer-key\n" {
		t.Fatalf("rsync.pass = %q err=%v", passRaw, err)
	}
	passInfo, _ := os.Stat(filepath.Join(scratch, "rsync.pass"))
	if passInfo.Mode().Perm() != 0o600 {
		t.Fatalf("rsync.pass mode = %o", passInfo.Mode().Perm())
	}
}

func TestPostgresAnchorRefusedAndCliStderr(t *testing.T) {
	state := canonicalTempDir(t)
	scratch := makeScratchDir(t)
	agentDir := filepath.Join(state, "agents", "octogee-alice-coach", "agent")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "openclaw-agent.sqlite"), []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "applied-fingerprints.json"), []byte(`{"alice":"applied"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "openclaw.json"), []byte(`{"agents":{"list":[{"id":"octogee-alice-coach"}]},"channels":{"mattermost":{"accounts":{"alice-coach":{"botToken":"tok"}}}},"bindings":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reqBytes, _ := json.Marshal(sampleRequest(t))
	if err := os.WriteFile(filepath.Join(scratch, "request.json"), reqBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	err := Prepare(context.Background(), "plan", scratch, "transfer-123", "pod-123", state, StageOptions{
		CheckPostgresAnchor: func(context.Context, string) (bool, error) { return true, nil },
	})
	if err == nil || !strings.Contains(err.Error(), "requires a live source Gateway with agents.detach") {
		t.Fatalf("expected postgres anchor refusal, got %v", err)
	}

	var stderr bytes.Buffer
	code := RunWithIO(context.Background(), []string{"plan", "/bad/scratch", "exec-1"}, func(string) string { return "" }, StageOptions{}, &stderr)
	if code != 1 || stderr.String() != "source transfer stage failed\n" {
		t.Fatalf("RunWithIO: code=%d stderr=%q", code, stderr.String())
	}
}

func TestNativeRsyncList(t *testing.T) {
	root := t.TempDir()
	for _, id := range []string{"app1", "app2"} {
		dir := filepath.Join(root, "customers", "alice", "projects", id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), deferredProjectPlaceholder("alice", id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	paths := []TransferSource{{Cwd: root, Path: "customers/alice"}, {Cwd: root, Path: "agents/octogee-alice-coach"}}
	dir, list, rules, err := NativeRsyncList(paths)
	if err != nil || dir != root || list != "customers/alice\x00agents/octogee-alice-coach\x00" || rules != "H /customers/alice/projects/app1/AGENTS.md\x00H /customers/alice/projects/app2/AGENTS.md\x00" {
		t.Fatalf("dir=%s list=%q rules=%q err=%v", dir, list, rules, err)
	}
	for _, invalid := range []TransferSource{{Cwd: root, Path: "."}, {Cwd: root, Path: "../other"}, {Cwd: root, Path: "customers/alice\x00other"}, {Cwd: root, Path: "/absolute"}, {Cwd: t.TempDir(), Path: "customers/alice"}} {
		if _, _, _, err := NativeRsyncList([]TransferSource{paths[0], invalid}); err == nil {
			t.Errorf("accepted %+v", invalid)
		}
	}
}

func TestActivationExportRefusesUnconvergedAppliedFingerprints(t *testing.T) {
	for _, fp := range []string{"", "!import-reconcile-pending", "0123456789abcdef!accounts-verify-pending"} {
		root := t.TempDir()
		if fp != "" {
			raw, _ := json.Marshal(map[string]string{"alice": fp})
			if err := os.WriteFile(filepath.Join(root, "applied-fingerprints.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := exportActivationManifestWithSecret(filepath.Join(root, "openclaw.json"), root, "alice")
		if err == nil || !strings.Contains(err.Error(), "converge it before migration") {
			t.Fatalf("%q: %v", fp, err)
		}
	}
}

func TestRsyncTransferOptionsForBasisAndLocalCopy(t *testing.T) {
	withBasis := RsyncTransferOptionsForBasis("final", true)
	if !slices.Contains(withBasis, "--delete-delay") || !slices.Contains(withBasis, "--checksum") {
		t.Fatalf("final with basis must keep --delete-delay and --checksum: %v", withBasis)
	}
	for _, opts := range [][]string{
		RsyncTransferOptionsForBasis("final", false),
		RsyncTransferOptions("final-no-basis"),
	} {
		if !slices.Contains(opts, "--delete-delay") {
			t.Fatalf("final without basis must keep --delete-delay: %v", opts)
		}
		if slices.Contains(opts, "--checksum") {
			t.Fatalf("final without basis must omit --checksum: %v", opts)
		}
	}
	local := RsyncLocalCopyOptions()
	if !slices.Contains(local, "--whole-file") {
		t.Fatalf("local copy options must include --whole-file: %v", local)
	}
	for _, forbidden := range []string{"--compress", "--compress-choice=zstd", "--checksum", "--checksum-choice=xxh128"} {
		if slices.Contains(local, forbidden) {
			t.Fatalf("local copy options must omit %s: %v", forbidden, local)
		}
	}
	for _, required := range []string{"-a", "--relative", "--ignore-missing-args", "--exclude=" + agentStoreBasename} {
		if !slices.Contains(local, required) {
			t.Fatalf("local copy options missing %s: %v", required, local)
		}
	}
}

func TestDefaultAnchorCheckAndCodexExportWithoutNode(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	state := canonicalTempDir(t)
	scratch := makeScratchDir(t)

	if err := os.MkdirAll(filepath.Join(state, "customers", "alice"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "customers", "alice", "file"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	codexHome := filepath.Join(state, "agents", "octogee-alice-coach", "agent", "codex-home")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	walCodex := filepath.Join(codexHome, "goals_1.sqlite")
	cmd := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", walCodex,
		`PRAGMA journal_mode = WAL;
CREATE TABLE data (i INTEGER);
INSERT INTO data VALUES (42);`,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed codex sqlite: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "corrupt.sqlite"), []byte("not-a-sqlite-db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "applied-fingerprints.json"), []byte(`{"alice":"0123456789abcdef"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "secrets", "mattermost-accounts.json"), []byte(`{"alice-coach":"synthetic-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	openclawJSON := `{"agents":{"list":[{"id":"octogee-alice-coach"}]},"channels":{"mattermost":{"accounts":{"alice-coach":{"botToken":"synthetic-token"}}}},"bindings":[{"agentId":"octogee-alice-coach","match":{"channel":"mattermost","accountId":"alice-coach"}}]}`
	if err := os.WriteFile(filepath.Join(state, "openclaw.json"), []byte(openclawJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	reqBytes, _ := json.Marshal(sampleRequest(t))
	if err := os.WriteFile(filepath.Join(scratch, "request.json"), reqBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	var logs []string
	opts := StageOptions{
		Log: func(line string) { logs = append(logs, line) },
	}
	if err := Prepare(context.Background(), "plan", scratch, "transfer-123", "pod-123", state, opts); err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	if err := Prepare(context.Background(), "finish", scratch, "transfer-123", "pod-123", state, opts); err != nil {
		t.Fatalf("finish failed: %v", err)
	}
	joinedLogs := strings.Join(logs, "\n")
	if !strings.Contains(joinedLogs, "preserved optional database agents/octogee-alice-coach/agent/codex-home/goals_1.sqlite") {
		t.Fatalf("expected goals_1.sqlite preserved, logs:\n%s", joinedLogs)
	}
	if !strings.Contains(joinedLogs, "omitted optional database agents/octogee-alice-coach/agent/codex-home/corrupt.sqlite") {
		t.Fatalf("expected corrupt.sqlite omitted, logs:\n%s", joinedLogs)
	}

	landing := canonicalTempDir(t)
	handoff := PostgresHandoff{
		Slug:    "alice",
		Anchors: []fleetbroker.AgentAnchor{{AgentID: "octogee-alice-coach", StoreID: "11111111-1111-4111-8111-111111111111", Schema: "octogee_agent_1"}},
		Current: func(ctx context.Context) error { return ctx.Err() },
		Ops:     runtimerestore.NodeAnchorOps{},
	}
	if err := handoff.PreparePortableCodex(context.Background(), filepath.Join(scratch, "snapshots"), landing, nil); err != nil {
		t.Fatalf("PreparePortableCodex failed: %v", err)
	}
	landedDB := filepath.Join(landing, "agents", "octogee-alice-coach", "agent", "codex-home", "goals_1.sqlite")
	verifyCmd := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-noheader", "-init", "/dev/null", landedDB, "SELECT i FROM data;")
	if out, err := verifyCmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "42" {
		t.Fatalf("landed codex query got %q err=%v", out, err)
	}

	// Verify defaultCheckPostgresAnchor refuses an anchored store without node.
	agentStore := filepath.Join(state, "agents", "octogee-alice-coach", "agent", "openclaw-agent.sqlite")
	anchorCmd := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", agentStore,
		`PRAGMA journal_mode = WAL;
CREATE TABLE openclaw_engine_anchor (store_id TEXT NOT NULL, engine TEXT NOT NULL, schema TEXT NOT NULL);
INSERT INTO openclaw_engine_anchor VALUES ('11111111-1111-4111-8111-111111111111', 'postgres', 'octogee_agent_1');`,
	)
	if out, err := anchorCmd.CombinedOutput(); err != nil {
		t.Fatalf("seed anchor sqlite: %v %s", err, out)
	}
	if err := os.WriteFile(agentStore+"-journal", []byte("nonempty"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(agentStore + "-journal")
	err := Prepare(context.Background(), "plan", scratch, "transfer-123", "pod-123", state, StageOptions{})
	if err == nil || !strings.Contains(err.Error(), "requires a live source Gateway with agents.detach") {
		t.Fatalf("expected postgres anchor refusal without node, got %v", err)
	}
}

type markerExpiredContext struct {
	context.Context
	marker string
}

func (c markerExpiredContext) Done() <-chan struct{} { return nil }

func (c markerExpiredContext) Err() error {
	if _, err := os.Stat(c.marker); err == nil {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

func TestCodexSnapshotExportHonorsContextCancellationDuringHashing(t *testing.T) {
	dir := canonicalTempDir(t)
	source := filepath.Join(dir, "goals_1.sqlite")
	cmd := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", source,
		"CREATE TABLE data (blob BLOB); INSERT INTO data VALUES (randomblob(262144));",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed codex sqlite: %v %s", err, out)
	}

	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "quick-check-done")
	shimPath := filepath.Join(binDir, "sqlite3")
	shim := "#!/bin/sh\n" +
		"sql=$(cat)\n" +
		"printf '%s\\n' \"$sql\" | /usr/bin/sqlite3 \"$@\"\n" +
		"status=$?\n" +
		"case \"$sql\" in\n" +
		"  *\"quick_check\"*)\n" +
		"    touch \"" + marker + "\"\n" +
		"    ;;\n" +
		"esac\n" +
		"exit $status\n"
	if err := os.WriteFile(shimPath, []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":/usr/bin:/bin")

	ctx := markerExpiredContext{Context: context.Background(), marker: marker}
	_, err := defaultExportCodexSnapshot(ctx, source, "", codexMaxBytes)
	if err == nil || !strings.Contains(err.Error(), "optional database time budget exhausted") {
		t.Fatalf("expected exhausted time budget error after cancellation, got %v", err)
	}
}
