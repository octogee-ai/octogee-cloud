package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	selected = `{"metadata":{"resourceVersion":"42"},"managedAlertmanager":{"configSecret":{"name":"alertmanager","key":"alertmanager.yaml"}},"collection":{"keep":true}}`
	routed   = `[{"displayName":"Octogee workload critical","enabled":true,"notificationChannels":["a","b","c"]},
 {"displayName":"Octogee workload warning","enabled":true,"notificationChannels":["a","b","c"]},
 {"displayName":"Octogee gateway runtime degraded","enabled":true,"notificationChannels":["a","b","c"]}]`
	destinations = `[{"name":"a","type":"email","enabled":true},{"name":"b","type":"sms","enabled":true,"verificationStatus":"VERIFIED"},{"name":"c","type":"pubsub","enabled":true}]`
	placeholder  = "discord-ops/discord[0] lookup discord.invalid\n"
	registry     = `{"schemaVersion":1,"activeTargets":{"prod":"prod-central"},"targets":{"prod-central":{
 "environment":"prod","lifecycle":"active","clusterProjectId":"example","region":"east","clusterName":"gateways","namespace":"published"}}}`
	kubectl = `#!/bin/sh
case "$*" in *"--context gke_example_east_gateways"*) ;; *) exit 9 ;; esac
case "$1 $2" in
  "get operatorconfig") cat "$CLUSTER/config" ;;
  "logs statefulset/alertmanager") cat "$CLUSTER/logs" ;;
  "patch operatorconfig") for last; do :; done; printf '%s\n' "$last" >> "$CLUSTER/patches"; [ -f "$CLUSTER/stuck" ] || echo '{"collection":{"keep":true}}' > "$CLUSTER/config" ;;
  *) exit 9 ;;
esac
`
	gcloud = `#!/bin/sh
case "$*" in
  "monitoring policies list --project=example "*) cat "$CLUSTER/policies" ;;
  "beta monitoring channels list --project=example "*) cat "$CLUSTER/channels" ;;
  *) exit 9 ;;
esac
`
	expectedPatch = `[{"op":"test","path":"/metadata/resourceVersion","value":"42"},{"op":"test","path":"/managedAlertmanager","value":{"configSecret":{"key":"alertmanager.yaml","name":"alertmanager"}}},{"op":"remove","path":"/managedAlertmanager"}]` + "\n"
)

func installed(t *testing.T, changes map[string]string) (patches func() string) {
	t.Helper()
	dir, bin := t.TempDir(), t.TempDir()
	files := map[string]string{"config": selected, "policies": routed, "channels": destinations, "logs": placeholder, "targets": registry}
	for name, data := range changes {
		files[name] = data
	}
	write := func(path, data string, mode os.FileMode) {
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range files {
		write(filepath.Join(dir, name), data, 0o600)
	}
	write(filepath.Join(bin, "kubectl"), kubectl, 0o700)
	write(filepath.Join(bin, "gcloud"), gcloud, 0o700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("CLUSTER", dir)
	t.Setenv("OCTOGEE_DEPLOYMENT_TARGETS", filepath.Join(dir, "targets"))
	t.Setenv("DEPLOYMENT_TARGET_ID", "")
	return func() string {
		data, _ := os.ReadFile(filepath.Join(dir, "patches"))
		return string(data)
	}
}

func TestDetachesTheLegacySelectorOnlyOnApply(t *testing.T) {
	patches := installed(t, nil)
	for _, step := range []struct{ flag, message, patches string }{
		{"", "Dry run passed.", ""},
		{"--apply", "Legacy Alertmanager selector detached.", expectedPatch},
		{"--apply", "No managed Alertmanager selector to remove.", expectedPatch},
	} {
		message, err := retire(strings.Fields(step.flag))
		if err != nil || !strings.HasPrefix(message, step.message) {
			t.Fatalf("%q: %q, %v", step.flag, message, err)
		}
		if got := patches(); got != step.patches {
			t.Fatalf("%q patched %s, want %s", step.flag, got, step.patches)
		}
	}
}

func TestReportsASelectorThatSurvivesThePatch(t *testing.T) {
	installed(t, map[string]string{"stuck": ""})
	if _, err := retire([]string{"--apply"}); err == nil || !strings.Contains(err.Error(), "still present") {
		t.Fatal(err)
	}
}

func TestRefusesToDetach(t *testing.T) {
	without := func(text, fragment, replacement string) string {
		if !strings.Contains(text, fragment) {
			t.Fatalf("fixture has no %q", fragment)
		}
		return strings.Replace(text, fragment, replacement, 1)
	}
	for name, change := range map[string]map[string]string{
		"a different receiver":   {"config": without(selected, `"name":"alertmanager"`, `"name":"custom"`)},
		"additional settings":    {"config": without(selected, `{"configSecret"`, `{"other":true,"configSecret"`)},
		"an unversioned config":  {"config": without(selected, `"42"`, `""`)},
		"split evidence":         {"logs": "discord-ops/discord[0]\ndiscord.invalid\n"},
		"a disabled policy":      {"policies": without(routed, `"enabled":true`, `"enabled":false`)},
		"a missing policy":       {"policies": without(routed, "workload warning", "other")},
		"a duplicate policy":     {"policies": without(routed, "workload warning", "workload critical")},
		"an unrouted channel":    {"policies": without(routed, `["a","b","c"]`, `["a","b"]`)},
		"a disabled email":       {"channels": without(destinations, `"email","enabled":true`, `"email","enabled":false`)},
		"an unverified SMS":      {"channels": without(destinations, `"verificationStatus":"VERIFIED"`, `"verificationStatus":""`)},
		"an unverified email":    {"channels": without(destinations, `"email",`, `"email","verificationStatus":"UNVERIFIED",`)},
		"an inactive deployment": {"targets": without(registry, `"active"`, `"candidate"`)},
	} {
		t.Run(name, func(t *testing.T) {
			patches := installed(t, change)
			if message, err := retire([]string{"--apply"}); err == nil {
				t.Errorf("accepted: %s", message)
			}
			if patches() != "" {
				t.Error("the cluster was patched")
			}
		})
	}
	patches := installed(t, nil)
	if _, err := retire([]string{"--force"}); err == nil || !strings.Contains(err.Error(), "Usage") || patches() != "" {
		t.Error("an unknown option was accepted", err)
	}
}
