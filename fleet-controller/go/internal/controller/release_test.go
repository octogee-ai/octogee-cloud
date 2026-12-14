package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

type registryTransport func(*http.Request) (*http.Response, error)

func (f registryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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
