package installer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	localImages = "localhost:5001/octogee/"
	mirror      = "/etc/containerd/certs.d/localhost:5001/hosts.toml"
)

// machine runs Docker with the kind clusters and the image registry that they share.
type machine struct {
	*provider
	machine   string // what uname reports
	attached  bool   // the registry is on the network of the clusters
	network   bool
	config    string            // the configuration that the cluster was created with
	mirrors   map[string]string // by node
	copyAfter chan struct{}     // copies finish only after this closes
	pulled    []string          // images that a node fetched ahead of time
}

func newKind(t *testing.T) (*installation, *machine) {
	i := newInstallation(t, "kind", "kind-octogee", map[string]string{}, "octogee", "", "", "", "", nil)
	i.claim = func() {}
	i.up = []string{"--pull", "--sha=" + published}
	m := &machine{provider: i.provider, machine: "x86_64", mirrors: map[string]string{}}
	i.tools["docker"], i.tools["kind"] = m.docker(t), m.kind(t)
	i.tools["uname"] = func(call) reply { return scripttest.Out(m.machine + "\n") }
	i.tools["timeout"] = func(c call) reply { return m.docker(t)(call{Tool: c.Args[1], Args: c.Args[2:]}) }
	return i, m
}

func (m *machine) kind(t testing.TB) func(call) reply {
	return func(c call) reply {
		name := c.Flag("--name")
		switch {
		case c.Has("get clusters"):
			return scripttest.Out(strings.Join(m.names("cluster"), "\n") + "\n")
		case c.Has("get nodes"):
			var nodes string
			for _, cluster := range m.names("cluster") {
				if c.Has("--all-clusters") || cluster == name {
					nodes += cluster + "-control-plane\n"
				}
			}
			return scripttest.Out(nodes)
		case c.Has("create cluster"):
			m.config, m.network = c.Stdin, true
			return m.create("cluster", name, "")
		case c.Has("delete cluster"):
			delete(m.held, "cluster/"+name)
			delete(m.mirrors, name+"-control-plane")
		case !c.Has("export kubeconfig"):
			t.Errorf("unexpected call: %s", c)
		}
		return reply{}
	}
}

func (m *machine) docker(t testing.TB) func(call) reply {
	return func(c call) reply {
		if m.refuses(c) {
			return scripttest.Fail(m.reason)
		}
		_, running := m.held["registry/octogee-kind-registry"]
		switch {
		case c.Has("imagetools inspect"):
			return scripttest.Out(index)
		case c.Has("imagetools create"):
			if !running || !m.attached {
				t.Errorf("copied before the registry was on the cluster network: %s", c)
			}
			_, digest, _ := strings.Cut(c.Args[len(c.Args)-1], "@")
			m.held["image/"+c.Flag("--tag")] = digest
			return reply{After: m.copyAfter}
		case c.Has("inspect") && !running:
			return scripttest.Fail("no such object")
		case c.Has("{{.State.Running}}"):
			return scripttest.Out("true\n")
		case c.Has("{{json .NetworkSettings.Networks.kind}}") && !m.attached:
			return scripttest.Out("null\n")
		case c.Has("network inspect kind") && !m.network:
			return scripttest.Fail("network kind not found")
		case c.Has("network create kind"):
			m.network = true
		case c.Has("network connect kind"):
			m.attached = true
		case c.Has("run -d"):
			if !c.Has("127.0.0.1:5001:5000") {
				t.Errorf("the registry listens beyond this machine: %s", c)
			}
			m.held["registry/"+c.Flag("--name")] = ""
		case c.Has("rm -f"):
			m.attached = false
			for _, key := range append(m.names("image"), "") {
				delete(m.held, "image/"+key)
			}
			delete(m.held, "registry/"+c.Args[2])
		case c.Has("tee " + mirror):
			m.mirrors[c.Args[2]] = c.Stdin
		case c.Has("grep -qsF"):
			if !strings.Contains(m.mirrors[c.Args[1]], c.Args[4]) {
				return reply{Exit: 1}
			}
		case c.Has("crictl pull"):
			m.pulled = append(m.pulled, c.Args[len(c.Args)-1])
		}
		return reply{}
	}
}

// digest is a different valid digest for each image.
func digest(name string) string { return fmt.Sprintf("sha256:%064x", name)[:71] }

func (i *installation) manifest(t *testing.T, sha string, images ...string) string {
	t.Helper()
	entries := object{}
	for _, name := range images {
		entries[name] = object{"platforms": object{"linux/amd64": digest(name)}}
	}
	path := filepath.Join(t.TempDir(), "manifest.json")
	text := encoded(t, object{"registry": "ghcr.io/octogee-ai/octogee-cloud", "sha": sha, "images": entries})
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return "--manifest=" + path
}

var (
	required  = []string{"glm-controller", "octogee-api", "llm-broker", "gateway-edge", "gateway-router", "mattermost-callback-router", "octogee-gateway", "provisioning-service"}
	allImages = append(slices.Clone(required), "octogee-gateway-builder")
)

func TestKindRunsTheImagesOfTheManifest(t *testing.T) {
	t.Parallel()
	i, m := newKind(t)
	images := append(slices.Clone(allImages), "vm-bridge", "npm-cache-proxy")
	i.up = append(i.up, i.manifest(t, published, images...), "--images="+strings.Join(images, ","))
	result := i.run(t, "up").Succeeded(t)
	result.Never(t, "imagetools inspect")
	for name, path := range map[string][]string{
		"glm-controller": {"glm-controller", "image"}, "octogee-api": {"octogee-api", "image"}, "llm-broker": {"llmBroker", "image"},
		"gateway-router": {"gateway-edge", "router", "image"}, "mattermost-callback-router": {"mattermostCallbackRouter", "image"},
		"provisioning-service": {"provisioningService", "image"}, "vm-bridge": {"global", "computer", "bridge", "image"}, "npm-cache-proxy": {"npmCacheProxy", "image"},
	} {
		if got, want := encoded(t, i.value(path...)), encoded(t, object{"repository": localImages + name, "tag": published[:7], "digest": digest(name)}); got != want {
			t.Errorf("runs %s, want %s", got, want)
		}
	}
	for _, name := range images {
		if copied := m.held["image/"+localImages+name+":"+published[:7]]; copied != digest(name) {
			t.Errorf("copied %q as %s", copied, name)
		}
	}
	if got := i.value("glm-controller", "platformRelease", "builderImageTag"); got != published[:7]+"@"+digest("octogee-gateway-builder") {
		t.Errorf("builds isolated gateways from %v", got)
	}

	copies := len(result.Matching("imagetools create"))
	i.up = []string{"--skip-build"}
	i.run(t, "up").Succeeded(t).Never(t, "imagetools create")
	if source := i.value("glm-controller", "platformRelease", "sourceSha"); source != published || copies != len(images) {
		t.Errorf("reinstalled %v after %d copies", source, copies)
	}

	i.up = []string{"--pull", "--sha=" + published, i.manifest(t, published, "octogee-api"), "--images=octogee-api"}
	i.run(t, "up").Succeeded(t)
	if got := i.value("glm-controller", "image").(object)["digest"]; got != digest("glm-controller") {
		t.Errorf("one new image replaced glm-controller with %v", got)
	}
}

func TestKindProvisioningService(t *testing.T) {
	t.Parallel()
	i, _ := newKind(t)
	i.run(t, "up").Succeeded(t).Ordered(t, "psql -U postgres -d postgres", "upgrade --install octogee", "rollout status deployment/provisioning-service")
	database := i.secrets["provisioning-service-postgres"]
	if database["host"] != "postgres" || database["database"] != "octogee_provisioning" || database["user"] != "provisioning_service" || database["password"] == "" || i.secrets["provisioning-service-credential-key"]["key"] == "" {
		t.Errorf("provisioning secrets %v", database)
	}
	for _, caller := range []string{"glm-controller", "octogee-api"} {
		if address := i.value(caller, "provisioningService", "url"); address != "http://provisioning-service.octogee-local.svc.cluster.local:8080" {
			t.Errorf("%s calls provisioning at %v", caller, address)
		}
	}
}

func TestKindRefusals(t *testing.T) {
	t.Parallel()
	const pull, sha = "--pull", "--sha=" + published
	for name, tc := range map[string]struct {
		args    string
		reason  string
		arrange func(*testing.T, *installation, *machine)
		created string // what may exist after the refusal
	}{
		"pull and skip":        {args: "--pull --skip-build", reason: "Choose either --pull or --skip-build"},
		"manifest without use": {args: "--manifest=file", reason: "--manifest needs --pull"},
		"commit without use":   {args: sha, reason: "--sha needs --pull"},
		"short commit":         {args: "--pull --sha=bbbbbbb", reason: "--sha needs a full commit SHA"},
		"unknown argument":     {args: "--force", reason: "Unknown argument: --force"},
		"ARM machine": {args: pull, reason: "Images are published for linux/amd64 only; on this linux/arm64 host, run up without --pull",
			arrange: func(_ *testing.T, _ *installation, m *machine) { m.machine = "arm64" }},
		"no model key": {args: pull, reason: "agents need a model provider key", arrange: func(_ *testing.T, i *installation, _ *machine) { delete(i.env, "OPENROUTER_API_KEY") }},
		"no model key in the cluster": {args: pull, reason: "agents need a model provider key", created: "cluster", arrange: func(_ *testing.T, i *installation, _ *machine) {
			delete(i.env, "OPENROUTER_API_KEY")
			i.held["cluster/octogee"] = ""
		}},
		"manifest of another build": {args: pull + " " + sha, reason: "does not match ghcr.io/octogee-ai/octogee-cloud at " + published, created: "cluster registry",
			arrange: func(t *testing.T, i *installation, _ *machine) {
				i.up = append(i.up, i.manifest(t, strings.Repeat("c", 40), allImages...))
			}},
		"manifest without an image": {args: pull + " " + sha, reason: "octogee-gateway-builder has no valid linux/amd64 digest", created: "cluster registry",
			arrange: func(t *testing.T, i *installation, _ *machine) {
				i.up = append(i.up, i.manifest(t, published, required...))
			}},
		"no provisioning image": {args: pull + " " + sha + " --images=" + strings.Join(required[:7], ","), reason: "No image was built or copied for provisioning-service", created: "cluster registry image"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i, m := newKind(t)
			i.up = strings.Fields(tc.args)
			if tc.arrange != nil {
				tc.arrange(t, i, m)
			}
			i.run(t, "up").Refused(t, tc.reason)
			for key := range i.held {
				if kind, _, _ := strings.Cut(key, "/"); !slices.Contains(strings.Fields(tc.created), kind) {
					t.Errorf("created %s", key)
				}
			}
			if i.release != nil || len(i.secrets) != 0 {
				t.Error("installed the platform")
			}
		})
	}
}

func TestKindFreshSmokeInstall(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		scenario, fail, reason string
		warmed                 []string
	}{
		"both gateway images": {scenario: "upgrade", warmed: []string{"octogee-gateway", "octogee-gateway-builder"}},
		"shared gateway only": {scenario: "shared", warmed: []string{"octogee-gateway"}},
		"failed prefetch":     {scenario: "shared", fail: "crictl pull"},
		"failed copy":         {scenario: "isolated", fail: "imagetools create", reason: "registry unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i, m := newKind(t)
			i.env["OCTOGEE_KIND_FRESH_SMOKE"] = tc.scenario
			i.up = append(i.up, i.manifest(t, published, allImages...))
			m.fail, m.reason = tc.fail, "registry unavailable"
			// A copy that finishes only after PostgreSQL is ready would stop an installer that copies first.
			m.copyAfter = make(chan struct{})
			kubectl, ready := i.tools["kubectl"], false
			i.tools["kubectl"] = func(c call) reply {
				if c.Has("rollout status statefulset/postgres") && !ready {
					ready = true
					close(m.copyAfter)
				}
				return kubectl(c)
			}
			result := i.run(t, "up")
			if tc.reason != "" {
				if result.Refused(t, tc.reason); i.release != nil {
					t.Error("installed the release without its images")
				}
				return
			}
			result.Succeeded(t)
			if tc.fail != "" && !strings.Contains(result.Stderr, "Leaving octogee-gateway to kubelet") {
				t.Error("did not report the failed prefetch")
			}
			var want []string
			for _, image := range tc.warmed {
				want = append(want, localImages+image+"@"+digest(image))
			}
			if !slices.Equal(m.pulled, want) || !strings.Contains(m.config, "maxParallelImagePulls: 3") {
				t.Errorf("fetched %v, want %v, on a node with %s", m.pulled, want, m.config)
			}
			i.run(t, "up").Succeeded(t).Never(t, "crictl pull")
		})
	}
}

func TestKindRemovalKeepsARegistryInUse(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mirror string
		kept   bool
	}{"another cluster pulls from it": {"http://octogee-kind-registry:5000", true}, "unrelated cluster": {"", false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i, m := newKind(t)
			i.run(t, "up").Succeeded(t)
			m.held["cluster/other"], m.mirrors["other-control-plane"] = "", tc.mirror
			i.run(t, "down").Succeeded(t)
			if clusters, kept := m.names("cluster"), len(m.names("registry")) != 0; !slices.Equal(clusters, []string{"other"}) || kept != tc.kept {
				t.Errorf("left clusters %v and registry %t", clusters, kept)
			}
		})
	}
}

func TestKindResumesBucketSetup(t *testing.T) {
	t.Parallel()
	i, _ := newKind(t)
	kubectl := i.tools["kubectl"]
	const assets, workspaces = "octogee-assets", "octogee-workspaces"
	buckets := map[string]bool{assets: true}
	i.tools["kubectl"] = func(c call) reply {
		if !c.Has("weed shell") {
			return kubectl(c)
		}
		cmd := strings.TrimSpace(c.Stdin)
		if cmd == "s3.bucket.list" {
			listing := ""
			for name := range buckets {
				listing += "  " + name + "\tsize:0\tlogical:0\tchunk:0\n"
			}
			return scripttest.Out(listing)
		}
		name, ok := strings.CutPrefix(cmd, "s3.bucket.create -name ")
		if !ok || buckets[name] || (name != assets && name != workspaces) {
			return scripttest.Fail("duplicate or unexpected command: " + cmd)
		}
		buckets[name] = true
		return reply{}
	}
	for _, missing := range []string{workspaces, "", assets, ""} {
		delete(buckets, missing)
		i.run(t, "up").Succeeded(t)
		if !buckets[assets] || !buckets[workspaces] {
			t.Fatalf("installation left incomplete buckets: %v", buckets)
		}
	}
}
