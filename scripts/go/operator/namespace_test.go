package operator

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
)

// bounded is a registry whose TEST target has a network boundary, and therefore a namespace security boundary.
func bounded(t *testing.T) string {
	t.Helper()
	raw, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	document["targets"].(map[string]any)["test-central"].(map[string]any)["networkBoundary"] = map[string]string{"controlPlaneCidr": "172.20.16.16/28", "privateServicesCidr": "172.24.0.0/16"}
	raw, err = json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "targets.json")
	write(t, path, string(raw))
	return path
}

var pathField = regexp.MustCompile(`(?:\\.|[^.\\])+`)

// labelAt reads a label with kubectl's rule: a backslash escapes one character, and a bare dot starts a new field.
func labelAt(labels map[string]string, expression string) string {
	for _, field := range []string{"labels", "annotations"} {
		expression = strings.TrimPrefix(expression, "jsonpath={.metadata."+field+".")
	}
	fields := pathField.FindAllString(strings.TrimSuffix(expression, "}"), -1)
	if len(fields) != 1 {
		return ""
	}
	return labels[regexp.MustCompile(`\\(.)`).ReplaceAllString(fields[0], "$1")]
}

func TestNamespaceSecurityLabels(t *testing.T) {
	t.Parallel()
	const prefix = "pod-security.kubernetes.io/"
	observed := map[string]string{prefix + "audit": "restricted", prefix + "audit-version": "latest", prefix + "warn": "restricted", prefix + "warn-version": "latest"}
	enforced := maps.Clone(observed)
	enforced[prefix+"enforce"], enforced[prefix+"enforce-version"] = "restricted", "latest"
	with := func(labels map[string]string) map[string]string {
		copied := maps.Clone(labels)
		copied["team"] = "platform"
		return copied
	}
	for name, tc := range map[string]struct {
		before, after map[string]string
		args          string
		unbounded     bool
		reason        string
	}{
		"enforce creates the namespace":      {after: enforced, args: "--deployment-target=test-central --mode=enforce"},
		"enforce an existing namespace":      {before: map[string]string{"team": "platform"}, after: with(enforced), args: "--deployment-target=test-central --mode=enforce"},
		"warn before the first enforcement":  {before: map[string]string{"team": "platform"}, after: with(observed), args: "--deployment-target=test-central --mode=warn-audit"},
		"warn stops an existing enforcement": {before: with(enforced), after: with(observed), args: "--deployment-target=test-central --mode=warn-audit"},
		"target without a boundary":          {args: "--deployment-target=test-central --mode=enforce", unbounded: true},
		"unknown mode":                       {args: "--deployment-target=test-central --mode=off", reason: "Unknown mode: off"},
		"no mode":                            {args: "--deployment-target=test-central", reason: "Usage:"},
		"no target":                          {args: "--mode=enforce", reason: "Usage:"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			selected := target(t, "test-central")
			labels := maps.Clone(tc.before)
			targets := bounded(t)
			if tc.unbounded {
				raw, err := registry()
				if err != nil {
					t.Fatal(err)
				}
				write(t, targets, string(raw))
			}
			kubectl := func(c call) reply {
				if c.Flag("--context") != selected.context() || !c.Has("namespace "+selected.Namespace) {
					t.Errorf("reached another cluster or namespace: %s", c)
				}
				if labels == nil && !c.Has("create") {
					return scripttest.Fail("NotFound")
				}
				switch words := c.Operands("--context", "-o"); words[0] {
				case "get":
					return scripttest.Out(labelAt(labels, c.Flag("-o")))
				case "create":
					labels = map[string]string{}
				case "label":
					for _, change := range words[3:] {
						if key, value, set := strings.Cut(change, "="); set {
							labels[key] = value
						} else {
							delete(labels, strings.TrimSuffix(change, "-"))
						}
					}
				}
				return reply{}
			}
			result := scripttest.Script{Path: "scripts/ensure-namespace-security.sh", Args: strings.Fields(tc.args),
				Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": targets}, Tools: tools{"go": targettest.Go(t), "kubectl": kubectl}}.Run(t)
			if tc.reason == "" {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.reason)
			}
			if tc.after == nil {
				result.Never(t, "kubectl")
			}
			if !maps.Equal(labels, tc.after) {
				t.Errorf("labels %v, want %v", labels, tc.after)
			}
		})
	}
}
