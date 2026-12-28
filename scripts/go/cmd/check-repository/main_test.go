package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChecksAnotherRepository(t *testing.T) {
	root := t.TempDir()
	advisories := filepath.Join(root, "osv-scanner.toml")
	for _, test := range []struct {
		name, config string
		checks       []string
		code         int
		want         string
	}{
		{"valid", "", []string{"ignored advisories"}, 0, "ignored advisories: no problems in " + root},
		{"broken", "[[IgnoredVulns]]\nid = \"GHSA-1\"\nreason = \"#1\"\n", []string{"ignored advisories"}, 1, "ignored advisories: osv-scanner.toml: GHSA-1 has no ignoreUntil"},
		{"one of two", "", []string{"ignored advisories", "dependency updates"}, 1, "dependency updates: open "},
		{"unknown", "", []string{"advisories"}, 2, `unknown check "advisories"; checks: build context, `},
		{"none", "", nil, 2, "usage: check-repository"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(advisories, []byte(test.config), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr strings.Builder
			if code := run(append([]string{root}, test.checks...), &stdout, &stderr); code != test.code {
				t.Errorf("exit code %d, want %d", code, test.code)
			}
			if got := stdout.String() + stderr.String(); !strings.HasPrefix(got, test.want) || (test.code == 0) != (stderr.Len() == 0) {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}
