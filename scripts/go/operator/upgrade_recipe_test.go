package operator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// upgradesOnlyWithTargetValues runs each Helm upgrade that a script printed for the operator to paste. When the values
// of the target cannot be rendered, an upgrade without them would install another target's settings.
func upgradesOnlyWithTargetValues(t *testing.T, printed string, id, context string, count int) {
	t.Helper()
	var recipes []string
	lines := strings.Split(printed, "\n")
	start := -1
	for i, line := range lines {
		if start < 0 && strings.Contains(line, "UMBRELLA_CHART_DIR=") {
			start = i
		}
		if start >= 0 && strings.Contains(line, "--kube-context") {
			end := i
			for strings.HasSuffix(lines[end], "\\") {
				end++
			}
			text := strings.Join(lines[start:end+1], "\n")
			if _, command, found := strings.Cut(text, "FIX:"); found {
				text = strings.TrimPrefix(command, "\x1b[0m")
			}
			recipes, start = append(recipes, text), -1
		}
	}
	if len(recipes) != count {
		t.Fatalf("printed %d upgrades, want %d", len(recipes), count)
	}
	for _, recipe := range recipes {
		for _, rendered := range []bool{true, false} {
			root := t.TempDir()
			render := "exit 126"
			if rendered {
				render = "echo \"values of $*\""
			}
			for name, body := range map[string]string{"scripts/distribution/deployment-target.sh": render, "scripts/distribution/render-release-helm-values.sh": "echo images", "scripts/package-umbrella-chart.sh": "echo chart.tgz", "recipe": recipe} {
				write(t, filepath.Join(root, name), "#!/usr/bin/env bash\n"+body+"\n")
				if err := os.Chmod(filepath.Join(root, name), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			var values string
			result := scripttest.Script{Path: filepath.Join(root, "recipe"), Dir: root, Env: map[string]string{"RELEASE_VALUES_FILE": filepath.Join(root, "images"), "GITEA_DB_PASS": "password"}, Tools: tools{"helm": func(c call) reply {
				if c.Flag("--kube-context") != context {
					t.Errorf("upgrades another cluster: %s", c)
				}
				for i, arg := range c.Args {
					if arg == "-f" {
						raw, _ := os.ReadFile(c.Args[i+1])
						values += string(raw)
					}
				}
				return reply{}
			}}}.Run(t)
			if !rendered {
				result.Refused(t).Never(t, "helm")
			} else if result.Succeeded(t); !strings.Contains(values, "values of --helm --target="+id) {
				t.Errorf("upgraded without the values of %s:\n%s", id, recipe)
			}
		}
	}
}
