package images

import (
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	registry  = "ghcr.io/octogee-ai/octogee-cloud"
	source    = "https://github.com/octogee-ai/octogee-cloud"
	cloudTool = "scripts/ci/cloud-build.mjs"
	builder   = "octogee-gateway-builder"
)

var (
	commit    = strings.Repeat("a", 40)
	everyArch = []string{"glm-controller", "octogee-api", "llm-broker", "gateway-edge", "octogee-gateway", "vm-bridge", "provisioning-service", "npm-cache-proxy", "gateway-router", "mattermost-callback-router"}
)

func digest(fill string) string { return "sha256:" + strings.Repeat(fill, 64) }

type target struct {
	Context, Dockerfile, Target string
	Platforms, Output, Tags     []string
	Attest                      []string
	Args, Labels, Contexts      map[string]string
	CacheFrom                   []string `json:"cache-from"`
	CacheTo                     []string `json:"cache-to"`
}

type bake struct {
	Group  struct{ Default struct{ Targets []string } }
	Target map[string]target
}

func planned(t *testing.T, args ...string) scripttest.Result {
	t.Helper()
	return nodetest.Tool(t, cloudTool, scripttest.Script{Args: append([]string{"plan", "--registry=" + registry, "--sha=" + commit}, args...)})
}

func plan(t *testing.T, args ...string) bake {
	t.Helper()
	return nodetest.Decode[bake](t, planned(t, args...).Succeeded(t).Stdout)
}

func sorted(names []string) []string { return slices.Sorted(slices.Values(names)) }

func TestPublishesEveryImageByDigestFromThisRepositoryAlone(t *testing.T) {
	t.Parallel()
	for platform, images := range map[string][]string{
		"linux/arm64": everyArch,
		"linux/amd64": append([]string{builder}, everyArch...),
	} {
		t.Run(platform, func(t *testing.T) {
			t.Parallel()
			build := plan(t, "--platform="+platform)
			if got := sorted(build.Group.Default.Targets); !slices.Equal(got, sorted(images)) {
				t.Fatalf("the run builds %q, want %q", got, sorted(images))
			}
			for name, image := range build.Target {
				published := []string{"type=image,name=" + registry + "/" + name + ",push-by-digest=true,name-canonical=true,push=true"}
				if !slices.Contains(images, name) {
					published = []string{"type=cacheonly"}
				}
				if !slices.Equal(image.Output, published) || len(image.Tags) > 0 {
					t.Errorf("%s goes to %q with tags %q", name, image.Output, image.Tags)
				}
				if !slices.Equal(image.Platforms, []string{platform}) || image.Labels["org.opencontainers.image.source"] != source {
					t.Errorf("%s builds for %q with labels %v", name, image.Platforms, image.Labels)
				}
				if slices.Contains(images, name) && image.Labels["org.opencontainers.image.revision"] != commit {
					t.Errorf("%s does not name its commit: %v", name, image.Labels)
				}
				if _, err := os.Stat(scripttest.Path(image.Dockerfile)); err != nil {
					t.Error(err)
				}
				for context, from := range image.Contexts {
					stage, inRun := strings.CutPrefix(from, "target:")
					if _, built := build.Target[stage]; !inRun || !built {
						t.Errorf("%s takes %s from %s, which this run does not build", name, context, from)
					}
				}
			}
		})
	}
}

func TestBuildsTheIsolatedGatewayFromItsPinnedToolchain(t *testing.T) {
	t.Parallel()
	build := plan(t, "--platform=linux/amd64", "--images="+builder)
	if want := []string{builder}; !slices.Equal(build.Group.Default.Targets, want) {
		t.Fatalf("the run builds %q, want %q", build.Group.Default.Targets, want)
	}
	base := build.Target["octogee-gateway-builder-base"]
	for argument, file := range map[string]string{"BUILDER_TOOLCHAIN_LOCK_SHA256": "package-lock.json", "BUILDER_TOOL_GROUPS_SHA256": "groups.json"} {
		pinned := fmt.Sprintf("%x", sha256.Sum256([]byte(nodetest.Read(t, scripttest.Path("gateway/isolated-toolchain", file)))))
		if base.Args[argument] != pinned {
			t.Errorf("%s is %q, want the hash of %s", argument, base.Args[argument], file)
		}
	}
	isolated := build.Target[builder]
	if isolated.Args["IMAGE_PROFILE"] != "isolated" || isolated.Contexts[isolated.Args["RUNTIME_BASE_IMAGE"]] != "target:octogee-gateway-builder-base" {
		t.Errorf("the isolated gateway does not run on the isolated base: %+v", isolated)
	}
}

func TestBuildsTheRuntimeThePinNames(t *testing.T) {
	t.Parallel()
	pin := nodetest.Decode[struct{ RuntimeMode string }](t, nodetest.Read(t, scripttest.Path("gateway/openclaw-tarball/current.json")))
	if pin.RuntimeMode != "bun-aot" {
		t.Fatalf("current.json pins runtimeMode=%q, want bun-aot", pin.RuntimeMode)
	}
	gateway := func(args ...string) string {
		return planned(t, append([]string{"--platform=linux/amd64", "--images=octogee-gateway," + builder + ",gateway-edge"}, args...)...).Succeeded(t).Stdout
	}
	if gateway() != gateway("--runtime="+pin.RuntimeMode) {
		t.Errorf("the default plan does not build the pinned %s runtime", pin.RuntimeMode)
	}
	build := nodetest.Decode[bake](t, gateway("--runtime=bun-aot"))
	for _, name := range []string{"octogee-gateway-base", "octogee-gateway-builder-base", "octogee-gateway", builder, "gateway-edge"} {
		if _, set := build.Target[name].Args["OPENCLAW_RUNTIME_MODE"]; set {
			t.Errorf("%s still passes retired OPENCLAW_RUNTIME_MODE build arg", name)
		}
	}
}

func TestCachesSharedLayersButNotTheIsolatedImages(t *testing.T) {
	t.Parallel()
	github := plan(t, "--platform=linux/amd64", "--cache=gha")
	for name, image := range github.Target {
		scope := "type=gha,scope=octogee-cloud-" + name + "-linux-amd64"
		from, to := []string{scope}, []string{scope + ",mode=max"}
		if strings.HasPrefix(name, builder) {
			from, to = nil, nil
		}
		if !slices.Equal(image.CacheFrom, from) || !slices.Equal(image.CacheTo, to) {
			t.Errorf("%s caches from %q to %q", name, image.CacheFrom, image.CacheTo)
		}
	}
	refresh := plan(t, "--platform=linux/amd64", "--images=octogee-gateway", "--cache=registry")
	ref := func(name string) string {
		return "type=registry,ref=" + registry + "/cache/openclaw-refresh-" + name + "-linux-amd64:buildcache"
	}
	if base := refresh.Target["octogee-gateway-base"]; !slices.Equal(base.CacheFrom, []string{ref("octogee-gateway-base"), ref("installer")}) {
		t.Errorf("the gateway base does not reuse the installer qualification: %q", base.CacheFrom)
	}
	registryMain := plan(t, "--platform=linux/amd64", "--cache=registry-main")
	for name, image := range registryMain.Target {
		ref := "type=registry,ref=" + registry + "/cache/octogee-cloud-" + name + "-linux-amd64:buildcache"
		if !slices.Equal(image.CacheFrom, []string{ref}) || !slices.Equal(image.CacheTo, []string{ref + ",mode=max"}) {
			t.Errorf("%s caches from %q to %q", name, image.CacheFrom, image.CacheTo)
		}
	}
	for name, image := range plan(t, "--platform=linux/amd64").Target {
		if len(image.CacheFrom)+len(image.CacheTo) > 0 {
			t.Errorf("%s is cached without --cache", name)
		}
	}
}

func TestTagsImagesForALocalOrQualificationInstall(t *testing.T) {
	t.Parallel()
	base := "inputs-aot-" + strings.Repeat("b", 64)
	isolated := base + "-builder-" + strings.Repeat("c", 12)
	loaded := plan(t, "--platform=linux/arm64", "--images=octogee-api", "--load", "--tag-prefix=localhost:5001/")
	if image := loaded.Target["octogee-api"]; !slices.Equal(image.Tags, []string{"localhost:5001/octogee-api:aaaaaaa"}) || !slices.Equal(image.Output, []string{"type=docker"}) {
		t.Errorf("--load tags %q and outputs %q", image.Tags, image.Output)
	}
	pushed := plan(t, "--platform=linux/amd64", "--images="+builder, "--push", "--tag-prefix=registry.example/", "--base-tag="+base, "--isolated-base-tag="+isolated)
	for name, tag := range map[string]string{"octogee-gateway-base": base, "octogee-gateway-builder-base": isolated, builder: "aaaaaaa"} {
		if image := pushed.Target[name]; !slices.Equal(image.Tags, []string{"registry.example/" + name + ":" + tag}) || !slices.Equal(image.Output, []string{"type=image,push=true"}) {
			t.Errorf("--push tags %s as %q and outputs %q", name, image.Tags, image.Output)
		}
		if !slices.Contains(pushed.Group.Default.Targets, name) {
			t.Errorf("the run does not push %s", name)
		}
	}
}

func TestRefusesAPlanItCannotPublish(t *testing.T) {
	t.Parallel()
	base := "inputs-aot-" + strings.Repeat("b", 64)
	push := []string{"--platform=linux/amd64", "--push", "--tag-prefix=registry.example/"}
	for name, test := range map[string]struct {
		args   []string
		reason string
	}{
		"short commit":           {[]string{"--platform=linux/amd64", "--sha=abc1234"}, "full source SHA"},
		"registry with a tag":    {[]string{"--platform=linux/amd64", "--registry=ghcr.io/octogee-ai/octogee-cloud:v1"}, "Invalid registry"},
		"unknown platform":       {[]string{"--platform=windows/amd64"}, "Unsupported platform"},
		"unknown runtime":        {[]string{"--platform=linux/amd64", "--runtime=deno"}, "Unsupported OpenClaw runtime mode"},
		"retired node runtime":   {[]string{"--platform=linux/amd64", "--runtime=node"}, "Unsupported OpenClaw runtime mode"},
		"unknown image":          {[]string{"--platform=linux/amd64", "--images=octogee-api,sidecar"}, "Unknown platform image: sidecar"},
		"image of other arch":    {[]string{"--platform=linux/arm64", "--images=" + builder}, "not published for linux/arm64"},
		"load and push":          {append(slices.Clone(push), "--load"), "either load or push"},
		"load without a prefix":  {[]string{"--platform=linux/amd64", "--load"}, "tag prefix is required"},
		"mutable base tag":       {append(slices.Clone(push), "--base-tag=latest"), "immutable gateway base tag"},
		"legacy node base tag":   {append(slices.Clone(push), "--base-tag=inputs-"+strings.Repeat("b", 64)), "immutable gateway base tag"},
		"isolated of other base": {append(slices.Clone(push), "--base-tag="+base, "--isolated-base-tag=inputs-aot-"+strings.Repeat("d", 64)+"-builder-"+strings.Repeat("c", 12)), "must derive from"},
		"base outside the run":   {append(slices.Clone(push), "--images=octogee-api", "--base-tag="+base), "not in this build plan"},
		"base tag without push":  {[]string{"--platform=linux/amd64", "--base-tag=" + base}, "require load or push"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			planned(t, test.args...).Refused(t, test.reason)
		})
	}
}

func TestRefusesADockerfileThatNeedsFilesFromElsewhere(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	nodetest.Write(t, root+"/product/README.md", "", 0o600)
	nodetest.Write(t, root+"/llm-broker/Dockerfile", "FROM scratch\nCOPY --from=product / /\n", 0o600)
	args := []string{"--platform=linux/amd64", "--images=llm-broker", "--root=" + root}
	planned(t, args...).Refused(t, "outside the platform tree: product")
	nodetest.Write(t, root+"/llm-broker/Dockerfile", "FROM scratch AS product\nFROM scratch\nCOPY --from=product / /\n", 0o600)
	planned(t, args...).Succeeded(t)
}
