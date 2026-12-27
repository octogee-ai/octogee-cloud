package surgeopenclaw

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

func TestPodBelongsToGateway(t *testing.T) {
	gw := "jane-s-1a2b3c4d"
	if !podBelongsToGateway(gw, "octogee-gateway-"+gw+"-7f9c5d8b6-new01") {
		t.Fatal("expected valid pod name to match gateway")
	}
	for _, bad := range []string{
		"",
		"octogee-gateway-other-7f9c5d8b6-x1",
		"octogee-gateway-" + gw + "-",
		"octogee-gateway-" + gw + "-bad_pod",
	} {
		if podBelongsToGateway(gw, bad) {
			t.Fatalf("expected pod name %q not to match gateway", bad)
		}
	}
}

func TestWaitForGatewayOwnerRelease(t *testing.T) {
	gw := "jane-s-1a2b3c4d"
	thisPod := "octogee-gateway-" + gw + "-7f9c5d8b6-new01"
	prevPod := "octogee-gateway-" + gw + "-7f9c5d8b6-old01"
	anchor := runtimerestore.PostgresAnchor{StoreID: "92c817cc-770f-466d-b4a6-4e9b02998363", Schema: "octogee_state_92c817cc770f466d"}

	noopSleep := func(context.Context, time.Duration) error { return nil }

	err := waitForGatewayOwnerRelease(context.Background(), anchor, gw, thisPod, nil,
		func(context.Context, runtimerestore.PostgresAnchor, string) ([]map[string]any, error) {
			return nil, nil
		},
		time.Now, noopSleep)
	if err != nil {
		t.Fatalf("absent lease returned %v", err)
	}

	err = waitForGatewayOwnerRelease(context.Background(), anchor, gw, thisPod, nil,
		func(context.Context, runtimerestore.PostgresAnchor, string) ([]map[string]any, error) {
			return []map[string]any{{"payload_json": `{"owner":{"host":"` + thisPod + `"}}`}}, nil
		},
		time.Now, noopSleep)
	if err != nil {
		t.Fatalf("own lease returned %v", err)
	}

	err = waitForGatewayOwnerRelease(context.Background(), anchor, gw, thisPod, nil,
		func(context.Context, runtimerestore.PostgresAnchor, string) ([]map[string]any, error) {
			return []map[string]any{{"payload_json": `{"owner":{"host":"octogee-gateway-other-7f9c5d8b6-x1"}}`}}, nil
		},
		time.Now, noopSleep)
	if err == nil || !strings.Contains(err.Error(), "not a pod of gateway") {
		t.Fatalf("foreign pod error = %v", err)
	}

	nowT := time.UnixMilli(1_000_000)
	polls := 0
	var logs []string
	err = waitForGatewayOwnerRelease(context.Background(), anchor, gw, thisPod, func(m string) { logs = append(logs, m) },
		func(context.Context, runtimerestore.PostgresAnchor, string) ([]map[string]any, error) {
			polls++
			if polls == 1 {
				return []map[string]any{{"payload_json": `{"owner":{"host":"` + prevPod + `"}}`}}, nil
			}
			return nil, nil
		},
		func() time.Time { return nowT },
		func(_ context.Context, d time.Duration) error {
			nowT = nowT.Add(d)
			return nil
		})
	if err != nil || len(logs) != 1 {
		t.Fatalf("release wait failed: err=%v logs=%v", err, logs)
	}

	nowT = time.UnixMilli(1_000_000)
	err = waitForGatewayOwnerRelease(context.Background(), anchor, gw, thisPod, nil,
		func(context.Context, runtimerestore.PostgresAnchor, string) ([]map[string]any, error) {
			return []map[string]any{{"payload_json": `{"owner":{"host":"` + prevPod + `"}}`}}, nil
		},
		func() time.Time { return nowT },
		func(_ context.Context, d time.Duration) error {
			nowT = nowT.Add(d)
			return nil
		})
	if err == nil || !strings.Contains(err.Error(), "openclaw gateway recover-lock --json") {
		t.Fatalf("timeout error = %v", err)
	}

	errBoom := errors.New("db down")
	err = waitForGatewayOwnerRelease(context.Background(), anchor, gw, thisPod, nil,
		func(context.Context, runtimerestore.PostgresAnchor, string) ([]map[string]any, error) {
			return nil, errBoom
		},
		time.Now, noopSleep)
	if !errors.Is(err, errBoom) {
		t.Fatalf("expected db error, got %v", err)
	}
}

func TestInspectConfiguredUserAgentStoresAndHeldFiles(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node required for anchor creation")
	}
	rootRaw := t.TempDir()
	root, err := filepath.EvalSymlinks(rootRaw)
	if err != nil {
		t.Fatal(err)
	}
	procRoot := filepath.Join(root, "proc")
	if err := os.MkdirAll(procRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	ids := []string{"octogee-jefe-coach", "octogee-unmatched-route"}
	cfgPath := filepath.Join(root, "openclaw.json")
	cfgBytes, _ := json.Marshal(map[string]any{
		"agents": map[string]any{
			"list": []map[string]any{{"id": ids[0]}, {"id": ids[1]}},
		},
	})
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	ops := runtimerestore.NodeAnchorOps{}
	for _, id := range ids {
		dir := filepath.Join(root, "agents", id, "agent")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "openclaw-agent.sqlite")
		if err := ops.WriteAnchorTempFile(context.Background(), file, runtimerestore.PostgresAnchor{
			StoreID: "1514f000-4540-4f4e-92a1-831adeac3d5b",
			Schema:  "octogee_agent_fixture",
		}); err != nil {
			t.Fatal(err)
		}
	}

	if err := InspectConfiguredUserAgentStores(context.Background(), root, cfgPath, procRoot, os.Getenv); err != nil {
		t.Fatalf("valid anchors rejected: %v", err)
	}

	fdDir := filepath.Join(procRoot, "741", "fd")
	fdInfoDir := filepath.Join(procRoot, "741", "fdinfo")
	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fdInfoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	heldTarget := filepath.Join(root, "agents", ids[1], "agent", "openclaw-agent.sqlite")
	if err := os.Symlink(heldTarget, filepath.Join(fdDir, "3")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fdInfoDir, "3"), []byte("flags:\t00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := InspectConfiguredUserAgentStores(context.Background(), root, cfgPath, procRoot, os.Getenv); err != nil {
		t.Fatalf("read-only connection rejected: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fdInfoDir, "3"), []byte("flags:\t02\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := InspectConfiguredUserAgentStores(context.Background(), root, cfgPath, procRoot, os.Getenv); err == nil || !strings.Contains(err.Error(), "still held open") {
		t.Fatalf("writer connection error = %v", err)
	}
	_ = os.RemoveAll(filepath.Join(procRoot, "741"))

	badDB := filepath.Join(root, "agents", ids[0], "agent", "openclaw-agent.sqlite")
	_ = os.Remove(badDB)
	if err := os.WriteFile(badDB, []byte("not-a-db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := InspectConfiguredUserAgentStores(context.Background(), root, cfgPath, procRoot, os.Getenv); err == nil {
		t.Fatal("expected corrupt anchor rejection")
	}

	_ = os.Remove(badDB)
	if err := os.WriteFile(badDB+".orig", []byte("orig"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(badDB+".orig", badDB); err != nil {
		t.Fatal(err)
	}
	if err := InspectConfiguredUserAgentStores(context.Background(), root, cfgPath, procRoot, os.Getenv); err == nil || !strings.Contains(err.Error(), "canonical") {
		t.Fatalf("symlink error = %v", err)
	}
}

func TestPreservePrelaunchAgentAnchors(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node required for anchor creation")
	}
	rootRaw := t.TempDir()
	root, err := filepath.EvalSymlinks(rootRaw)
	if err != nil {
		t.Fatal(err)
	}
	aliceDir := filepath.Join(root, "agents", "octogee-alice-coach", "agent")
	bobDir := filepath.Join(root, "agents", "octogee-bob-coach", "agent")
	if err := os.MkdirAll(aliceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	aliceFile := filepath.Join(aliceDir, "openclaw-agent.sqlite")
	bobFile := filepath.Join(bobDir, "openclaw-agent.sqlite")
	ops := runtimerestore.NodeAnchorOps{}
	if err := ops.WriteAnchorTempFile(context.Background(), aliceFile, runtimerestore.PostgresAnchor{
		StoreID: "1514f000-4540-4f4e-92a1-831adeac3d5b",
		Schema:  "octogee_agent_alice",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ops.WriteAnchorTempFile(context.Background(), bobFile, runtimerestore.PostgresAnchor{
		StoreID: "2514f000-4540-4f4e-92a1-831adeac3d5b",
		Schema:  "octogee_agent_bob",
	}); err != nil {
		t.Fatal(err)
	}
	procRoot := t.TempDir()
	var logs []string
	if err := preservePrelaunchAgentAnchors(context.Background(), root, "alice", procRoot, os.Getenv, func(m string) { logs = append(logs, m) }); err != nil {
		t.Fatalf("preservePrelaunchAgentAnchors failed: %v", err)
	}
	if _, err := os.Stat(aliceFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected alice anchor moved out of active path")
	}
	if _, err := os.Stat(bobFile); err != nil {
		t.Fatal("expected bob anchor left untouched")
	}
	matches, _ := filepath.Glob(filepath.Join(root, ".octogee-prelaunch-anchors", "held-*", "octogee-alice-coach.sqlite"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 preserved alice anchor, got %v", matches)
	}
	dirName := filepath.Base(filepath.Dir(matches[0]))
	if !regexp.MustCompile(`^held-[a-zA-Z0-9]{6}$`).MatchString(dirName) {
		t.Fatalf("expected 6-char alphanumeric held-XXXXXX archive dir, got %q", dirName)
	}

	// Prior generations' held-* archives for the same preserved agent must be pruned
	// when a newer closed live anchor is preserved, while keeping other agents' files.
	legacySolo := filepath.Join(root, ".octogee-prelaunch-anchors", "held-123456789")
	sharedDir := filepath.Join(root, ".octogee-prelaunch-anchors", "held-zz1122")
	for _, d := range []string{legacySolo, sharedDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(legacySolo, "octogee-alice-coach.sqlite"), []byte("old-legacy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedDir, "octogee-alice-coach.sqlite"), []byte("old-shared"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(sharedDir, "octogee-alice-researcher.sqlite")
	if err := os.WriteFile(otherFile, []byte("keep-other-agent"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ops.WriteAnchorTempFile(context.Background(), aliceFile, runtimerestore.PostgresAnchor{
		StoreID: "3514f000-4540-4f4e-92a1-831adeac3d5b",
		Schema:  "octogee_agent_alice_gen2",
	}); err != nil {
		t.Fatal(err)
	}
	if err := preservePrelaunchAgentAnchors(context.Background(), root, "alice", procRoot, os.Getenv, nil); err != nil {
		t.Fatalf("second preservePrelaunchAgentAnchors failed: %v", err)
	}
	afterMatches, _ := filepath.Glob(filepath.Join(root, ".octogee-prelaunch-anchors", "held-*", "octogee-alice-coach.sqlite"))
	if len(afterMatches) != 1 {
		t.Fatalf("expected prior octogee-alice-coach.sqlite archives pruned down to 1, got %v", afterMatches)
	}
	newDirName := filepath.Base(filepath.Dir(afterMatches[0]))
	if newDirName == dirName || newDirName == "held-123456789" || newDirName == "held-zz1122" {
		t.Fatalf("expected newly allocated archive dir, got %q (prev=%q)", newDirName, dirName)
	}
	for _, emptyDir := range []string{filepath.Join(root, ".octogee-prelaunch-anchors", dirName), legacySolo} {
		if _, err := os.Stat(emptyDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected empty prior held dir %s removed, stat err = %v", emptyDir, err)
		}
	}
	if _, err := os.Stat(otherFile); err != nil {
		t.Fatalf("expected non-superseded sibling agent archive %s preserved, err = %v", otherFile, err)
	}
}

func TestPrepareConfiguredIsolatedTargetCallsPureGoSubcommands(t *testing.T) {
	var recorded [][]string
	err := PrepareConfiguredIsolatedTarget(context.Background(), map[string]string{
		"OCTOGEE_SUPERVISOR_BIN":    "/bin/octogee-sup",
		"GATEWAY_CLASS_POLICY_PATH": "/opt/policy.mjs",
	}, func(_ context.Context, cmd string, args []string, env map[string]string) error {
		if env["GATEWAY_CLASS"] != "isolated" {
			t.Fatalf("expected GATEWAY_CLASS=isolated, got %q", env["GATEWAY_CLASS"])
		}
		recorded = append(recorded, append([]string{cmd}, args...))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 4 ||
		recorded[0][0] != "/bin/octogee-sup" || recorded[0][1] != "pre-boot-config" ||
		recorded[1][1] != "/opt/policy.mjs" ||
		recorded[2][0] != "/bin/octogee-sup" || recorded[2][1] != "ensure-configured-agent-runtime-dirs" ||
		recorded[3][0] != "/bin/octogee-sup" || recorded[3][1] != "clean-user-project-placeholders" {
		t.Fatalf("unexpected commands: %+v", recorded)
	}
}

func TestRunMigrateUserStoresCommand(t *testing.T) {
	t.Setenv("GATEWAY_CLASS", "isolated")
	t.Setenv("GATEWAY_ID", "source")
	stateDir := t.TempDir()
	t.Setenv("OPENCLAW_DIR", stateDir)

	var actions []string
	var failMigrate bool
	caller := func(_ context.Context, _ string, body any) (GateState, error) {
		req := body.(map[string]any)
		action, _ := req["action"].(string)
		actions = append(actions, action)
		if action == "migrate-builder-stores" && failMigrate {
			return GateState{}, errors.New("retained workboard")
		}
		mode, phase := "held", "held"
		if action == "permit-normal" {
			mode, phase = "permitted", "running"
		}
		return GateState{PodUID: "source-pod", Mode: mode, Phase: phase}, nil
	}

	if code := runMigrateUserStoresCommand(nil, caller); code != 1 {
		t.Fatalf("expected missing flags to return 1, got %d", code)
	}
	if len(actions) != 0 {
		t.Fatalf("expected no supervisor actions without --apply, got %v", actions)
	}

	if code := runMigrateUserStoresCommand([]string{"--expected-pod-uid=source-pod", "--apply"}, caller); code != 0 {
		t.Fatalf("expected held migrate to succeed, got %d", code)
	}
	if len(actions) != 1 || actions[0] != "migrate-builder-stores" {
		t.Fatalf("unexpected actions without --resume: %v", actions)
	}

	actions = nil
	if code := runMigrateUserStoresCommand([]string{"--expected-pod-uid=source-pod", "--apply", "--resume"}, caller); code != 0 {
		t.Fatalf("expected resume migrate to succeed, got %d", code)
	}
	if len(actions) != 2 || actions[0] != "migrate-builder-stores" || actions[1] != "permit-normal" {
		t.Fatalf("unexpected actions with --resume: %v", actions)
	}

	actions = nil
	failMigrate = true
	if code := runMigrateUserStoresCommand([]string{"--expected-pod-uid=source-pod", "--apply", "--resume"}, caller); code != 1 {
		t.Fatalf("expected failed migrate to return 1, got %d", code)
	}
	if len(actions) != 1 || actions[0] != "migrate-builder-stores" {
		t.Fatalf("expected permit-normal not to run on failure, got %v", actions)
	}
}
