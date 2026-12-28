// Package openshell tests the operator scripts that turn OpenShell evidence into a promotion or a withdrawal.
package openshell

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qualification "github.com/octogee-ai/octogee-cloud/scripts/go/internal/openshellqualification"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type object = map[string]any

var (
	sandboxImage = "registry.example/sandbox@sha256:" + strings.Repeat("a", 64)
	desktopImage = "octogee-computer-" + strings.Repeat("b", 24)
	identity     = []string{"--gateway-id", "gw-canary-01", "--sandbox-image", sandboxImage, "--desktop-image", desktopImage}
)

func encode(t *testing.T, value any) string {
	t.Helper()
	document, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(document)
}

func decode(t *testing.T, document string) object {
	t.Helper()
	var value object
	if err := json.Unmarshal([]byte(document), &value); err != nil {
		t.Fatalf("%v: %s", err, document)
	}
	return value
}

func digest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func save(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func node(t *testing.T, script string, args ...string) scripttest.Script {
	t.Helper()
	path, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	return scripttest.Script{Path: path, Args: append([]string{scripttest.Path(script)}, args...)}
}

func canary(t *testing.T, args ...string) scripttest.Script {
	return node(t, "scripts/ops/qualify-openshell-canary.mjs", args...)
}

// measured is what the suite writes for a deployment that passes, before anyone says which deployment it was.
func measured(t *testing.T, target string) object {
	t.Helper()
	deployment := qualification.Deployment{
		Target: target, AgentA: "a", AgentB: "b", SandboxA: "sbx-a", SandboxB: "sbx-b",
		WorkspaceA: qualification.WorkspaceName("a"), WorkspaceB: qualification.WorkspaceName("b"),
	}
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	return decode(t, encode(t, qualification.Evaluate(qualification.Synthetic(deployment), target, qualification.ModeLive, nil, now)))
}

func receipt(t *testing.T) object {
	t.Helper()
	document := measured(t, "builder")
	document["gatewayId"], document["sandboxImage"], document["qualifiedDesktopImage"] = "gw-canary-01", sandboxImage, desktopImage
	return document
}

func TestCanaryPromotesOnlyACompleteLiveReceiptOfTheSameDeployment(t *testing.T) {
	t.Parallel()
	gates := func(document object) []any { return document["gates"].([]any) }
	for _, tc := range []struct {
		name, failure string
		change        func(object)
	}{
		{"complete", "", func(object) {}},
		{"offline", `mode must be "live"`, func(r object) { r["mode"] = "offline-selftest" }},
		{"not live verified", "liveVerified must be true", func(r object) { delete(r, "liveVerified") }},
		{"failed", `verdict must be "PASS"`, func(r object) { r["verdict"] = "FAIL" }},
		{"other target", `target must be "builder"`, func(r object) { r["target"] = "shared-barn" }},
		{"other gateway", "gatewayId must be", func(r object) { r["gatewayId"] = "gw-other" }},
		{"no gateway", "gatewayId must be", func(r object) { delete(r, "gatewayId") }},
		{"other sandbox image", "sandboxImage must be", func(r object) { r["sandboxImage"] = "x@sha256:" + strings.Repeat("f", 64) }},
		{"other desktop image", "qualifiedDesktopImage must be", func(r object) { r["qualifiedDesktopImage"] = "octogee-computer-" + strings.Repeat("e", 24) }},
		{"no layers", "fourLayersSummary.allPassed must be true", func(r object) { delete(r, "fourLayersSummary") }},
		{"failed layer", "Missing or failed layer landlockHardRequirement", func(r object) {
			r["fourLayersSummary"].(object)["landlockHardRequirement"] = object{"passed": false}
		}},
		{"miscounted", "gate counts do not match", func(r object) { r["passedCount"] = 8 }},
		{"no gates", "gates array is required", func(r object) { delete(r, "gates") }},
		{"missing gate", "missing required gates: PT-9", func(r object) { r["gates"] = gates(r)[:8] }},
		{"repeated gate", "exactly one result per gate", func(r object) { r["gates"] = append(gates(r), gates(r)[0]) }},
		{"gate without checks", "non-passing gates: PT-1", func(r object) { gates(r)[0].(object)["checks"] = []any{} }},
		{"failed check in a passing gate", "non-passing gates: PT-1", func(r object) { gates(r)[0].(object)["checks"].([]any)[0].(object)["passed"] = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			document := receipt(t)
			tc.change(document)
			content := encode(t, document) + "\n"
			result := canary(t, append(append([]string{"qualify"}, identity...), "--receipt-file", save(t, filepath.Join(t.TempDir(), "receipt.json"), content))...).Run(t)
			summary := decode(t, result.Stdout)
			if summary["qualificationReceiptSha256"] != digest(content) {
				t.Errorf("summary hashes %v", summary["qualificationReceiptSha256"])
			}
			promotion := encode(t, summary["helmPromotion"])
			if tc.failure != "" {
				if result.Exit != 1 || promotion != "null" || !strings.Contains(encode(t, summary["failures"]), strings.ReplaceAll(tc.failure, `"`, `\"`)) {
					t.Errorf("exit %d without %q: %s", result.Exit, tc.failure, result.Output())
				}
				return
			}
			want := encode(t, object{"openShellCanary": object{"builder": object{
				"gatewayId": "gw-canary-01", "image": sandboxImage, "qualifiedDesktopImage": desktopImage, "qualificationReceiptSha256": digest(content),
			}}})
			if result.Exit != 0 || promotion != want {
				t.Errorf("exit %d and promotion %s, want %s", result.Exit, promotion, want)
			}
		})
	}
}

func TestCanaryBindsALiveRunToTheObservedDeployment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, gateway, failure string
		exit, status           int
		partial                bool
	}{
		{name: "observed", gateway: "gw-canary-01"},
		{name: "another deployment ran", gateway: "gw-other", exit: 1, failure: "gatewayId must be"},
		{name: "nobody observed", exit: 1, failure: "gatewayId must be"},
		{name: "image not observed", gateway: "gw-canary-01", partial: true, exit: 2, failure: "Missing or inconsistent observed sandboxImage"},
		{name: "suite failed after writing", gateway: "gw-canary-01", status: 1, exit: 1, failure: "non-zero status 1"},
		{name: "suite wrote nothing", gateway: "gw-canary-01", status: 2, exit: 2, failure: "without writing receipt: no sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			suite := save(t, filepath.Join(directory, "suite.json"), encode(t, measured(t, "builder")))
			out := filepath.Join(directory, "new/receipt.json")
			args := append(append([]string{"qualify"}, identity...), "--receipt-out", out)
			observation := object{"gatewayId": tc.gateway, "sandboxImage": sandboxImage, "qualifiedDesktopImage": desktopImage}
			if tc.partial {
				delete(observation, "sandboxImage")
			}
			observed := encode(t, observation)
			if tc.gateway != "" {
				args = append(args, "--observed-target-file", save(t, filepath.Join(directory, "observed.json"), observed))
			}
			run := canary(t, append(args, "--", "--policy-file", "/etc/policy.yaml")...)
			run.Tools = map[string]func(scripttest.Call) scripttest.Reply{"go": func(call scripttest.Call) scripttest.Reply {
				write := `while [ "$1" != --output ]; do shift; done; cp "` + suite + `" "$2"`
				if tc.status == 2 {
					write = "echo no sandbox >&2"
				}
				script := fmt.Sprintf("#!/bin/sh\necho \"$*\" > '%s/args'\n%s\nexit %d\n", directory, write, tc.status)
				if err := os.WriteFile(call.Flag("-o"), []byte(script), 0o700); err != nil {
					return scripttest.Fail(err.Error())
				}
				return scripttest.Reply{}
			}}
			result := run.Run(t)
			if result.Exit != tc.exit || !strings.Contains(result.Output(), tc.failure) {
				t.Fatalf("exit %d, want %d with %q:\n%s", result.Exit, tc.exit, tc.failure, result.Output())
			}
			given, err := os.ReadFile(filepath.Join(directory, "args"))
			if err != nil || !strings.HasPrefix(string(given), "--mode=live --target builder --output ") || !strings.HasSuffix(string(given), " --policy-file /etc/policy.yaml\n") {
				t.Errorf("suite arguments are %q (%v)", given, err)
			}
			saved, err := os.ReadFile(out)
			if tc.exit != 0 {
				if err == nil {
					t.Error("a refused receipt was saved")
				}
				return
			}
			if document := decode(t, string(saved)); document["gatewayId"] != tc.gateway || document["observedTargetSha256"] != digest(observed) {
				t.Errorf("saved receipt is bound to %v by %v", document["gatewayId"], document["observedTargetSha256"])
			}
			if summary := decode(t, result.Stdout); summary["qualificationReceiptSha256"] != digest(string(saved)) || summary["helmPromotion"] == nil {
				t.Errorf("summary does not promote the saved receipt: %s", result.Stdout)
			}
		})
	}
}

func TestAStoppedSuiteLeavesNoBinaryBehind(t *testing.T) {
	t.Parallel()
	for signal, exit := range map[string]int{"INT": 130, "TERM": 143} {
		var binary string
		run := scripttest.Script{Path: scripttest.Path("scripts/ops/qualify-openshell.sh"), Tools: map[string]func(scripttest.Call) scripttest.Reply{"go": func(call scripttest.Call) scripttest.Reply {
			binary = call.Flag("-o")
			if err := os.WriteFile(binary, []byte("#!/bin/sh\nkill -"+signal+" $PPID\n"), 0o700); err != nil {
				return scripttest.Fail(err.Error())
			}
			return scripttest.Reply{}
		}}}
		result := run.Run(t)
		if _, err := os.Stat(filepath.Dir(binary)); result.Exit != exit || !os.IsNotExist(err) {
			t.Errorf("SIG%s: exit %d, and the build directory gave %v", signal, result.Exit, err)
		}
	}
}

func TestCanaryRefusesUnsafeArguments(t *testing.T) {
	t.Parallel()
	with := func(args ...string) []string { return append(append([]string{"qualify"}, identity...), args...) }
	for name, tc := range map[string]struct {
		reason string
		args   []string
	}{
		"mode override":         {"cannot be overridden", with("--", "--mode=offline")},
		"target override":       {"cannot be overridden", with("--", "--target", "shared-barn")},
		"mutable sandbox image": {"immutable @sha256", with("--sandbox-image", "registry.example/sandbox:latest")},
		"bad desktop image":     {"octogee-computer-<24hex>", with("--desktop-image", "octogee-computer-short")},
		"bad gateway":           {"Invalid --gateway-id", with("--gateway-id", "gw/../x")},
		"two receipts":          {"not both", with("--receipt-file", "a", "--receipt-out", "b")},
		"rebinding a receipt":   {"already identify the observed target", with("--receipt-file", "a", "--observed-target-file", "b")},
		"unknown argument":      {`after "--"`, with("--policy-file", "x")},
		"unknown command":       {"Unknown subcommand", []string{"promote"}},
	} {
		run := canary(t, tc.args...)
		run.Tools = map[string]func(scripttest.Call) scripttest.Reply{"go": func(scripttest.Call) scripttest.Reply { return scripttest.Fail("must not build") }}
		result := run.Run(t).Refused(t, tc.reason)
		if result.Exit != 2 || len(result.Calls) != 0 {
			t.Errorf("%s: exit %d after %v", name, result.Exit, result.Calls)
		}
	}
}

func TestWithdrawalNeedsProofThatNothingCanStillRun(t *testing.T) {
	t.Parallel()
	denied := object{"exec": object{"mode": "deny"}, "deny": []string{"exec", "process"}}
	for name, tc := range map[string]struct {
		failed      string
		observation object
	}{
		"withdrawn":           {"", object{"openclawConfig": object{"tools": denied, "plugins": object{"entries": object{"parallel": object{}}}}, "activeSandboxContainers": 0}},
		"empty inventory":     {"", object{"openclawConfig": object{"tools": denied}, "sliceContainers": []string{}}},
		"disabled plugin":     {"openshellPluginAbsent", object{"openclawConfig": object{"tools": denied, "plugins": object{"entries": object{"openshell": object{"enabled": false}}}}, "activeSandboxContainers": 0}},
		"backend left":        {"openshellSandboxBackendAbsent", object{"openclawConfig": object{"tools": denied, "agents": object{"defaults": object{"sandbox": object{"backend": "openshell"}}}}, "activeSandboxContainers": 0}},
		"exec allowed":        {"execModeDenied", object{"openclawConfig": object{"tools": object{"exec": object{"mode": "allow"}, "deny": []string{"exec", "process"}}}, "activeSandboxContainers": 0}},
		"process allowed":     {"execAndProcessToolsDenied", object{"openclawConfig": object{"tools": object{"exec": object{"mode": "deny"}, "deny": []string{"exec"}}}, "activeSandboxContainers": 0}},
		"container left":      {"zeroActiveSliceContainers", object{"openclawConfig": object{"tools": denied}, "sliceContainers": []string{"sbx"}}},
		"count hides one":     {"zeroActiveSliceContainers", object{"openclawConfig": object{"tools": denied}, "activeSandboxContainers": 0, "sliceContainers": []string{"sbx"}}},
		"containers unknown":  {"zeroActiveSliceContainers", object{"openclawConfig": object{"tools": denied}}},
		"config not observed": {"openshellPluginAbsent openshellSandboxBackendAbsent execModeDenied execAndProcessToolsDenied", object{"activeSandboxContainers": 0}},
	} {
		tc.observation["gatewayId"] = "gw-canary-01"
		run := canary(t, "verify-withdrawal", "--gateway-id", "gw-canary-01", "--observation-file", "-")
		run.Stdin = encode(t, tc.observation)
		result := run.Run(t)
		want := 0
		if tc.failed != "" {
			want = 1
		}
		if result.Exit != want {
			t.Errorf("%s: exit %d\n%s", name, result.Exit, result.Output())
		}
		for check, passed := range decode(t, result.Stdout)["checks"].(object) {
			if passed == strings.Contains(tc.failed, check) {
				t.Errorf("%s: %s = %v", name, check, passed)
			}
		}
	}
	observation := encode(t, object{"gatewayId": "gw-other", "openclawConfig": object{"tools": denied}, "activeSandboxContainers": 0})
	run := canary(t, "verify-withdrawal", "--gateway-id", "gw-canary-01", "--observation-file", "-")
	run.Stdin = observation
	run.Run(t).Refused(t, "must identify the requested gateway")

	directory := t.TempDir()
	config := save(t, filepath.Join(directory, "config.json"), encode(t, object{"tools": denied}))
	inventory := filepath.Join(directory, "containers")
	files := canary(t, "verify-withdrawal", "--config-file", config, "--slice-containers-file", inventory)
	save(t, inventory, "[]\n")
	files.Run(t).Succeeded(t)
	save(t, inventory, "")
	files.Run(t).Refused(t, "Empty slice inventory")
	canary(t, "verify-withdrawal", "--config-file", config).Run(t).Refused(t, "requires --active-containers")
}
