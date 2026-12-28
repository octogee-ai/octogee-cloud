package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type registryTransport func(*http.Request) (*http.Response, error)

func (f registryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type releaseFixture struct {
	manifestDigest string
	manifest       []byte
	layerDigest    string
	layer          []byte
	gwDigest       string
	builderDigest  string
	edgeDigest     string
	openclawSHA    string
}

func makeReleaseFixture(t *testing.T, sha, repoURL, openclawSHA string, gwChar, builderChar, edgeChar string, images ...string) releaseFixture {
	t.Helper()
	return makeVersionedRelease(t, sha, repoURL, openclawSHA, "2026.12.13", "", gwChar, builderChar, edgeChar, images...)
}

func makeVersionedRelease(t *testing.T, sha, repoURL, openclawSHA, version, ref, gwChar, builderChar, edgeChar string, images ...string) releaseFixture {
	t.Helper()
	gwDigest := "sha256:" + strings.Repeat(gwChar, 64)
	builderDigest := "sha256:" + strings.Repeat(builderChar, 64)
	edgeDigest := "sha256:" + strings.Repeat(edgeChar, 64)
	platform := map[string]string{}
	for _, name := range images {
		platform[name] = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(name)))
	}
	payload, err := json.Marshal(map[string]any{
		"sourceSha":           sha,
		"repository":          repoURL,
		"openclawVersion":     version,
		"openclawUpstreamRef": ref,
		"openclawSourceSha":   openclawSHA,
		"surfaces": map[string]any{
			"gateway": map[string]string{
				"octogee-gateway":         gwDigest,
				"gateway-edge":            edgeDigest,
				"octogee-gateway-builder": builderDigest,
			},
			"platform": platform,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return packagedRelease(t, payload, gwDigest, builderDigest, edgeDigest, openclawSHA)
}

func packagedRelease(t *testing.T, payload []byte, gwDigest, builderDigest, edgeDigest, openclawSHA string) releaseFixture {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "release-digest-manifest.json", Size: int64(len(payload)), Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	layer := buf.Bytes()
	layerDigest := contentDigest(layer)
	manifest, err := json.Marshal(map[string]any{
		"layers": []map[string]string{{"digest": layerDigest}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return releaseFixture{
		manifestDigest: contentDigest(manifest),
		manifest:       manifest,
		layerDigest:    layerDigest,
		layer:          layer,
		gwDigest:       gwDigest,
		builderDigest:  builderDigest,
		edgeDigest:     edgeDigest,
		openclawSHA:    openclawSHA,
	}
}

func serveReleaseFixture(repo string, sha string, fx *releaseFixture, r *http.Request) (*http.Response, bool) {
	tagPath := "/v1/projects/test/locations/us-central1/repositories/" + repo + "/packages/release-digest-manifest/tags/" + sha
	manifestPrefix := "/v2/test/" + repo + "/release-digest-manifest/manifests/"
	blobPrefix := "/v2/test/" + repo + "/release-digest-manifest/blobs/"
	switch {
	case r.URL.Path == tagPath:
		if fx == nil {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{}`))}, true
		}
		data := []byte(`{"version":"projects/test/locations/us-central1/repositories/` + repo + `/packages/release-digest-manifest/versions/` + fx.manifestDigest + `"}`)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, true
	case fx != nil && r.URL.Path == manifestPrefix+fx.manifestDigest:
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(fx.manifest))}, true
	case fx != nil && r.URL.Path == blobPrefix+fx.layerDigest:
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(fx.layer))}, true
	default:
		return nil, false
	}
}

func TestResolveBySourceSHALegacyRepositoryFallback(t *testing.T) {
	sha := strings.Repeat("a", 40)
	ocSHA := strings.Repeat("1", 40)
	primaryRepoURL := "us-central1-docker.pkg.dev/test/octogee-gateway-runtime"
	legacyRepoURL := "us-central1-docker.pkg.dev/test/octogee"
	primaryFx := makeReleaseFixture(t, sha, primaryRepoURL, ocSHA, "2", "3", "4")
	legacyFx := makeReleaseFixture(t, sha, legacyRepoURL, ocSHA, "5", "6", "7")

	t.Run("hit in primary octogee-gateway-runtime repo does not fall back", func(t *testing.T) {
		var seenPaths []string
		rt := registryTransport(func(r *http.Request) (*http.Response, error) {
			seenPaths = append(seenPaths, r.URL.Path)
			if resp, ok := serveReleaseFixture("octogee-gateway-runtime", sha, &primaryFx, r); ok {
				return resp, nil
			}
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		})
		authority := &registryAuthority{
			cfg:    registryConfig{ProjectID: "test", Location: "us-central1", Repository: "octogee-gateway-runtime"},
			tokens: compute.StaticTokenProvider{Token: "fixture"},
			client: &http.Client{Transport: rt},
		}
		res, err := authority.ResolveBySourceSHA(context.Background(), sha)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.ManifestDigest != primaryFx.manifestDigest || res.OpenClawSourceSHA != ocSHA {
			t.Fatalf("unexpected resolved metadata: %+v", res)
		}
		if res.Payload["imageRepository"] != primaryRepoURL+"/octogee-gateway" {
			t.Fatalf("expected primary gateway repo, got %v", res.Payload["imageRepository"])
		}
		if res.PayloadHash != helm.CanonicalFingerprint(res.Payload) {
			t.Fatalf("payload hash mismatch: %s", res.PayloadHash)
		}
		for _, p := range seenPaths {
			if strings.Contains(p, "/repositories/octogee/") || strings.Contains(p, "/v2/test/octogee/") {
				t.Fatalf("unexpected fallback request to legacy repo: %s", p)
			}
		}
	})

	t.Run("404 in primary falls back to sibling octogee repo and passes VerifyPriorRelease", func(t *testing.T) {
		var seenPaths []string
		rt := registryTransport(func(r *http.Request) (*http.Response, error) {
			seenPaths = append(seenPaths, r.URL.Path)
			if resp, ok := serveReleaseFixture("octogee-gateway-runtime", sha, nil, r); ok {
				return resp, nil
			}
			if resp, ok := serveReleaseFixture("octogee", sha, &legacyFx, r); ok {
				return resp, nil
			}
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		})
		authority := &registryAuthority{
			cfg:    registryConfig{ProjectID: "test", Location: "us-central1", Repository: "octogee-gateway-runtime"},
			tokens: compute.StaticTokenProvider{Token: "fixture"},
			client: &http.Client{Transport: rt},
		}
		res, err := authority.ResolveBySourceSHA(context.Background(), sha)
		if err != nil {
			t.Fatalf("expected legacy fallback to succeed, got: %v", err)
		}
		if res.ManifestDigest != legacyFx.manifestDigest || res.OpenClawSourceSHA != ocSHA {
			t.Fatalf("unexpected resolved metadata: %+v", res)
		}
		if res.PayloadHash != helm.CanonicalFingerprint(res.Payload) {
			t.Fatalf("payload hash mismatch: %s", res.PayloadHash)
		}
		wantTagPrefix := sha[:7] + "-oc2026.12.13@"
		if res.Payload["imageRepository"] != legacyRepoURL+"/octogee-gateway" || res.Payload["imageTag"] != wantTagPrefix+legacyFx.gwDigest {
			t.Fatalf("unexpected gateway image: %v %v", res.Payload["imageRepository"], res.Payload["imageTag"])
		}
		isolated := nestedMap(nestedMap(res.Payload, "profileImages"), "isolated")
		if isolated["imageRepository"] != legacyRepoURL+"/octogee-gateway-builder" || isolated["imageTag"] != wantTagPrefix+legacyFx.builderDigest {
			t.Fatalf("unexpected builder image: %+v", isolated)
		}
		edge := nestedMap(res.Payload, "gatewayEdgeImage")
		if edge["imageRepository"] != legacyRepoURL+"/gateway-edge" || edge["imageTag"] != wantTagPrefix+legacyFx.edgeDigest {
			t.Fatalf("unexpected edge image: %+v", edge)
		}
		if len(seenPaths) != 4 {
			t.Fatalf("expected 1 primary 404 + 3 legacy reads, got %d (%v)", len(seenPaths), seenPaths)
		}

		// Verify a real caller (VerifyPriorRelease) accepts the legacy fallback payload cleanly.
		images, err := adminapi.RecoveryImages(res.Payload)
		if err != nil {
			t.Fatalf("RecoveryImages rejected legacy payload: %v", err)
		}
		snap := map[string]any{
			"input": map[string]any{
				"sourceRecovery": map[string]any{
					"sourceSha": sha,
					"images":    images,
				},
			},
			"fence": map[string]any{
				"doctor": map[string]any{"requestId": "op-legacy"},
			},
		}
		if err := adminapi.VerifyPriorRelease(context.Background(), authority, snap, ocSHA, ""); err != nil {
			t.Fatalf("VerifyPriorRelease rejected legacy fallback release: %v", err)
		}
	})

	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run("primary HTTP "+http.StatusText(status)+" fails immediately without fallback", func(t *testing.T) {
			calls := 0
			rt := registryTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if !strings.Contains(r.URL.Path, "/repositories/octogee-gateway-runtime/") {
					t.Fatalf("must not fall back on HTTP %d, saw request %s", status, r.URL.Path)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			})
			authority := &registryAuthority{
				cfg:    registryConfig{ProjectID: "test", Location: "us-central1", Repository: "octogee-gateway-runtime"},
				tokens: compute.StaticTokenProvider{Token: "fixture"},
				client: &http.Client{Transport: rt},
			}
			_, err := authority.ResolveBySourceSHA(context.Background(), sha)
			if err == nil {
				t.Fatalf("expected error for HTTP %d", status)
			}
			if calls != 1 {
				t.Fatalf("expected exactly 1 primary lookup without fallback, got %d", calls)
			}
		})
	}

	t.Run("primary network error fails immediately without fallback", func(t *testing.T) {
		calls := 0
		netErr := errors.New("dial tcp: connection refused")
		rt := registryTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if !strings.Contains(r.URL.Path, "/repositories/octogee-gateway-runtime/") {
				t.Fatalf("must not fall back on network error, saw request %s", r.URL.Path)
			}
			return nil, netErr
		})
		authority := &registryAuthority{
			cfg:    registryConfig{ProjectID: "test", Location: "us-central1", Repository: "octogee-gateway-runtime"},
			tokens: compute.StaticTokenProvider{Token: "fixture"},
			client: &http.Client{Transport: rt},
		}
		_, err := authority.ResolveBySourceSHA(context.Background(), sha)
		if !errors.Is(err, netErr) {
			t.Fatalf("expected network error, got %v", err)
		}
		if calls != 1 {
			t.Fatalf("expected exactly 1 primary lookup without fallback, got %d", calls)
		}
	})

	t.Run("404 in both primary and legacy octogee repo returns 404 error", func(t *testing.T) {
		var seenPaths []string
		rt := registryTransport(func(r *http.Request) (*http.Response, error) {
			seenPaths = append(seenPaths, r.URL.Path)
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		})
		authority := &registryAuthority{
			cfg:    registryConfig{ProjectID: "test", Location: "us-central1", Repository: "octogee-gateway-runtime"},
			tokens: compute.StaticTokenProvider{Token: "fixture"},
			client: &http.Client{Transport: rt},
		}
		_, err := authority.ResolveBySourceSHA(context.Background(), sha)
		if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
			t.Fatalf("expected HTTP 404 error, got %v", err)
		}
		if len(seenPaths) != 2 ||
			!strings.Contains(seenPaths[0], "/repositories/octogee-gateway-runtime/") ||
			!strings.Contains(seenPaths[1], "/repositories/octogee/") {
			t.Fatalf("expected primary then legacy lookup, got %v", seenPaths)
		}
	})

	t.Run("legacy fallback rejects manifest claiming mismatched repository", func(t *testing.T) {
		mismatchedFx := makeReleaseFixture(t, sha, primaryRepoURL, ocSHA, "5", "6", "7")
		rt := registryTransport(func(r *http.Request) (*http.Response, error) {
			if resp, ok := serveReleaseFixture("octogee-gateway-runtime", sha, nil, r); ok {
				return resp, nil
			}
			if resp, ok := serveReleaseFixture("octogee", sha, &mismatchedFx, r); ok {
				return resp, nil
			}
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		})
		authority := &registryAuthority{
			cfg:    registryConfig{ProjectID: "test", Location: "us-central1", Repository: "octogee-gateway-runtime"},
			tokens: compute.StaticTokenProvider{Token: "fixture"},
			client: &http.Client{Transport: rt},
		}
		_, err := authority.ResolveBySourceSHA(context.Background(), sha)
		if err == nil || !strings.Contains(err.Error(), "inconsistent release coordinates") {
			t.Fatalf("expected coordinate mismatch error, got %v", err)
		}
	})
}

func TestResolveManifestFromImmutableRegistry(t *testing.T) {
	sha := strings.Repeat("a", 40)
	repo := "us-central1-docker.pkg.dev/test/repo"
	digest := "sha256:" + strings.Repeat("b", 64)
	payload, _ := json.Marshal(map[string]any{"sourceSha": sha, "repository": repo, "openclawVersion": "2026.12.13", "openclawSourceSha": sha, "surfaces": map[string]any{"gateway": map[string]string{"octogee-gateway": digest, "gateway-edge": digest, "octogee-gateway-builder": digest}, "platform": map[string]string{}}})
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "release-digest-manifest.json", Size: int64(len(payload)), Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	tw.Write(payload)
	tw.Close()
	gz.Close()
	layer := buf.Bytes()
	manifest, _ := json.Marshal(map[string]any{"layers": []map[string]string{{"digest": contentDigest(layer)}}})
	md := contentDigest(manifest)
	rt := registryTransport(func(r *http.Request) (*http.Response, error) {
		var data []byte
		switch {
		case strings.HasSuffix(r.URL.Path, "/tags/"+sha):
			data = []byte(`{"version":"repo/versions/` + md + `"}`)
		case strings.HasSuffix(r.URL.Path, "/manifests/"+md):
			data = manifest
		case strings.Contains(r.URL.Path, "/blobs/"):
			data = layer
		default:
			t.Fatalf("unexpected URL %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	authority := registryAuthority{cfg: registryConfig{ProjectID: "test", Location: "us-central1", Repository: "repo"}, tokens: compute.StaticTokenProvider{Token: "fixture"}, client: &http.Client{Transport: rt}}
	res, err := authority.ResolveBySourceSHA(context.Background(), sha)
	if err != nil || res.ManifestDigest != md || res.Payload["imageTag"] != "aaaaaaa-oc2026.12.13@"+digest || res.PayloadHash == "" {
		t.Fatalf("unexpected digest manifest %+v %v", res, err)
	}
	layer[0] ^= 1
	if _, err := authority.ResolveBySourceSHA(context.Background(), sha); err == nil {
		t.Fatal("accepted changed layer")
	}
}
func TestNamespaceRespectsChart(t *testing.T) {
	if namespaceFor(map[string]string{"NAMESPACE": "wrong", "K8S_NAMESPACE": "fixture-namespace"}) != "fixture-namespace" {
		t.Fatal("chart namespace ignored")
	}
}

func TestGatewayNamespaceForPrefersExplicitAndFallsBack(t *testing.T) {
	if got := GatewayNamespaceFor(map[string]string{
		"K8S_NAMESPACE":     "control-ns",
		"GATEWAY_NAMESPACE": "  control-ns-gateways  ",
	}); got != "control-ns-gateways" {
		t.Fatalf("expected GATEWAY_NAMESPACE override, got %q", got)
	}

	if got := GatewayNamespaceFor(map[string]string{
		"K8S_NAMESPACE":     "control-ns",
		"GATEWAY_NAMESPACE": "   ",
	}); got != "control-ns" {
		t.Fatalf("expected fallback to K8S_NAMESPACE when GATEWAY_NAMESPACE blank, got %q", got)
	}

	if got := GatewayNamespaceFor(map[string]string{
		"NAMESPACE": "fallback-ns",
	}); got != "fallback-ns" {
		t.Fatalf("expected fallback to NAMESPACE, got %q", got)
	}
}

func TestDeploymentReconcilerGatewayNS(t *testing.T) {
	isolated := deploymentReconciler{namespace: "control-ns", gatewayNamespace: "control-ns-gateways"}
	if got := isolated.gatewayNS(); got != "control-ns-gateways" {
		t.Fatalf("expected isolated gateway namespace, got %q", got)
	}

	shared := deploymentReconciler{namespace: "control-ns"}
	if got := shared.gatewayNS(); got != "control-ns" {
		t.Fatalf("expected fallback to control-plane namespace, got %q", got)
	}
}
