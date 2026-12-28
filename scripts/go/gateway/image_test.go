package gateway

import (
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const hydratorSource = "gateway-supervisor/go/internal/toolchainhydrator/hydrator.go"

func source(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(scripttest.Path(name))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func submatches(t *testing.T, text, pattern string) []string {
	t.Helper()
	var found []string
	for _, match := range regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1) {
		found = append(found, match[1])
	}
	slices.Sort(found)
	return found
}

// npm refuses a platform that any entry excludes, and requires a match when the list names platforms.
func installsOnLinux(platforms []string) bool {
	named := slices.ContainsFunc(platforms, func(name string) bool { return !strings.HasPrefix(name, "!") })
	return !slices.Contains(platforms, "!linux") && (!named || slices.Contains(platforms, "linux"))
}

func TestBuilderToolchainPinsAgree(t *testing.T) {
	t.Parallel()
	type pinned struct {
		Version, Resolved, Integrity string
		HasInstallScript             bool
		OS                           []string
	}
	manifest := decode[struct {
		Dependencies map[string]string
		AllowScripts map[string]bool
	}](t, source(t, "gateway/isolated-toolchain/package.json"))
	lock := decode[struct{ Packages map[string]pinned }](t, source(t, "gateway/isolated-toolchain/package-lock.json"))
	groups := decode[struct {
		Groups []struct{ NpmPackages map[string]string }
	}](t, source(t, "gateway/isolated-toolchain/groups.json"))

	for name, version := range manifest.Dependencies {
		entry := lock.Packages["node_modules/"+name]
		if entry.Version != version || !strings.HasPrefix(entry.Integrity, "sha512-") {
			t.Errorf("%s is %s in package.json and %q with integrity %q in the lock", name, version, entry.Version, entry.Integrity)
		}
	}

	delivered := map[string]string{}
	for _, group := range groups.Groups {
		for name, version := range group.NpmPackages {
			if other, repeated := delivered[name]; repeated && other != version {
				t.Errorf("groups.json delivers %s as %s and as %s", name, other, version)
			}
			delivered[name] = version
		}
	}
	if !maps.Equal(delivered, manifest.Dependencies) {
		t.Errorf("groups.json delivers %v, package.json installs %v", delivered, manifest.Dependencies)
	}

	var needed []string
	for path, entry := range lock.Packages {
		if entry.HasInstallScript && installsOnLinux(entry.OS) {
			needed = append(needed, path[strings.LastIndex(path, "node_modules/")+len("node_modules/"):]+"@"+entry.Version)
		}
	}
	slices.Sort(needed)
	needed = slices.Compact(needed)
	var allowed []string
	for name, allow := range manifest.AllowScripts {
		if allow {
			allowed = append(allowed, name)
		}
	}
	slices.Sort(allowed)
	list := regexp.MustCompile(`(?s)allowedInstallScripts = map\[string\]bool\{(.*?)\n\t\}`).FindString(source(t, hydratorSource))
	hydrated := submatches(t, list, `"([^"]+)":\s+true`)
	if !slices.Equal(allowed, needed) || !slices.Equal(hydrated, needed) {
		t.Errorf("install scripts: the lock needs %v, package.json allows %v, the hydrator allows %v", needed, allowed, hydrated)
	}

	base := source(t, "gateway/Dockerfile.base")
	for argument, name := range map[string]string{"CLAUDE_CODE_VERSION": "@anthropic-ai/claude-code", "CODEX_VERSION": "@openai/codex"} {
		if got := submatches(t, base, `ARG `+argument+`=(\S+)`); !slices.Equal(got, []string{manifest.Dependencies[name]}) {
			t.Errorf("the base image installs %s %v, the toolchain %s", name, got, manifest.Dependencies[name])
		}
	}
}

func TestInstallsOnLinuxFollowsNpm(t *testing.T) {
	t.Parallel()
	for platforms, want := range map[string]bool{
		"": true, "linux": true, "darwin linux": true, "!win32": true,
		"darwin": false, "!linux": false, "darwin !win32": false, "linux !linux": false,
	} {
		if got := installsOnLinux(strings.Fields(platforms)); got != want {
			t.Errorf("os [%s] installs on Linux: %v, want %v", platforms, got, want)
		}
	}
}
