package controller

import (
	"encoding/json"
	"net/http"
	"os"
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
		{"missing controller", sha, source, required[:3], false}, {"source mismatch", source, source, required, false}, {"missing native", sha, "", required, false},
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
			var values struct {
				ReleaseImages                                                map[string]struct{ Repository, Tag, Digest string }
				GLM                                                          struct{ PlatformRelease map[string]string } `json:"glm-controller"`
				Edge                                                         struct{ Router any }                        `json:"gateway-edge"`
				ProvisioningService, NpmCacheProxy, MattermostCallbackRouter any
			}
			if err = json.Unmarshal(raw, &values); err != nil {
				t.Fatal(err)
			}
			if len(values.ReleaseImages) != len(tc.platform) {
				t.Fatal("platform images omitted")
			}
			for _, name := range tc.platform {
				im := values.ReleaseImages[name]
				if im.Repository != repo+"/"+name || im.Tag != sha[:7] || im.Digest != "sha256:"+strings.Repeat("4", 64) {
					t.Errorf("%s: %+v", name, im)
				}
			}
			for _, section := range []any{values.Edge.Router, values.ProvisioningService, values.NpmCacheProxy, values.MattermostCallbackRouter} {
				if (section != nil) != (tc.name == "current") {
					t.Fatal("optional services must follow the selected manifest")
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
		`{"activeTargets":{"test":"prod"},"targets":{"prod":{"environment":"prod","lifecycle":"active"}}}`,
		`{"activeTargets":{"test":"old"},"targets":{"old":{"environment":"test","lifecycle":"frozen"}}}`,
		`{"activeTargets":{"test":"current"},"targets":{"current":{"environment":"test","lifecycle":"active","artifactRegistry":{"projectId":"test","location":"us-central1","repository":"../other"}}}}`,
	} {
		if err := os.WriteFile(file, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		raw, err := RenderReleaseHelmValues(t.Context(), file, strings.Repeat("a", 40), nil)
		if err == nil || len(raw) != 0 {
			t.Fatal("invalid registry accepted")
		}
	}
}
