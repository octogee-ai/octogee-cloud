// Package desktop tests the scripts that build the desktop image and that run inside it.
package desktop

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type (
	call  = scripttest.Call
	reply = scripttest.Reply
	fakes = map[string]func(call) reply
)

const (
	registry  = "us-central1-docker.pkg.dev/example/images"
	builder   = "octogee-image-ci-1-1"
	candidate = "octogee-computer-candidate"
	token     = "registry-access-token"
)

// project holds the images and builder machines of a Google Cloud project.
type project struct {
	images       map[string]string // labels by image
	machines     map[string]bool
	status       string // of the stored images
	refusal      string // why an image of the base system cannot be registered
	concurrently bool   // another build registers the base image first
	stored       map[string]string
}

func newProject() *project {
	return &project{images: map[string]string{}, machines: map[string]bool{}, status: "READY", stored: map[string]string{}}
}

func (p *project) gcloud(c call) reply {
	words := c.Operands()
	name := ""
	if len(words) > 3 {
		name = words[3]
	}
	switch {
	case c.Has("compute images describe"):
		labels, found := p.images[name]
		if !found {
			return scripttest.Fail("not found")
		}
		_, first, _ := strings.Cut(labels, "base-a=")
		first, second, _ := strings.Cut(first, ",base-b=")
		second, _, _ = strings.Cut(second, ",")
		return scripttest.Out(p.status + "\t" + first + "\t" + second + "\n")
	case c.Has("compute images create"):
		if p.refusal != "" && strings.Contains(name, "-base-") {
			if p.concurrently {
				p.images[name] = c.Flag("--labels")
			}
			return scripttest.Fail(p.refusal)
		}
		p.images[name], p.status = c.Flag("--labels"), "READY"
	case c.Has("compute instances describe"):
		return scripttest.Fail("not found")
	case c.Has("compute instances create"):
		p.machines[name] = true
	case c.Has("compute instances delete"):
		delete(p.machines, name)
	case c.Has("auth print-access-token"):
		return scripttest.Out(token)
	case c.Has("compute ssh"):
		command := c.Flag("--command")
		for _, stored := range []string{"/root/.docker/config.json", "/etc/octogee-registry-credentials", "/usr/share/octogee-image-stage/stepup"} {
			if strings.Contains(command, stored) && c.Stdin != "" {
				p.stored[stored] = c.Stdin
			}
		}
		switch {
		case strings.Contains(command, "omarchy-version"), strings.Contains(command, "omarchy version"):
			return scripttest.Out("4.6.0-1\n")
		case strings.Contains(command, "tail -n +"):
			return scripttest.Out("PIPELINE_DONE\n")
		}
	}
	return reply{}
}

func (p *project) build(t *testing.T, env map[string]string, args ...string) scripttest.Result {
	t.Helper()
	key := nodetest.File(t, "key", "private")
	nodetest.Write(t, key+".pub", "ssh-ed25519 key build@example", 0o600)
	digest := "@sha256:" + strings.Repeat("a", 64)
	environment := map[string]string{"OCTOGEE_GCE_SSH_KEY": key, "OCTOGEE_IMAGE_RUN_ID": "1-1", "OCTOGEE_DESKTOP_REGISTRY": registry}
	maps.Copy(environment, env)
	environment["OCTOGEE_DESKTOP_GATEWAY_IMAGE"] = environment["OCTOGEE_DESKTOP_REGISTRY"] + "/octogee-gateway-builder" + digest
	environment["OCTOGEE_DESKTOP_EDGE_IMAGE"] = environment["OCTOGEE_DESKTOP_REGISTRY"] + "/gateway-edge" + digest
	result := scripttest.Script{
		Path: "desktop/image/build.sh",
		Args: append([]string{"--candidate", "--base-cache", "--project", "example", "--zone", "us-central1-a", "--builder-name", builder, "--image-name", candidate}, args...),
		Env:  environment,
		Tools: fakes{
			"gcloud": p.gcloud,
			"sleep":  func(call) reply { return reply{} },
			"go": func(c call) reply {
				if err := os.WriteFile(c.Flag("-o"), []byte("quota helper"), 0o755); err != nil {
					t.Error(err)
				}
				return reply{}
			},
		},
	}.Run(t)
	if len(p.machines) != 0 {
		t.Errorf("left the machines %v", p.machines)
	}
	return result
}

func (p *project) bases() []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(p.images)), func(name string) bool { return name == candidate })
}

func TestImageBuildReusesItsBase(t *testing.T) {
	t.Parallel()
	p := newProject()
	first := p.build(t, nil).Succeeded(t)
	bases := p.bases()
	if len(bases) != 1 {
		t.Fatalf("registered the bases %v", bases)
	}
	base := bases[0]
	first.Ordered(t, "instances create "+builder+"-base", "BASE_ONLY='1'", "images create "+base, "instances delete "+builder+"-base",
		"instances create "+builder, "docker pull", "images create "+candidate)
	if created := first.Matching("instances create "+builder, "--image "+base); len(created) != 1 {
		t.Errorf("started %d machines from the base", len(created))
	}
	for _, file := range []string{"usr/local/bin/octo-pam-stepup", "etc/sudoers.d/octo-desktop"} {
		if !strings.Contains(p.stored["/usr/share/octogee-image-stage/stepup"], file) {
			t.Errorf("the image lacks %s", file)
		}
	}

	const nested = "--enable-nested-virtualization"
	p.build(t, map[string]string{"OCTOGEE_INSTALL_OPENSHELL": "0"}).Succeeded(t).Never(t, nested)

	labels := p.images[base]
	for name, change := range map[string]func(){
		"pending":       func() { p.status = "PENDING" },
		"other content": func() { p.images[base] = strings.Replace(labels, "base-a=", "base-a=0", 1) },
	} {
		change()
		if len(p.build(t, nil).Succeeded(t).Matching(nested)) != 1 || p.images[base] != labels {
			t.Errorf("%s: did not rebuild the base", name)
		}
	}

	if len(p.build(t, map[string]string{"OCTOGEE_INSTALL_OPENSHELL": "1"}).Succeeded(t).Matching("OCTOGEE_INSTALL_OPENSHELL='1'")) == 0 || len(p.bases()) != 2 {
		t.Errorf("an image with OpenShell shares the base %v", p.bases())
	}

	direct := newProject()
	result := direct.build(t, nil, "--no-base-cache").Succeeded(t)
	if len(direct.bases()) != 0 || len(result.Matching("instances create "+builder, nested)) != 1 || len(result.Matching("BASE_ONLY='0'")) != 1 {
		t.Errorf("built without the cache through %v", direct.bases())
	}
}

func TestImageBuildWhenTheBaseCannotBeRegistered(t *testing.T) {
	t.Parallel()
	p := newProject()
	p.refusal = "permission denied"
	p.build(t, nil).Refused(t, "permission denied")
	if len(p.images) != 0 {
		t.Errorf("registered %v", p.images)
	}
	p.refusal, p.concurrently = "already exists", true
	p.build(t, nil).Succeeded(t)
	if _, built := p.images[candidate]; !built {
		t.Error("did not continue from the base of the other build")
	}
}

func TestImageBuildRegistryCredentials(t *testing.T) {
	t.Parallel()
	const secret = "projects/example/secrets/registry-pull/versions/2"
	for name, tc := range map[string]struct{ registry, secret, config, provider string }{
		"Google":  {registry, "", `{"credHelpers": {"us-central1-docker.pkg.dev": "octogee"}}`, "us-central1-docker.pkg.dev google-identity"},
		"private": {"registry.example:5000/operator", secret, `{"credHelpers": {"registry.example:5000": "octogee"}}`, "registry.example:5000 secret-ref " + secret},
		"public":  {"ghcr.io/operator/images", "", "{}", "ghcr.io anonymous"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProject()
			result := p.build(t, map[string]string{"OCTOGEE_DESKTOP_REGISTRY": tc.registry, "OCTOGEE_DESKTOP_REGISTRY_SECRET": tc.secret}).Succeeded(t)
			if config := strings.TrimSpace(p.stored["/root/.docker/config.json"]); config != tc.config {
				t.Errorf("Docker uses %s", config)
			}
			if provider := strings.TrimSpace(p.stored["/etc/octogee-registry-credentials"]); provider != tc.provider {
				t.Errorf("the helper uses %s", provider)
			}
			result.Ordered(t, "/etc/octogee-registry-credentials", "docker pull --quiet "+tc.registry)
			result.Never(t, "secrets versions access")
			result.Never(t, token)
		})
	}
}

func TestBaseFingerprintCoversEveryInput(t *testing.T) {
	t.Parallel()
	fingerprint := func(version string, change func(root string)) string {
		root := t.TempDir()
		nodetest.Write(t, filepath.Join(root, "rootfs/run"), "content", 0o644)
		if change != nil {
			change(root)
		}
		return scripttest.Script{Path: python(t), Args: []string{scripttest.Path("desktop/image/base-fingerprint.py"), root, version, "iso", "40"}}.Run(t).Succeeded(t).Stdout
	}
	seen := map[string]string{fingerprint("4.6.0", nil): "the same input"}
	if fingerprint("4.6.0", nil) != slices.Collect(maps.Keys(seen))[0] {
		t.Error("the same input has two fingerprints")
	}
	for name, change := range map[string]func(string){
		"content": func(root string) { nodetest.Write(t, filepath.Join(root, "rootfs/run"), "changed", 0o644) },
		"mode": func(root string) {
			if err := os.Chmod(filepath.Join(root, "rootfs/run"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"path":    func(root string) { nodetest.Write(t, filepath.Join(root, "rootfs/other"), "", 0o644) },
		"version": nil,
	} {
		version := "4.6.0"
		if name == "version" {
			version = "4.7.0"
		}
		got := fingerprint(version, change)
		if other, found := seen[got]; found {
			t.Errorf("a change of %s has the fingerprint of %s", name, other)
		}
		seen[got] = name
	}
}

func TestBuilderCapacity(t *testing.T) {
	t.Parallel()
	const exhausted, start = "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS", `start_instance_with_capacity_retry proof --zone zone-b --quiet`
	for name, tc := range map[string]struct {
		command, failure string
		failures, step   int
		succeeds         bool
		calls            []string
	}{
		"start again":  {start, exhausted, 1, 1, true, []string{"start proof --zone zone-b --quiet", "start proof --zone zone-b --quiet"}},
		"start denied": {start, "PERMISSION_DENIED", 9, 1, false, []string{"start proof --zone zone-b --quiet"}},
		"start late":   {start, exhausted, 9, 300, false, []string{"start proof --zone zone-b --quiet", "start proof --zone zone-b --quiet"}},
		"next zone":    {`create_instance_in_first_available_zone proof --quiet; [[ "$ZONE" == zone-b ]]`, exhausted, 1, 1, true, []string{"create proof --zone zone-a --quiet", "create proof --zone zone-b --quiet"}},
		"not capacity": {`create_instance_in_first_available_zone proof --quiet`, "PERMISSION_DENIED", 1, 1, false, []string{"create proof --zone zone-a --quiet"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			failures := tc.failures
			result := scripttest.Script{
				Path: nodetest.File(t, "start.sh", "set -euo pipefail\nsource \"$ZONES\"\nsleep() { SECONDS=$((SECONDS + STEP)); }\n"+tc.command),
				Env:  map[string]string{"ZONES": scripttest.Path("desktop/image/zones.sh"), "STEP": strings.Repeat("1+", tc.step-1) + "1", "ZONE": "zone-a", "FALLBACK_ZONES": "zone-b,zone-c"},
				Tools: fakes{"gcloud": func(call) reply {
					if failures == 0 {
						return reply{}
					}
					failures--
					return scripttest.Fail(tc.failure)
				}},
			}.Run(t)
			if tc.succeeds {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.failure)
			}
			var calls []string
			for _, c := range result.Calls {
				calls = append(calls, strings.TrimPrefix(c.String(), "gcloud compute instances "))
			}
			if !slices.Equal(calls, tc.calls) {
				t.Errorf("called %q", calls)
			}
		})
	}
}

func TestDesktopImageArtifact(t *testing.T) {
	t.Parallel()
	const program = `
import { assertDesktopImageIdentity, validateDesktopImage } from %MODULE%;
import * as pinned from %PINNED%;
if (pinned.validateDesktopImage !== validateDesktopImage || pinned.assertDesktopImageIdentity !== assertDesktopImageIdentity) throw new Error("the former path has its own contract");
const artifact = { project: "example", name: "octogee-computer-1", id: "123", sourceSha: "a".repeat(40), inputFingerprint: "b".repeat(64), acceptance: "resize-reboot-v1" };
const image = { name: artifact.name, id: artifact.id, status: "READY", labels: { source: artifact.sourceSha } };
const [artifactChange, imageChange] = JSON.parse(process.argv[2]);
console.log(JSON.stringify(assertDesktopImageIdentity({ ...artifact, ...artifactChange }, { ...image, ...imageChange })) === JSON.stringify(artifact));
`
	quoted := func(path string) string { return `"file://` + scripttest.Path(path) + `"` }
	path := nodetest.File(t, "check.mjs", strings.NewReplacer("%MODULE%", quoted("scripts/distribution/desktop-image.mjs"), "%PINNED%", quoted("scripts/lib/desktop-image.mjs")).Replace(program))
	for change, refusal := range map[string]string{
		`[{}, {}]`:                    "",
		`[{"acceptance": null}, {}]`:  "acceptance is missing",
		`[{"sourceSha": "main"}, {}]`: "provenance is invalid",
		`[{"project": "../up"}, {}]`:  "identity is invalid",
		`[{"id": 123}, {}]`:           "must be strings",
		`[{}, {"id": "124"}]`:         "no longer matches",
		`[{}, {"status": "PENDING"}]`: "no longer matches",
		`[{}, {"labels": {}}]`:        "no longer matches",
	} {
		result := nodetest.Tool(t, path, scripttest.Script{Args: []string{change}})
		if refusal != "" {
			result.Refused(t, refusal)
		} else if result.Succeeded(t); result.Stdout != "true\n" {
			t.Errorf("returned %s", result.Stdout)
		}
	}
}
