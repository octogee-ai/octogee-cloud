package openclaw

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

func TestAppliesCarryPatchesInOrderAndOnlyOnce(t *testing.T) {
	t.Parallel()
	source := map[string]string{"a.txt": "a\n", "b.txt": "b\n"}
	patch := func(file, to string) string {
		root, _ := repository(t, source)
		nodetest.Write(t, filepath.Join(root, file), to, 0o600)
		return nodetest.Git(t, root, "diff") + "\n"
	}
	patches, record := t.TempDir(), filepath.Join(t.TempDir(), "record.json")
	first, second := patch("b.txt", "B\n"), patch("a.txt", "A\n")
	nodetest.Write(t, filepath.Join(patches, "0002-second.patch"), second, 0o600)
	nodetest.Write(t, filepath.Join(patches, "0001-first.patch"), first, 0o600)
	checkout, _ := repository(t, source)
	contents := func() string {
		return nodetest.Read(t, filepath.Join(checkout, "a.txt")) + nodetest.Read(t, filepath.Join(checkout, "b.txt"))
	}
	apply := func(args ...string) scripttest.Result {
		return nodetest.Tool(t, tooling+"/aot/apply-carry-patches.mjs", scripttest.Script{Args: append([]string{"--checkout=" + checkout, "--patches-dir=" + patches, "--record=" + record}, args...)})
	}
	for _, step := range []struct {
		status, want string
		args         []string
	}{{"would-apply", "a\nb\n", []string{"--dry-run"}}, {"applied", "A\nB\n", nil}, {"already-applied", "A\nB\n", nil}} {
		out := apply(step.args...).Succeeded(t).Stdout
		if out != "["+step.status+"] 0001-first.patch\n["+step.status+"] 0002-second.patch\n" || contents() != step.want {
			t.Errorf("%s printed %q and left %q", step.status, out, contents())
		}
		if step.args != nil && exists(record) {
			t.Error("a dry run recorded patches")
		}
	}
	if got := nodetest.Decode[map[string]string](t, nodetest.Read(t, record)); got["0001-first.patch"] != hash(first) || got["0002-second.patch"] != hash(second) {
		t.Errorf("recorded %v", got)
	}
	nodetest.Write(t, filepath.Join(checkout, "b.txt"), "another\n", 0o600)
	apply().Refused(t, "0001-first.patch")
}

type native struct {
	manifest, support object
	members           []member
	inventory         map[string]string
	args              []string
}

func TestAcceptsOnlyAnIntactNativeArchive(t *testing.T) {
	t.Parallel()
	const compiler = "323303f7f3d43ff465f76d452a6a3a4a95c1493f76a4441b3f819f9a4e197f63"
	commit := strings.Repeat("a", 40)
	verify := func(t *testing.T, change func(*native)) scripttest.Result {
		t.Helper()
		executable, entry := "#!/bin/sh\n", "export const ok = true;\n"
		build := func() object {
			return object{"id": hash("1"), "pluginSetSha256": hash("2"), "moduleGraphSha256": hash("3")}
		}
		fixture := native{
			support: object{"build": build()},
			manifest: object{
				"mode": "aot", "target": object{"platform": "linux", "arch": "x64"}, "openclaw": object{"commit": commit, "version": version},
				"carryPatches": object{"0001-first.patch": hash("patch")}, "bun": object{"executableSha256": compiler}, "build": build(),
				"plugins":    object{"embedded": []string{"codex", "mattermost"}},
				"executable": object{"sizeBytes": len(executable), "sha256": hash(executable)},
				"runtime":    object{"symlinkCount": 0, "sizeBytes": len(entry), "fileCount": 1, "sha256": hash("dist/entry.js\x00file\x00" + hash(entry) + "\n")},
			},
			members:   []member{{"openclaw", executable, 0o755}, {"runtime/dist/entry.js", entry, 0o644}},
			inventory: map[string]string{"openclaw": hash(executable), "runtime/dist/entry.js": hash(entry)},
		}
		change(&fixture)
		manifest := nodetest.JSON(t, fixture.manifest)
		fixture.inventory["manifest.json"] = hash(manifest)
		lines := func(entries map[string]string) string {
			var text string
			for name, digest := range entries {
				text += digest + "  " + name + "\n"
			}
			return text
		}
		directory, sums := t.TempDir(), map[string]string{}
		for name, content := range map[string]string{
			"manifest.json": manifest, "support-manifest.json": nodetest.JSON(t, fixture.support), "runtime-checksums.sha256": lines(fixture.inventory),
			"openclaw-aot-linux-x64.tar.gz": archive(t, append(fixture.members, member{name: "manifest.json", content: manifest})...),
		} {
			nodetest.Write(t, filepath.Join(directory, name), content, 0o600)
			sums[name] = hash(content)
		}
		nodetest.Write(t, filepath.Join(directory, "SHA256SUMS"), lines(sums), 0o600)
		return nodetest.Tool(t, tooling+"/aot/verify-aot-archive.mjs", scripttest.Script{Args: append([]string{
			"--dir=" + directory, "--plugins-file=" + nodetest.File(t, "plugins.txt", "# closure\nmattermost\ncodex\n"), "--source-sha=" + commit, "--bun-sha256=" + compiler,
		}, fixture.args...)})
	}
	verify(t, func(*native) {}).Succeeded(t)
	for name, test := range map[string]struct {
		change func(*native)
		reason string
	}{
		"other archive":       {func(n *native) { n.args = []string{"--expected-sha256=" + hash("other")} }, "pinned archive SHA-256 mismatch"},
		"other source":        {func(n *native) { n.manifest["openclaw"] = object{"commit": strings.Repeat("b", 40)} }, "does not match expected"},
		"other compiler":      {func(n *native) { n.manifest["bun"] = object{"executableSha256": hash("bun")} }, "compiler sha256"},
		"other platform":      {func(n *native) { n.manifest["target"] = object{"platform": "darwin", "arch": "x64"} }, "unexpected target"},
		"interpreted build":   {func(n *native) { n.manifest["mode"] = "node" }, "manifest.mode"},
		"missing plugin":      {func(n *native) { n.manifest["plugins"] = object{"embedded": []string{"codex"}} }, "missing: [mattermost]"},
		"no patch record":     {func(n *native) { delete(n.manifest, "carryPatches") }, "carryPatches"},
		"support mismatch":    {func(n *native) { n.support["build"].(object)["id"] = hash("other") }, "support-manifest.json mismatch"},
		"tampered runtime":    {func(n *native) { n.members[1].content = "export const ok = fail;\n" }, "archive inventory mismatch for runtime/dist/entry.js"},
		"unlisted file":       {func(n *native) { n.members = append(n.members, member{name: "runtime/extra.js", content: "x"}) }, "archive file count"},
		"file outside":        {func(n *native) { n.members = append(n.members, member{name: "runtime/../../escape", content: "x"}) }, "unsafe archive path"},
		"not executable":      {func(n *native) { n.members[0].mode = 0o644 }, "not executable"},
		"other runtime total": {func(n *native) { n.manifest["runtime"].(object)["sha256"] = hash("other") }, "runtime tree SHA-256 mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			verify(t, test.change).Refused(t, test.reason)
		})
	}
}
