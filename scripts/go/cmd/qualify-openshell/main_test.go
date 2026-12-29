package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	qualification "github.com/octogee-ai/octogee-cloud/scripts/go/internal/openshellqualification"
)

func TestRefusesAmbiguousRuns(t *testing.T) {
	for args, want := range map[string]string{
		"":                                      "Missing required --mode flag",
		"--mode=fixture":                        "Invalid --mode",
		"--mode":                                "Missing value",
		"--mode=live --target=production":       "Invalid --target",
		"--mode=live --force=1":                 "Unknown CLI argument",
		"--mode=live --internal-hosts=,":        "at least one target host",
		"--mode=live --dns-canary-url=http://x": "Missing required --dns-canary-zone",
		"--mode=live --dns-canary-zone=single":  "Invalid --dns-canary-zone",
		"--mode=live --dns-canary-zone=a.example --dns-canary-token=a.b": "Invalid --dns-canary-token",
	} {
		_, err := run(t.Context(), strings.Fields(args), io.Discard, func(string) qualification.Prober {
			t.Errorf("%q started probes", args)
			return qualification.Prober{}
		})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", args, err, want)
		}
	}
}

func TestOfflineRunIsLabelledAndSaved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new/receipt.json")
	var stdout strings.Builder
	passed, err := run(t.Context(), []string{"--", "--mode", "offline", "--target=builder", "--output", path}, &stdout, nil)
	if err != nil || !passed {
		t.Fatal(passed, err)
	}
	saved, err := os.ReadFile(path)
	if err != nil || string(saved) != stdout.String() {
		t.Fatalf("saved receipt differs from the printed one: %v", err)
	}
	var receipt qualification.Receipt
	if err := json.Unmarshal(saved, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Mode != "offline-selftest" || receipt.LiveVerified || receipt.Target != "builder" {
		t.Errorf("receipt is %+v", receipt)
	}
}

func TestOperatorEvidenceCannotReplaceMeasurements(t *testing.T) {
	directory := t.TempDir()
	file := func(name, content string) string {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	refusing := func(string) qualification.Prober {
		return qualification.Prober{LookupHost: func(context.Context, string) {}, Run: func(context.Context, ...string) qualification.CommandResult {
			return qualification.CommandResult{Exit: 1}
		}}
	}
	for content, want := range map[string]string{
		`[]`:                                     "top-level JSON must be an object",
		`null`:                                   "top-level JSON must be an object",
		`{"pt3":{"optWriteDenied":true}}`:        `section "pt3"`,
		`{"pt5":true}`:                           "expected a JSON object",
		`{"pt5":{"metadataBlocked":true}}`:       `"pt5.metadataBlocked"`,
		`{"pt5":{"FirewallLayerType":"x"}}`:      `"pt5.FirewallLayerType"`,
		`{"pt9":{"commands":{}}}`:                `"pt9.commands"`,
		`{"pt9":{"toolsElevatedEnabled":false}}`: `"pt9.toolsElevatedEnabled"`,
		`{"pt2":{"autoProviders":false}}`:        `"pt2.autoProviders"`,
		`{"pt6":{"uid":1000}}`:                   `"pt6.uid"`,
		`{"pt1":{"sandboxListSucceeded":true}}`:  `"pt1.sandboxListSucceeded"`,
		`{"pt8":{"approvalBypassDenied":"no"}}`:  `section "pt8"`,
	} {
		if _, err := run(t.Context(), []string{"--mode=live", "--probe-file", file("probe.json", content)}, io.Discard, refusing); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", content, err, want)
		}
	}

	var stdout strings.Builder
	passed, err := run(t.Context(), []string{
		"--mode=live", "--target=builder",
		"--policy-file", file("policy.yaml", "landlock:\n  compatibility: hard_requirement\n"),
		"--config-file", file("openclaw.json", `{"plugins":{"entries":{"openshell":{"config":{"autoProviders":false,"mode":"mirror"}}}},"tools":{"elevated":{"enabled":false}},"commands":{"config":false,"plugins":0,"mcp":null,"bash":false}}`),
		"--probe-file", file("probe.json", `{"pt7":{"eraseUserVerified":true},"pt5":{"egressDefaultDenyEnforced":true},"pt9":{"forbiddenAdminToolsDenied":[{"denied":true},{"denied":true},{"denied":true}]}}`),
	}, &stdout, refusing)
	if err != nil || passed {
		t.Fatal(passed, err)
	}
	for _, want := range []string{
		`"pt5.egressDefaultDenyEnforced",` + "\n    " + `"pt7.eraseUserVerified",` + "\n    " + `"pt9.forbiddenAdminToolsDenied"`,
		"unprobed required forbidden tools [gateway, plugins, secrets]",
		"Privileged command(s) enabled or omitted: commands.plugins, commands.mcp, commands.restart.",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("receipt lacks %q", want)
		}
	}
	for _, accepted := range []string{"pt2.auto-providers-disabled:", "pt3.landlock-hard-requirement:", "pt3.openshell-mode-policy:", "pt9.tools-elevated-disabled:", "pt5.egress-default-deny:"} {
		if strings.Contains(stdout.String(), accepted) {
			t.Errorf("%s fails although it was configured", accepted)
		}
	}
}
