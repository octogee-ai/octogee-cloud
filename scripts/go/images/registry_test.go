package images

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type published struct {
	SHA, Registry, Source string
	Images                map[string]struct {
		Image, Tag, Digest string
		Platforms          map[string]string
	}
}

func cloud(t *testing.T, docker func(scripttest.Call) scripttest.Reply, args ...string) scripttest.Result {
	t.Helper()
	return nodetest.Tool(t, cloudTool, scripttest.Script{Args: args, Tools: map[string]func(scripttest.Call) scripttest.Reply{"docker": docker}})
}

func untouched(scripttest.Call) scripttest.Reply { return scripttest.Fail("no registry") }

func everyImage() []string { return append([]string{builder}, everyArch...) }

func TestRecordsTheDigestOfEveryPushedImage(t *testing.T) {
	t.Parallel()
	metadata := map[string]any{}
	want := map[string]string{}
	for _, name := range everyImage() {
		metadata[name], want[name] = map[string]string{"containerimage.digest": digest("1")}, digest("1")
	}
	record := func() scripttest.Result {
		return cloud(t, untouched, "digests", "--platform=linux/amd64", "--metadata="+nodetest.File(t, "metadata.json", nodetest.JSON(t, metadata)))
	}
	if got := nodetest.Decode[struct {
		Platform string
		Images   map[string]string
	}](t, record().Succeeded(t).Stdout); got.Platform != "linux/amd64" || nodetest.JSON(t, got.Images) != nodetest.JSON(t, want) {
		t.Errorf("recorded %+v", got)
	}
	metadata["llm-broker"] = map[string]string{"containerimage.digest": "latest"}
	record().Refused(t, "No pushed digest for llm-broker")
}

func TestPublishesOneIndexPerImageAndNamesItsDigest(t *testing.T) {
	t.Parallel()
	digests := map[string]string{}
	for _, name := range everyImage() {
		digests[name] = digest("1")
	}
	directory := t.TempDir()
	write := func(platform string) {
		nodetest.Write(t, filepath.Join(directory, strings.ReplaceAll(platform, "/", "-")+".json"), nodetest.JSON(t, map[string]any{"platform": platform, "images": digests}), 0o600)
	}
	publish := func(index string) scripttest.Result {
		return cloud(t, func(call scripttest.Call) scripttest.Reply {
			if call.Has("inspect") {
				return scripttest.Out(`{"digest":"` + index + `"}`)
			}
			return scripttest.Reply{}
		}, "publish", "--registry="+registry, "--sha="+commit, "--digests="+directory)
	}
	publish(digest("2")).Refused(t, "Missing linux/amd64 digests")
	write("linux/amd64")
	result := publish(digest("2")).Succeeded(t)
	manifest := nodetest.Decode[published](t, result.Stdout)
	if manifest.SHA != commit || manifest.Registry != registry || manifest.Source != source || len(manifest.Images) != len(digests) {
		t.Errorf("the manifest describes %+v", manifest)
	}
	for _, name := range everyImage() {
		reference := registry + "/" + name
		creates := result.Matching("imagetools create", "--tag="+reference+":"+commit)
		if len(creates) != 1 || !creates[0].Has("--tag="+reference+":aaaaaaa", reference+"@"+digest("1")) {
			t.Errorf("%s was tagged by %v", name, creates)
		}
		image := manifest.Images[name]
		if image.Image != reference+"@"+digest("2") || image.Tag != reference+":"+commit || image.Digest != digest("2") || image.Platforms["linux/amd64"] != digest("1") {
			t.Errorf("the manifest records %s as %+v", name, image)
		}
	}
	publish("none").Refused(t, "No index digest")
	write("linux/arm64")
	publish(digest("2")).Refused(t, "Unexpected digest file")
}

func TestPublishesMergedLaneDigestsForOnePlatform(t *testing.T) {
	t.Parallel()
	workflow := nodetest.Read(t, scripttest.Path(".github/workflows/build-main-images.yml"))
	var lanes [][]string
	for _, line := range strings.Split(workflow, "\n") {
		if list, ok := strings.CutPrefix(strings.TrimSpace(line), "images: "); ok {
			lanes = append(lanes, strings.Split(strings.TrimSpace(list), ","))
		}
	}
	if len(lanes) != 2 {
		t.Fatalf("build-main-images.yml defines %d image lanes, want 2", len(lanes))
	}
	var partitioned []string
	expected := map[string]string{}
	directory := t.TempDir()
	seq := 0
	for i, names := range lanes {
		partitioned = append(partitioned, names...)
		laneDigests := map[string]string{}
		for _, name := range names {
			seq++
			d := digest(strconv.FormatInt(int64(seq), 16))
			laneDigests[name] = d
			expected[name] = d
		}
		nodetest.Write(t, filepath.Join(directory, "amd64-lane-"+strconv.Itoa(i)+".json"), nodetest.JSON(t, map[string]any{"platform": "linux/amd64", "images": laneDigests}), 0o600)
	}
	wantImages := slices.Sorted(slices.Values(everyImage()))
	if got := slices.Sorted(slices.Values(partitioned)); !slices.Equal(got, wantImages) {
		t.Fatalf("build-main-images.yml lanes cover %q, want exact partition %q", got, wantImages)
	}
	publish := func() scripttest.Result {
		return cloud(t, func(call scripttest.Call) scripttest.Reply {
			if call.Has("inspect") {
				return scripttest.Out(`{"digest":"` + digest("f") + `"}`)
			}
			return scripttest.Reply{}
		}, "publish", "--registry="+registry, "--sha="+commit, "--digests="+directory)
	}
	result := publish().Succeeded(t)
	manifest := nodetest.Decode[published](t, result.Stdout)
	if len(manifest.Images) != len(everyImage()) {
		t.Errorf("merged manifest has %d images, want %d", len(manifest.Images), len(everyImage()))
	}
	for name, wantDigest := range expected {
		if got := manifest.Images[name].Platforms["linux/amd64"]; got != wantDigest {
			t.Errorf("%s published platform digest %q, want %q", name, got, wantDigest)
		}
		if len(result.Matching("imagetools create", registry+"/"+name+"@"+wantDigest)) != 1 {
			t.Errorf("%s was not tagged from its lane digest %s", name, wantDigest)
		}
	}
	nodetest.Write(t, filepath.Join(directory, "amd64-dup.json"), nodetest.JSON(t, map[string]any{"platform": "linux/amd64", "images": map[string]string{"gateway-edge": digest("3")}}), 0o600)
	publish().Refused(t, "Duplicate linux/amd64 digest for gateway-edge")
}

func TestInstallsThePublishedImagesOfACommit(t *testing.T) {
	t.Parallel()
	index := `{"manifests":[{"digest":"` + digest("3") + `","platform":{"os":"linux","architecture":"amd64"}}]}`
	from := func(command, answer, failure string, args ...string) scripttest.Result {
		return cloud(t, func(call scripttest.Call) scripttest.Reply {
			if call.Has("inspect") && failure != "" {
				return scripttest.Fail(failure)
			}
			return scripttest.Out(answer)
		}, append([]string{command, "--registry=" + registry, "--sha=" + commit, "--platform=linux/amd64", "--images=octogee-api,vm-bridge"}, args...)...)
	}
	manifest := func(commit string) string {
		platforms := map[string]any{"platforms": map[string]string{"linux/amd64": digest("4")}}
		return "--manifest=" + nodetest.File(t, "manifest.json", nodetest.JSON(t, map[string]any{"sha": commit, "registry": registry, "images": map[string]any{"octogee-api": platforms, "vm-bridge": platforms}}))
	}
	copied := from("copy", index, "", "--tag-prefix=localhost:5001/").Succeeded(t)
	for _, name := range []string{"octogee-api", "vm-bridge"} {
		if len(copied.Matching("imagetools create --prefer-index=false --tag=localhost:5001/"+name+":aaaaaaa "+registry+"/"+name+"@"+digest("3"))) != 1 {
			t.Errorf("%s was not copied by digest: %v", name, copied.Calls)
		}
	}
	resolved := from("resolve", "", "unreachable", manifest(commit)).Succeeded(t)
	if len(resolved.Calls) > 0 || strings.Count(resolved.Stdout, digest("4")) != 2 {
		t.Errorf("a given manifest was not used as is: %v\n%s", resolved.Calls, resolved.Stdout)
	}
	for name, test := range map[string]struct {
		result scripttest.Result
		reason string
	}{
		"commit never built":  {from("resolve", "", "ERROR: "+registry+"/octogee-api:"+commit+": not found"), "has no published images"},
		"registry down":       {from("resolve", "", "ERROR: denied"), "Could not read"},
		"other platform only": {from("resolve", `{"manifests":[]}`, ""), "has no linux/amd64 image"},
		"manifest of another": {from("resolve", "", "", manifest(strings.Repeat("b", 40))), "does not match"},
		"copy without prefix": {from("copy", index, ""), "tag prefix is required"},
	} {
		t.Run(name, func(t *testing.T) {
			test.result.Refused(t, test.reason)
			test.result.Never(t, "imagetools create")
		})
	}
}

func archive(t *testing.T, paths []string) string {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	for _, path := range paths {
		if err := writer.WriteHeader(&tar.Header{Name: path, Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.String()
}

func TestRefusesAnImageThatCarriesFilesFromElsewhere(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, path := range []string{"shared/types/user.ts", "platform-api/project-home/index.html", "gateway/extensions/platform/octogee-chat-tools"} {
		nodetest.Write(t, filepath.Join(root, path), "", 0o600)
	}
	digests := nodetest.File(t, "digests.json", nodetest.JSON(t, map[string]any{"platform": "linux/amd64", "images": map[string]string{"octogee-api": digest("1")}}))
	allowed := []string{
		"octogee/shared/dist/types/user.d.ts", "octogee/extensions/octogee-chat-tools/index.js", "workspace/platform-api/project-home/index.html",
		"app/node_modules/express/index.js", "usr/local/lib/product/x.js", "opt/openclaw-aot/runtime/dist/product/x.js", "usr/local/bin/octogee-gateway-edge",
	}
	refused := []string{
		"app/shared/dist/types/removed.js", "app/llm-broker/src/main.ts", "app/node_modules/@octogee/product-core/index.js", "octogee/extensions/octogee-board-tools/index.js",
		"octogee/scripts/product/lib/plans.ts", "workspace/platform-api/project-home/extra.css",
	}
	for _, listing := range []string{"export", "buildkit"} {
		t.Run(listing, func(t *testing.T) {
			t.Parallel()
			check := func(paths []string, fail string) scripttest.Result {
				args := []string{"tripwire", "--registry=" + registry, "--digests=" + digests, "--root=" + root}
				if listing == "buildkit" {
					args = append(args, "--buildkit")
				}
				return cloud(t, func(call scripttest.Call) scripttest.Reply {
					switch verb := call.Args[0]; {
					case verb == fail:
						return scripttest.Fail("docker stopped")
					case verb == "create":
						return scripttest.Out("container\n")
					case verb == "export":
						return scripttest.Out(archive(t, paths))
					case verb == "buildx":
						_, output, _ := strings.Cut(call.Flag("--output"), "dest=")
						nodetest.Write(t, filepath.Join(output, "paths.json"), nodetest.JSON(t, paths), 0o600)
					}
					return scripttest.Reply{}
				}, args...)
			}
			accepted := check(allowed, "").Succeeded(t)
			if !strings.Contains(accepted.Stdout, registry+"/octogee-api@"+digest("1")) || len(accepted.Matching(registry+"/octogee-api@"+digest("1"))) == 0 {
				t.Errorf("the pushed digest was not checked: %s", accepted.Stdout)
			}
			result := check(slices.Concat(allowed, refused), "").Refused(t, refused...)
			for _, path := range allowed {
				if strings.Contains(result.Stderr, path) {
					t.Errorf("%s was refused", path)
				}
			}
			check([]string{}, "").Refused(t, "lists no files")
			if listing == "export" {
				check(allowed, "export").Refused(t, "docker export")
				if len(check(allowed, "export").Matching("rm container")) != 1 {
					t.Error("the container was left behind")
				}
			} else {
				check(allowed, "buildx").Refused(t, "Listing")
			}
		})
	}
}

func TestWaitsForTheRegistryToShowWhatWasJustPushed(t *testing.T) {
	t.Parallel()
	image := registry + "/octogee-api"
	digests := nodetest.File(t, "digests.json", nodetest.JSON(t, map[string]any{"platform": "linux/amd64", "images": map[string]string{"octogee-api": digest("1")}}))
	pushed := t.TempDir()
	images := map[string]string{}
	for _, name := range everyImage() {
		images[name] = digest("1")
	}
	nodetest.Write(t, filepath.Join(pushed, "amd64.json"), nodetest.JSON(t, map[string]any{"platform": "linux/amd64", "images": images}), 0o600)
	missingImage := "ERROR: failed to build: failed to solve: failed to resolve source metadata for " + image + "@" + digest("1") + ": " + image + "@" + digest("1") + ": not found"
	missingLayer := "ERROR: target octogee-api: failed to solve: failed to compute cache key: failed to copy: httpReadSeeker: failed open: could not fetch content descriptor " + digest("2") + " (application/vnd.oci.image.layer.v1.tar+gzip) from remote: not found"
	rejectedCache := "ERROR: target octogee-api: failed to solve: error writing manifest blob: errors:\nunknown: blob unknown to registry - " + digest("2")
	bake := []string{"bake", "--file=bake.json", "--metadata-file=metadata.json"}
	listing := []string{"tripwire", "--registry=" + registry, "--digests=" + digests, "--buildkit"}
	publish := []string{"publish", "--registry=" + registry, "--sha=" + commit, "--digests=" + pushed}
	for name, test := range map[string]struct {
		args            []string
		lookup, failure string
		failures, tries int
		refused         string
	}{
		"image listed late":           {listing, "buildx build", missingImage, 2, 3, ""},
		"layer listed late":           {listing, "buildx build", missingLayer, 1, 2, ""},
		"cached layer readable late":  {bake, "buildx bake", missingLayer, 1, 2, ""},
		"cache saved late":            {bake, "buildx bake", rejectedCache, 1, 2, ""},
		"digest tagged late":          {publish, "imagetools create --tag=" + image + ":", "ERROR: " + image + "@" + digest("1") + ": not found", 1, 2, ""},
		"tag readable late":           {publish, "imagetools inspect " + image + ":", "ERROR: " + image + ":" + commit + ": not found", 1, 2, ""},
		"image never appears":         {listing, "buildx build", missingImage, 99, 5, "Listing " + image},
		"build never finds its cache": {bake, "buildx bake", missingLayer, 99, 5, "docker buildx bake"},
		"registry refuses":            {listing, "buildx build", "ERROR: failed to solve: 403 Forbidden", 99, 1, "Listing " + image},
		"build step fails":            {bake, "buildx bake", "#9 0.1 /bin/sh: tsc: not found\nERROR: target octogee-api: failed to solve: process \"/bin/sh -c tsc\" did not complete successfully: exit code: 127", 99, 1, "docker buildx bake"},
		"build file is missing":       {bake, "buildx bake", `ERROR: target octogee-api: failed to solve: failed to compute cache key: failed to calculate checksum of ref a::b: "/package.json": not found`, 99, 1, "docker buildx bake"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var lock sync.Mutex
			failed := 0
			result := cloud(t, func(call scripttest.Call) scripttest.Reply {
				if strings.Contains(call.String(), test.lookup) {
					lock.Lock()
					defer lock.Unlock()
					if failed < test.failures {
						failed++
						return scripttest.Fail(test.failure)
					}
				}
				if call.Has("inspect") {
					return scripttest.Out(`{"digest":"` + digest("f") + `"}`)
				}
				if _, output, ok := strings.Cut(call.Flag("--output"), "dest="); ok {
					nodetest.Write(t, filepath.Join(output, "paths.json"), `["usr/bin/node"]`, 0o600)
				}
				return scripttest.Reply{}
			}, append(slices.Clone(test.args), "--pause=0")...)
			if test.refused == "" {
				result.Succeeded(t)
			} else {
				result.Refused(t, test.refused)
			}
			if tries := len(result.Matching(test.lookup)); tries != test.tries {
				t.Errorf("tried %d times, want %d", tries, test.tries)
			}
			if !strings.Contains(result.Stderr, test.failure) {
				t.Errorf("the registry's answer is missing from the log:\n%s", result.Stderr)
			}
		})
	}
}

func TestNamesTheStepThatFailedAndRemovesTheContainer(t *testing.T) {
	digests := nodetest.File(t, "digests.json", nodetest.JSON(t, map[string]any{"platform": "linux/amd64", "images": map[string]string{"octogee-api": digest("1")}}))
	for _, tc := range []struct{ name, export, tar, reason string }{
		{"export fails after the listing", "exec >&-; sleep 0.2; exit 1", "cat >/dev/null; exit 2", "docker export"},
		{"listing quits during the export", "head -c 4000000 /dev/zero", "exit 2", "listing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			removed := filepath.Join(bin, "removed")
			nodetest.Write(t, filepath.Join(bin, "docker"), "#!/bin/sh\ncase $1 in\ncreate) echo container ;;\nexport) "+tc.export+" ;;\nrm) echo $2 >"+removed+" ;;\nesac\n", 0o700)
			nodetest.Write(t, filepath.Join(bin, "tar"), "#!/bin/sh\n"+tc.tar+"\n", 0o700)
			nodetest.Tool(t, cloudTool, scripttest.Script{
				Args: []string{"tripwire", "--registry=" + registry, "--digests=" + digests},
				Env:  map[string]string{"PATH": bin + ":" + os.Getenv("PATH")},
			}).Refused(t, tc.reason+" "+registry)
			if nodetest.Read(t, removed) != "container\n" {
				t.Error("the container was left behind")
			}
		})
	}
}

func TestAFailedImageStopsTheRestAndLeavesNoContainer(t *testing.T) {
	images := map[string]string{}
	for i, name := range []string{"a-missing", "b", "c", "d", "e-waiting"} {
		images[name] = digest(strconv.Itoa(i + 1))
	}
	digests := nodetest.File(t, "digests.json", nodetest.JSON(t, map[string]any{"platform": "linux/amd64", "images": images}))
	result := cloud(t, func(call scripttest.Call) scripttest.Reply {
		switch {
		case call.Has("create") && strings.Contains(call.String(), "/a-missing@"):
			return scripttest.Fail("no such image")
		case call.Has("create"):
			time.Sleep(200 * time.Millisecond)
			return scripttest.Out("container\n")
		case call.Has("export"):
			return scripttest.Out(archive(t, []string{"usr/bin/node"}))
		}
		return scripttest.Reply{}
	}, "tripwire", "--registry="+registry, "--digests="+digests).Refused(t, "docker create "+registry+"/a-missing")
	result.Never(t, "e-waiting")
	if removed := len(result.Matching("rm container")); removed != 3 {
		t.Errorf("removed %d of 3 containers", removed)
	}
}

func TestListsAnImageWithoutFollowingItsLinks(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	root := filepath.Join(directory, "image")
	nodetest.Write(t, filepath.Join(root, "app/main.js"), "", 0o600)
	nodetest.Write(t, filepath.Join(root, ".hidden\nfile"), "", 0o600)
	nodetest.Write(t, filepath.Join(directory, "outside/private.js"), "", 0o600)
	for link, to := range map[string]string{"alias": "app", "app/cycle": "..", "outside": filepath.Join(directory, "outside"), "dangling": "missing"} {
		symlink(t, to, filepath.Join(root, link))
	}
	got := nodetest.Decode[[]string](t, nodetest.Tool(t, "scripts/ci/image-paths.mjs", scripttest.Script{Args: []string{root}}).Succeeded(t).Stdout)
	if want := []string{".hidden\nfile", "alias", "app/cycle", "app/main.js", "dangling", "outside"}; !slices.Equal(got, want) {
		t.Errorf("listed %q, want %q", got, want)
	}
}

func TestCleanupDeletesOnlyOldUntaggedImages(t *testing.T) {
	t.Parallel()
	text, err := os.ReadFile(scripttest.Path("scripts/ops/ar-cleanup-policy.json"))
	if err != nil {
		t.Fatal(err)
	}
	deletes := 0
	for _, policy := range nodetest.Decode[[]struct {
		Name      string
		Action    struct{ Type string }
		Condition struct{ TagState, OlderThan string }
	}](t, string(text)) {
		if policy.Action.Type != "Delete" {
			continue
		}
		deletes++
		age, err := time.ParseDuration(policy.Condition.OlderThan)
		if policy.Condition.TagState != "untagged" || err != nil || age < 14*24*time.Hour {
			t.Errorf("%s deletes %s images older than %q", policy.Name, policy.Condition.TagState, policy.Condition.OlderThan)
		}
	}
	if deletes == 0 {
		t.Error("nothing is ever deleted")
	}
}
