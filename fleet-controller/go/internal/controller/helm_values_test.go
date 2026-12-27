package controller

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

func TestSelectedHelmFamily(t *testing.T) {
	sha, source := strings.Repeat("a", 40), strings.Repeat("b", 40)
	repo := "us-central1-docker.pkg.dev/test/images"
	required := []string{"octogee-project-runner", "octogee-api", "llm-broker", "glm-controller"}
	optional := []string{"gateway-router", "provisioning-service", "npm-cache-proxy", "mattermost-callback-router", "automation"}
	for _, tc := range []struct {
		name, commit, native string
		platform             []string
		valid                bool
	}{
		{"older", sha, source, required, true}, {"current", sha, source, append(required, optional...), true},
		{"missing controller", sha, source, required[:3], false}, {"missing runner", sha, source, required[1:], false}, {"source mismatch", source, source, required, false}, {"missing native", sha, "", required, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := makeReleaseFixture(t, tc.commit, repo, tc.native, "1", "2", "3", tc.platform...)
			transport := registryTransport(func(r *http.Request) (*http.Response, error) {
				resp, ok := serveReleaseFixture("images", sha, &fx, r)
				if !ok {
					t.Errorf("unexpected registry path %s", r.URL.Path)
				}
				return resp, nil
			})
			a := registryAuthority{registryConfig{"test", "us-central1", "images"}, compute.StaticTokenProvider{Token: "fixture"}, &http.Client{Transport: transport}}
			raw, err := a.helmValues(t.Context(), sha)
			if !tc.valid {
				if err == nil || len(raw) != 0 {
					t.Fatal("published incomplete release")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			type section struct{ Image helmImage }
			var values struct {
				ReleaseImages map[string]helmImage
				Global        struct{ ProjectRunnerImage helmImage }
				API           section `json:"octogee-api"`
				LLMBroker     section
				GLM           struct {
					Image           helmImage
					PlatformRelease map[string]string
				} `json:"glm-controller"`
				Edge struct {
					Image  helmImage
					Router *section
				} `json:"gateway-edge"`
				ProvisioningService, NpmCacheProxy, MattermostCallbackRouter *section
			}
			if err = json.Unmarshal(raw, &values); err != nil {
				t.Fatal(err)
			}
			if len(values.ReleaseImages) != len(tc.platform) {
				t.Fatal("platform images omitted")
			}
			for _, name := range tc.platform {
				im := values.ReleaseImages[name]
				if im.Repository != repo+"/"+name || im.Tag != sha[:7] || im.Digest != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(name))) {
					t.Errorf("%s: %+v", name, im)
				}
			}
			for name, got := range map[string]helmImage{
				"octogee-project-runner": values.Global.ProjectRunnerImage, "octogee-api": values.API.Image,
				"llm-broker": values.LLMBroker.Image, "glm-controller": values.GLM.Image,
			} {
				if got != values.ReleaseImages[name] {
					t.Errorf("wrong chart image for %s: %+v", name, got)
				}
			}
			if values.Edge.Image != (helmImage{repo + "/gateway-edge", sha[:7], fx.edgeDigest}) {
				t.Errorf("wrong edge image %+v", values.Edge.Image)
			}
			for name, got := range map[string]*section{
				"gateway-router": values.Edge.Router, "provisioning-service": values.ProvisioningService,
				"npm-cache-proxy": values.NpmCacheProxy, "mattermost-callback-router": values.MattermostCallbackRouter,
			} {
				want, built := values.ReleaseImages[name]
				if built != (got != nil) || got != nil && got.Image != want {
					t.Errorf("wrong optional image for %s: %+v", name, got)
				}
			}
			pinned := values.GLM.PlatformRelease
			for k, want := range map[string]string{"sourceSha": sha, "openclawSourceSha": source, "gatewayImageRepository": repo + "/octogee-gateway", "gatewayEdgeImageRepository": repo + "/gateway-edge", "gatewayImageTag": sha[:7] + "-oc2026.12.13@" + fx.gwDigest, "builderImageTag": sha[:7] + "-oc2026.12.13@" + fx.builderDigest, "gatewayEdgeImageTag": sha[:7] + "-oc2026.12.13@" + fx.edgeDigest} {
				if pinned[k] != want {
					t.Errorf("%s=%s, want %s", k, pinned[k], want)
				}
			}
		})
	}
}

func TestInvalidReleaseSelection(t *testing.T) {
	for _, sha := range []string{"", "abc1234", strings.Repeat("A", 40), strings.Repeat("a", 41)} {
		if raw, err := RenderReleaseHelmValues(t.Context(), "absent", sha, nil); len(raw) != 0 || err == nil || !strings.Contains(err.Error(), "40-character") {
			t.Fatalf("expected invalid sha error, got %v", err)
		}
	}
}

func TestRenderRequiresActiveTestRegistry(t *testing.T) {
	file := filepath.Join(t.TempDir(), "targets.json")
	for _, doc := range []string{
		`{"activeTargets":{"test":"prod"},"targets":{"prod":{"environment":"prod","lifecycle":"active","artifactRegistry":{"projectId":"test","location":"us-central1","repository":"images"}}}}`,
		`{"activeTargets":{"test":"old"},"targets":{"old":{"environment":"test","lifecycle":"frozen","artifactRegistry":{"projectId":"test","location":"us-central1","repository":"images"}}}}`,
		`{"activeTargets":{"test":"current"},"targets":{"current":{"environment":"test","lifecycle":"active","artifactRegistry":{"projectId":"test","location":"us-central1","repository":"../other"}}}}`,
	} {
		if err := os.WriteFile(file, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		raw, err := RenderReleaseHelmValues(t.Context(), file, strings.Repeat("a", 40), nil)
		if err == nil || len(raw) != 0 {
			t.Fatal("invalid registry accepted")
		}
		if !strings.Contains(doc, "../other") && !strings.Contains(err.Error(), "missing active test deployment target") {
			t.Fatal(err)
		}
	}
}

func TestHelmRegistryUnavailable(t *testing.T) {
	unavailable := errors.New("registry unavailable")
	a := registryAuthority{registryConfig{"test", "us-central1", "images"}, compute.StaticTokenProvider{Token: "fixture"}, &http.Client{Transport: registryTransport(func(*http.Request) (*http.Response, error) { return nil, unavailable })}}
	raw, err := a.helmValues(t.Context(), strings.Repeat("a", 40))
	if !errors.Is(err, unavailable) || len(raw) != 0 {
		t.Fatalf("expected registry failure without output, got %q %v", raw, err)
	}
}

func TestNamespaceRejectsInvalidReleaseBeforeProvisioning(t *testing.T) {
	// Isolate the script from cloud tools, credentials and deployment settings.
	dir := t.TempDir()
	if err := os.Symlink("/usr/bin/dirname", filepath.Join(dir, "dirname")); err != nil {
		t.Fatal(err)
	}
	for _, sha := range []string{"", "abc1234", strings.Repeat("g", 40)} {
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "../../../../scripts/provision-namespace.sh", "synthetic-identity-check", "--sha="+sha)
		cmd.Env = []string{"HOME=" + dir, "PATH=" + dir}
		output, err := cmd.CombinedOutput()
		if err == nil || cmd.ProcessState.ExitCode() != 1 || !strings.Contains(string(output), "before any destructive step") {
			t.Fatalf("release %q: %s %v", sha, output, err)
		}
	}
}

func TestHelmWrapperResolvesCallerPaths(t *testing.T) {
	dir := t.TempDir()
	script, err := filepath.Abs("../../../../scripts/distribution/render-release-helm-values.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(`#!/bin/sh
test "$GOOGLE_APPLICATION_CREDENTIALS" = "$PWD/test fixture.json" && test "$OCTOGEE_DEPLOYMENT_TARGETS" = "$PWD/targets.json"
`), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "/bin/bash", script, strings.Repeat("a", 40))
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "PATH=" + dir + ":/usr/bin:/bin", "GOOGLE_APPLICATION_CREDENTIALS=test fixture.json", "OCTOGEE_DEPLOYMENT_TARGETS=targets.json"}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("relative caller paths: %v %s", err, output)
	}
}
