package openclaw

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const nativeSchemas = `{"metadata":"metadata","state":"state","agents":["agent"]}`

type qualification struct {
	root, checkout, commit string
	statuses               func(id string) string
}

func qualifying(t *testing.T) qualification {
	t.Helper()
	root := t.TempDir()
	copyTree(t, root, ".dockerignore", "package.json", "core/go", "gateway", "fleet-controller/go")
	checkout, commit := repository(t, map[string]string{"package.json": `{"version":"` + version + `"}`})
	nodetest.Write(t, filepath.Join(root, pinFile), nodetest.JSON(t, object{
		"sourceSha": commit, "openclawObject": "openclaw-fork-aaaaaaaa.tgz", "openclawSha256": hash("a"), "mattermostObject": "openclaw-mattermost-bbbbbbbb.tgz", "mattermostSha256": hash("b"),
	}), 0o600)
	return qualification{root: root, checkout: checkout, commit: commit, statuses: func(string) string { return "SUCCESS" }}
}

func (q qualification) run(t *testing.T, args ...string) scripttest.Result {
	t.Helper()
	return nodetest.Tool(t, filepath.Join(q.root, tooling, "qualify.mjs"), scripttest.Script{Args: args, Tools: map[string]func(scripttest.Call) scripttest.Reply{
		"go": func(call scripttest.Call) scripttest.Reply {
			if output := call.Flag("-o"); output != "" {
				nodetest.Write(t, output, strings.Join([]string{call.Getenv("GOOS"), call.Getenv("GOARCH"), call.Getenv("CGO_ENABLED"), call.Flag("-C")}, " "), 0o700)
				return scripttest.Reply{}
			}
			if !call.Has("run ./cmd/qualify-store-catalog emit-ddl " + q.checkout) {
				return scripttest.Fail("unexpected go command")
			}
			return scripttest.Out(nativeSchemas)
		},
		"gcloud": func(call scripttest.Call) scripttest.Reply {
			if call.Has("submit") {
				return scripttest.Out("build-1\n")
			}
			return scripttest.Out(q.statuses(call.Args[2]) + "\thttps://logs.example/" + call.Args[2] + "\n")
		},
	}})
}

type submission struct {
	Directory     string
	Substitutions map[string]string
	Command       []string
}

func TestQualifiesTheExactBuildWithEverythingItsStepsRead(t *testing.T) {
	t.Parallel()
	q := qualifying(t)
	postgres := []string{"postgres", "--checkout=" + q.checkout, "--source-sha=" + q.commit, "--previous-object=openclaw-fork-12345678.tgz#42", "--previous-sha=" + strings.Repeat("c", 40)}
	installer := []string{"installer", "--from-pin", "--version=" + version, "--source-sha=" + q.commit}
	nodetest.Git(t, q.root, "init", "-q")
	nodetest.Write(t, filepath.Join(q.root, ".gitignore"), "node_modules\n", 0o600)
	nodetest.Git(t, q.root, "add", "-A")
	nodetest.Git(t, q.root, "commit", "-qm", "cloud")
	cloudCommit := nodetest.Git(t, q.root, "rev-parse", "HEAD")
	pinned := map[string]string{"_NEW_OBJECT": "openclaw-fork-aaaaaaaa.tgz", "_NEW_SHA256": hash("a"), "_PREVIOUS_OBJECT": "openclaw-fork-12345678.tgz#42"}
	for name, test := range map[string]struct {
		args          []string
		substitutions map[string]string
		files         []string
	}{
		"installer": {installer, map[string]string{"_OPENCLAW_SHA256": hash("a"), "_MATTERMOST_SHA256": hash("b"), "_VERSION": version}, []string{".dockerignore", "gateway/Dockerfile.base"}},
		"postgres":  {postgres, pinned, []string{"native-ddl.json", "core/go/go.mod", "fleet-controller/go/catalogs/builder-state-routines.json", "fleet-controller/go/catalogs/agent-store-routines.json", tooling + "/current.json", "fleet-controller/go/cmd/qualify-store-catalog/main.go", "gateway/openclaw.isolated.template.json"}},
		"images":    {[]string{"images"}, map[string]string{"_CLOUD_SHA": cloudCommit}, []string{"gateway/Dockerfile", "scripts/../package.json"}},
	} {
		t.Run(name, func(t *testing.T) {
			result := q.run(t, append(slices.Clone(test.args), "--dry-run")...).Succeeded(t)
			result.Never(t, "gcloud")
			submitted := nodetest.Decode[submission](t, result.Stdout)
			test.substitutions["_SOURCE_SHA"] = q.commit
			for key, want := range test.substitutions {
				if submitted.Substitutions[key] != want {
					t.Errorf("%s is %q, want %q", key, submitted.Substitutions[key], want)
				}
			}
			command := strings.Join(submitted.Command, " ")
			for _, want := range []string{"--service-account=projects/octogee/serviceAccounts/octogee-ci-build@", "/" + q.commit[:12] + "/" + name, "_SOURCE_SHA=" + q.commit} {
				if !strings.Contains(command, want) {
					t.Errorf("the submission lacks %s: %s", want, command)
				}
			}
			for _, file := range append(test.files, tooling+"/qualify/"+name+".cloudbuild.yaml") {
				if !exists(filepath.Join(submitted.Directory, file)) {
					t.Errorf("the bundle lacks %s", file)
				}
			}
			if name == "postgres" {
				if ddl := nodetest.Read(t, filepath.Join(submitted.Directory, "native-ddl.json")); ddl != nativeSchemas {
					t.Errorf("the bundle carries the DDL %s", ddl)
				}
				const tests = "gateway-supervisor/go/internal/runtimerestore"
				if built := nodetest.Read(t, filepath.Join(submitted.Directory, tests, "native.test")); !strings.HasPrefix(built, "linux amd64 0 ") || !strings.HasSuffix(built, filepath.Join(filepath.Base(q.root), tests)) {
					t.Errorf("the bundle carries tests built as %q", built)
				}
			}
		})
	}
	nodetest.Write(t, filepath.Join(q.root, "package.json"), "{}", 0o600)
	q.run(t, "images").Refused(t, "must be clean").Never(t, "gcloud")
	nodetest.Write(t, filepath.Join(q.checkout, "package.json"), "{}", 0o600)
	q.run(t, postgres...).Refused(t, "with uncommitted changes").Never(t, "gcloud")
}

func TestRefusesToQualifyAnotherBuild(t *testing.T) {
	t.Parallel()
	q := qualifying(t)
	other := strings.Repeat("b", 40)
	built := func(commit string) string {
		return "--root=" + nodetest.File(t, "openclaw.tgz", archive(t, member{name: "package/dist/build-info.json", content: `{"commit":"` + commit + `"}`}, member{name: "package/package.json", content: `{"version":"` + version + `"}`}))
	}
	source, checkout := "--source-sha="+q.commit, "--checkout="+q.checkout
	for name, test := range map[string]struct {
		args   []string
		reason string
	}{
		"unknown command":     {[]string{"deploy"}, "Usage:"},
		"other pin":           {[]string{"installer", "--from-pin", "--version=1", "--source-sha=" + other}, "not --source-sha"},
		"other archive":       {[]string{"installer", built(other), source}, "was built from " + other},
		"pin and archive":     {[]string{"installer", "--from-pin", built(q.commit), source}, "cannot be combined"},
		"other checkout":      {[]string{"postgres", built(other), checkout, "--source-sha=" + other}, "must be clean at --source-sha " + other},
		"no plugin archive":   {[]string{"installer", built(q.commit), source}, "--mattermost must name an existing file"},
		"no version":          {[]string{"installer", "--from-pin", source}, "package version is required"},
		"mutable predecessor": {[]string{"postgres", checkout, source, "--previous-object=openclaw-fork-12345678.tgz", "--previous-sha=" + other}, "<generation>"},
		"short predecessor":   {[]string{"postgres", checkout, source, "--previous-object=openclaw-fork-12345678.tgz#42", "--previous-sha=abc"}, "--previous-sha must be a full"},
	} {
		t.Run(name, func(t *testing.T) { q.run(t, test.args...).Refused(t, test.reason).Never(t, "gcloud") })
	}
}

func TestReportsHowAQualificationEnded(t *testing.T) {
	t.Parallel()
	q := qualifying(t)
	installer := []string{"installer", "--from-pin", "--version=" + version, "--source-sha=" + q.commit}
	if result := q.run(t, append(installer, "--async")...).Succeeded(t); !strings.Contains(result.Stdout, `"id": "build-1"`) || len(result.Matching("builds submit", "--async")) != 1 {
		t.Errorf("an asynchronous submission printed %s", result.Stdout)
	}
	q.run(t, "wait", "one", "two").Succeeded(t)
	q.statuses = func(id string) string {
		return map[string]string{"one": "SUCCESS", "two": "TIMEOUT", "three": "FAILURE"}[id]
	}
	result := q.run(t, "wait", "one", "two", "three").Refused(t, "Cloud Build two ended TIMEOUT: https://console.cloud.google.com/", "Cloud Build three ended FAILURE")
	if strings.Contains(result.Stderr, "Cloud Build one ") {
		t.Error("a passing build was reported as failed")
	}
}
