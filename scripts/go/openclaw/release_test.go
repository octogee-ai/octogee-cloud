package openclaw

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type (
	object = map[string]any
	member struct {
		name, content string
		mode          int64
	}
)

const (
	tooling = "gateway/openclaw-tarball"
	pinFile = tooling + "/current.json"
	bucket  = "gs://octogee-openclaw-fork/"
	mirror  = "https://github.com/ceckert/openclaw/releases/download/"
	version = "2026.12.20"
	fetches = `import { existsSync, readFileSync } from "node:fs";
globalThis.fetch = async url => {
  const file = process.env.MIRROR + "/" + String(url).slice("https://github.com/".length);
  return existsSync(file) ? new Response(readFileSync(file)) : new Response("", { status: 404 });
};`
)

func hash(content string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(content))) }

func archive(t *testing.T, members ...member) string {
	t.Helper()
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	writer := tar.NewWriter(compressed)
	for _, member := range members {
		if member.mode == 0 {
			member.mode = 0o644
		}
		if err := writer.WriteHeader(&tar.Header{Name: member.name, Mode: member.mode, Size: int64(len(member.content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(member.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.String()
}

func copyTree(t *testing.T, root string, paths ...string) {
	t.Helper()
	for _, path := range paths {
		err := filepath.WalkDir(scripttest.Path(path), func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() && (entry.Name() == "node_modules" || entry.Name() == "dist") {
				return filepath.SkipDir
			}
			relative, err := filepath.Rel(scripttest.Path(), file)
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			nodetest.Write(t, filepath.Join(root, relative), nodetest.Read(t, file), 0o700)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func repository(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	root := t.TempDir()
	for path, content := range files {
		nodetest.Write(t, filepath.Join(root, path), content, 0o600)
	}
	nodetest.Git(t, root, "init", "-q")
	nodetest.Git(t, root, "add", "-A")
	nodetest.Git(t, root, "commit", "-qm", "source")
	return root, nodetest.Git(t, root, "rev-parse", "HEAD")
}

func carryPatches(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob(scripttest.Path(tooling, "aot/patches/*.patch"))
	if err != nil || len(files) == 0 {
		t.Fatal("no carry patches", err)
	}
	digests := map[string]string{}
	for _, file := range files {
		digests[filepath.Base(file)] = hash(nodetest.Read(t, file))
	}
	return digests
}

func TestThePinnedBuildCarriesThePatchesOfThisCheckout(t *testing.T) {
	t.Parallel()
	pin := nodetest.Decode[struct{ AotCarryPatches map[string]string }](t, nodetest.Read(t, scripttest.Path(pinFile)))
	if got, want := nodetest.JSON(t, pin.AotCarryPatches), nodetest.JSON(t, carryPatches(t)); got != want {
		t.Errorf("the pinned build carries %s, this checkout %s", got, want)
	}
}

type build struct {
	root, mattermost, aot string
	manifest              object
	pluginCommit          string
	pluginVersion         string
	stale, dirty          bool
}

type cloud struct {
	args     []string
	stored   map[string]string
	existing string
	broken   string
	slow     string
	catalog  string
}

type publication struct {
	scripttest.Result
	commit, pin string
	files       map[string]string
	// again publishes the same build to the same storage, with this description of the mirror release.
	again func(existing string) publication
}

func publish(t *testing.T, change func(*build, *cloud)) publication {
	t.Helper()
	root := t.TempDir()
	copyTree(t, root, tooling)
	before := nodetest.Read(t, filepath.Join(root, pinFile))
	checkout, commit := repository(t, map[string]string{".gitignore": "dist\n", "package.json": "{}"})
	source := build{pluginCommit: commit, pluginVersion: version, manifest: object{"mode": "aot", "openclaw": object{"commit": commit, "version": version}, "carryPatches": carryPatches(t)}}
	remote := cloud{catalog: `echo "{\"arguments\":\"$*\"}"`, stored: map[string]string{}}
	change(&source, &remote)
	info := func(sha string) string { return nodetest.JSON(t, object{"commit": sha}) }
	built := commit
	if source.stale {
		built = strings.Repeat("b", 40)
	}
	nodetest.Write(t, filepath.Join(checkout, "dist/build-info.json"), info(built), 0o600)
	if source.dirty {
		nodetest.Write(t, filepath.Join(checkout, "package.json"), `{"changed":true}`, 0o600)
	}
	nodetest.Write(t, filepath.Join(root, "scripts/ops/refresh-models.sh"), "#!/bin/sh\n"+remote.catalog, 0o700)

	packed := func(sha, version string) string {
		return archive(t, member{name: "package/dist/build-info.json", content: info(sha)}, member{name: "package/package.json", content: nodetest.JSON(t, object{"version": version})})
	}
	source.root, source.mattermost, source.aot = packed(commit, version), packed(source.pluginCommit, source.pluginVersion), archive(t, member{name: "manifest.json", content: nodetest.JSON(t, source.manifest)})
	files, args := map[string]string{}, []string{"--checkout=" + checkout, "--release-tag=gateway-test"}
	for kind, content := range map[string]string{"root": source.root, "mattermost": source.mattermost, "aot": source.aot} {
		prefix := map[string]string{"root": "openclaw-fork", "mattermost": "openclaw-mattermost", "aot": "openclaw-aot"}[kind]
		files[kind] = prefix + "-" + hash(content)[:8] + ".tgz"
		args = append(args, "--"+kind+"="+nodetest.File(t, kind+".tgz", content))
	}
	objects, releases := t.TempDir(), t.TempDir()
	for kind, content := range remote.stored {
		nodetest.Write(t, filepath.Join(objects, files[kind]), content, 0o600)
	}
	stage := func(from string) {
		content := nodetest.Read(t, from)
		if remote.broken != "" && strings.HasPrefix(filepath.Base(from), remote.broken) {
			content = "corrupt"
		}
		nodetest.Write(t, filepath.Join(releases, "ceckert/openclaw/releases/download/gateway-test", filepath.Base(from)), content, 0o600)
	}
	if remote.existing != "" {
		for kind, content := range map[string]string{"root": source.root, "mattermost": source.mattermost, "aot": source.aot} {
			stage(nodetest.File(t, files[kind], content))
		}
	}
	script := scripttest.Script{
		Args: append(args, remote.args...),
		Env:  map[string]string{"MIRROR": releases, "NODE_OPTIONS": nodetest.Preload(t, fetches)},
		Tools: map[string]func(scripttest.Call) scripttest.Reply{
			"gcloud": func(call scripttest.Call) scripttest.Reply {
				last := call.Args[len(call.Args)-1]
				if call.Has("describe") {
					if remote.slow != "" && strings.Contains(call.String(), files[remote.slow]) {
						time.Sleep(300 * time.Millisecond)
					}
					if _, err := os.Stat(filepath.Join(objects, strings.TrimPrefix(call.Args[3], bucket))); err != nil {
						return scripttest.Fail("not found")
					}
					return scripttest.Out(`{"generation":"17"}`)
				}
				if name, upload := strings.CutPrefix(last, bucket); upload {
					nodetest.Write(t, filepath.Join(objects, name), nodetest.Read(t, call.Args[len(call.Args)-2]), 0o600)
					return scripttest.Reply{}
				}
				name, pinned := strings.CutSuffix(strings.TrimPrefix(call.Args[2], bucket), "#17")
				if !pinned {
					return scripttest.Fail("read without a generation")
				}
				nodetest.Write(t, last, nodetest.Read(t, filepath.Join(objects, name)), 0o600)
				return scripttest.Reply{}
			},
			"gh": func(call scripttest.Call) scripttest.Reply {
				if call.Has("view") {
					if remote.existing == "" {
						return scripttest.Fail("release not found")
					}
					return scripttest.Out(strings.ReplaceAll(remote.existing, "COMMIT", commit))
				}
				for _, argument := range call.Args {
					if strings.HasSuffix(argument, ".tgz") {
						stage(argument)
					}
				}
				return scripttest.Reply{}
			},
		},
	}
	var run func() publication
	run = func() publication {
		nodetest.Write(t, filepath.Join(root, pinFile), before, 0o600)
		result := nodetest.Tool(t, filepath.Join(root, tooling, "publish.mjs"), script)
		pin := nodetest.Read(t, filepath.Join(root, pinFile))
		if pin == before {
			pin = ""
		}
		return publication{result, commit, pin, files, func(existing string) publication {
			remote.existing = existing
			return run()
		}}
	}
	return run()
}

func TestPublishesABuildOnceAndPinsWhatTheMirrorServes(t *testing.T) {
	t.Parallel()
	aot := func(_ *build, remote *cloud) { remote.args = []string{"--runtime-mode=bun-aot"} }
	published := publish(t, aot)
	published.Succeeded(t)
	pin := nodetest.Decode[map[string]any](t, published.pin)
	for field, want := range map[string]any{
		"sourceSha": published.commit, "openclawObject": published.files["root"], "mattermostObject": published.files["mattermost"], "aotObject": published.files["aot"],
		"runtimeMode": "bun-aot", "releaseRepository": "ceckert/openclaw", "releaseTag": "gateway-test",
	} {
		if pin[field] != want {
			t.Errorf("the pin sets %s to %v, want %v", field, pin[field], want)
		}
	}
	if nodetest.JSON(t, pin["aotCarryPatches"]) != nodetest.JSON(t, carryPatches(t)) {
		t.Error("the pin does not record the carry patches")
	}
	if !regexp.MustCompile(`"arguments": "--json --openclaw-checkout=/\S+ --today=\d{4}-\d\d-\d\d"`).MatchString(published.Stdout) {
		t.Errorf("the model catalog was not refreshed from this checkout: %s", published.Stdout)
	}
	uploaded := func(from publication, name string) []scripttest.Call {
		return slices.DeleteFunc(from.Matching("storage cp"), func(call scripttest.Call) bool { return !strings.HasSuffix(call.String(), " "+bucket+name) })
	}
	for _, name := range published.files {
		uploads := uploaded(published, name)
		if len(uploads) != 1 || !uploads[0].Has("--if-generation-match=0") {
			t.Errorf("%s was not written once: %v", name, uploads)
		}
		if !strings.Contains(published.Stdout, mirror+"gateway-test/"+name) {
			t.Errorf("the evidence does not name the mirrored %s", name)
		}
	}
	if created := published.Matching("gh release create gateway-test", "--target "+published.commit, "--prerelease"); len(created) != 1 {
		t.Errorf("the mirror release was created %d times", len(created))
	}

	again := published.again(`{"targetCommitish":"COMMIT","isPrerelease":true}`)
	if again.Succeeded(t).Never(t, "release create"); again.pin != published.pin {
		t.Errorf("the second run pinned %s, the first %s", again.pin, published.pin)
	}
	for _, name := range again.files {
		if uploads := uploaded(again, name); len(uploads) != 0 {
			t.Errorf("%s was written again: %v", name, uploads)
		}
	}
}

func TestReportsAModelCatalogFailureAfterPinning(t *testing.T) {
	t.Parallel()
	failed := publish(t, func(_ *build, remote *cloud) { remote.catalog = "echo offline >&2; exit 1" })
	failed.Refused(t, "model catalog refresh failed")
	if failed.pin == "" || !strings.Contains(failed.Stdout, failed.files["root"]) {
		t.Error("the release evidence was lost")
	}
	publish(t, func(_ *build, remote *cloud) {
		remote.catalog = "exit 1"
		remote.args = []string{"--skip-model-catalog"}
	}).Succeeded(t)
}

func TestPinsNothingItCouldNotProve(t *testing.T) {
	t.Parallel()
	other := strings.Repeat("b", 40)
	for name, test := range map[string]struct {
		change func(*build, *cloud)
		reason string
		writes bool
	}{
		"dirty checkout":          {func(b *build, _ *cloud) { b.dirty = true }, "must be clean", false},
		"stale build":             {func(b *build, _ *cloud) { b.stale = true }, "dist/build-info.json was built from", false},
		"plugin of other commit":  {func(b *build, _ *cloud) { b.pluginCommit = other }, "was built from " + other, false},
		"plugin of other version": {func(b *build, _ *cloud) { b.pluginVersion = "2026.1.1" }, "not the root package version", false},
		"native of other commit":  {func(b *build, _ *cloud) { b.manifest["openclaw"] = object{"commit": other, "version": version} }, "was built from " + other, false},
		"native of other mode":    {func(b *build, _ *cloud) { b.manifest["mode"] = "node" }, `expected "aot"`, false},
		"unrecorded patches":      {func(b *build, _ *cloud) { delete(b.manifest, "carryPatches") }, "does not record its carry patches", false},
		"other patches":           {func(b *build, _ *cloud) { b.manifest["carryPatches"] = map[string]string{"0001-gone.patch": hash("")} }, "0001-gone.patch", false},
		"unknown runtime":         {func(_ *build, c *cloud) { c.args = []string{"--runtime-mode=deno"} }, "Unsupported OpenClaw runtime mode", false},
		"retired node runtime":    {func(_ *build, c *cloud) { c.args = []string{"--runtime-mode=node"} }, "Unsupported OpenClaw runtime mode", false},
		"no native archive":       {func(_ *build, c *cloud) { c.args = []string{"--runtime-mode=bun-aot", "--aot="} }, "--aot is required", false},
		"object already taken":    {func(_ *build, c *cloud) { c.stored["root"] = "another build" }, "never overwrite it", true},
		"mirror serves another":   {func(_ *build, c *cloud) { c.broken = "openclaw-mattermost" }, "Mirror asset", true},
		"release of other commit": {func(_ *build, c *cloud) { c.existing = `{"targetCommitish":"` + other + `","isPrerelease":true}` }, "targets " + other, true},
		"release already final":   {func(_ *build, c *cloud) { c.existing = `{"targetCommitish":"COMMIT","isPrerelease":false}` }, "is not a prerelease", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := publish(t, test.change)
			result.Refused(t, test.reason)
			if result.pin != "" {
				t.Errorf("a refused build was pinned: %s", result.pin)
			}
			if !test.writes {
				result.Never(t, "storage cp")
			}
		})
	}
}

func TestARefusedPublicationEndsTheOthersBeforeItReports(t *testing.T) {
	refused := publish(t, func(_ *build, remote *cloud) {
		remote.stored["root"] = "another build"
		remote.slow = "aot"
	})
	refused.Refused(t, "never overwrite it")
	if checked := refused.Matching("storage cp", bucket+refused.files["aot"]+"#17"); len(checked) != 1 {
		t.Error("the command reported failure while another object was still being published")
	}
}

func TestStagesOnlyTheReleaseThePinNames(t *testing.T) {
	t.Parallel()
	contents := map[string]string{"openclaw": "node package", "mattermost": "plugin package", "aot": "native package"}
	stage := func(t *testing.T, runtime string, change func(object, map[string]string)) (scripttest.Result, string) {
		pin, served := object{"releaseRepository": "ceckert/openclaw", "releaseTag": "gateway-test"}, map[string]string{}
		for kind, content := range contents {
			pin[kind+"Object"], pin[kind+"Sha256"] = kind+"-"+hash(content)[:8]+".tgz", hash(content)
			served[kind] = content
		}
		change(pin, served)
		root, releases, out := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "stage")
		nodetest.Write(t, filepath.Join(root, "fetch-release.mjs"), nodetest.Read(t, scripttest.Path(tooling, "fetch-release.mjs")), 0o600)
		nodetest.Write(t, filepath.Join(root, "current.json"), nodetest.JSON(t, pin), 0o600)
		for kind, content := range served {
			nodetest.Write(t, filepath.Join(releases, "ceckert/openclaw/releases/download/gateway-test", kind+"-"+hash(contents[kind])[:8]+".tgz"), content, 0o600)
		}
		return nodetest.Tool(t, filepath.Join(root, "fetch-release.mjs"), scripttest.Script{
			Args: []string{"--to=" + out, "--runtime=" + runtime}, Env: map[string]string{"MIRROR": releases, "NODE_OPTIONS": nodetest.Preload(t, fetches)},
		}), out
	}
	unchanged := func(object, map[string]string) {}
	files := map[string]string{"openclaw": "openclaw-fork.tgz", "mattermost": "openclaw-mattermost-fork.tgz", "aot": "openclaw-aot.tgz"}
	kinds := []string{"openclaw", "mattermost", "aot"}
	result, out := stage(t, "bun-aot", unchanged)
	result.Succeeded(t)
	if entries, _ := os.ReadDir(out); len(entries) != len(kinds) {
		t.Errorf("bun-aot staged %v", entries)
	}
	for _, kind := range kinds {
		if got := nodetest.Read(t, filepath.Join(out, files[kind])); got != contents[kind] {
			t.Errorf("bun-aot staged %q as %s", got, files[kind])
		}
	}
	for name, test := range map[string]struct {
		runtime string
		change  func(object, map[string]string)
		reason  string
	}{
		"replaced asset":        {"bun-aot", func(_ object, served map[string]string) { served["openclaw"] = "tampered" }, "but the pin requires"},
		"replaced native asset": {"bun-aot", func(_ object, served map[string]string) { served["aot"] = "tampered" }, "but the pin requires"},
		"missing asset":         {"bun-aot", func(_ object, served map[string]string) { delete(served, "aot") }, "returned 404"},
		"short digest":          {"bun-aot", func(pin object, _ map[string]string) { pin["openclawSha256"] = "abc" }, "no full sha256"},
		"name of another":       {"bun-aot", func(pin object, _ map[string]string) { pin["openclawObject"] = "openclaw-00000000.tgz" }, "does not match its object name"},
		"no repository":         {"bun-aot", func(pin object, _ map[string]string) { delete(pin, "releaseRepository") }, "no release repository"},
		"no native object":      {"bun-aot", func(pin object, _ map[string]string) { delete(pin, "aotSha256") }, "no full sha256"},
		"retired node runtime":  {"node", unchanged, "Unsupported OpenClaw runtime mode"},
		"unknown runtime":       {"deno", unchanged, "Unsupported OpenClaw runtime mode"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result, out := stage(t, test.runtime, test.change)
			result.Refused(t, test.reason)
			if exists(filepath.Join(out, files["aot"])) || name == "replaced asset" && exists(filepath.Join(out, files["openclaw"])) {
				t.Error("an unproven archive was staged")
			}
		})
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
