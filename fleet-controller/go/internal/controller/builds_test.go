package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

func TestGatewayBuildInventory(t *testing.T) {
	const path = "/v1/projects/test/locations/us-central1/repositories/repo/dockerImages"
	prefix := strings.TrimPrefix(path, "/v1/") + "/"
	d1, d2 := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	calls := 0
	rt := registryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Host != "artifactregistry.googleapis.com" || r.URL.Path != path || q.Get("orderBy") != "update_time desc" || q.Get("pageSize") != "200" {
			t.Fatal("unexpected registry request")
		}
		image := func(service, digest, stamp string, tags ...string) any {
			return map[string]any{"name": prefix + service + "@" + digest, "uploadTime": stamp, "tags": tags}
		}
		page := map[string]any{}
		switch calls {
		case 1:
			page["nextPageToken"] = "next +/"
			page["dockerImages"] = []any{
				image("octogee-gateway-builder", d2, "2026-12-12T04:05:00Z", "ddddddd"),
				image("octogee-gateway", d1, "2026-12-12T04:00:00Z", "abcdef0", "keep-test", "latest", "bcdef01-oc2026.12.12"),
			}
		case 2:
			if q.Get("pageToken") != "next +/" {
				t.Fatal("missing page token")
			}
			page["dockerImages"] = []any{
				image("octogee-gateway", d2, "2026-12-12T04:00:00.123Z", "abcdef0"),
				image("octogee-gateway", d1, "2026-12-11T03:00:00Z", "ccccccc"),
			}
		default:
			t.Fatal("unnecessary page")
		}
		b, _ := json.Marshal(page)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	})
	a := registryAuthority{cfg: registryConfig{"test", "us-central1", "repo"}, tokens: compute.StaticTokenProvider{Token: "fixture"}, client: &http.Client{Transport: rt}}
	got, err := a.listGatewayBuilds(context.Background(), "octogee-gateway", 2)
	if err != nil || calls != 2 || len(got) != 2 || got[0].Digest != d2 || got[1].Digest != d1 {
		t.Fatalf("build inventory %+v %v", got, err)
	}
	// Decode as the Fleet CLI does, independently of the server's JSON tags.
	b, _ := json.Marshal(got)
	var cli []struct{ Tag, PushedAt, Digest string }
	if err := json.Unmarshal(b, &cli); err != nil || cli[0].Tag != "abcdef0" || cli[0].PushedAt != "2026-12-12T04:00:00.123Z" || cli[1].Tag != "bcdef01-oc2026.12.12" {
		t.Fatalf("CLI inventory %s", b)
	}
}

func TestGatewayBuildInventoryFailsClosed(t *testing.T) {
	var local *registryAuthority
	if builds, err := local.listGatewayBuilds(context.Background(), "gateway-edge", 1); err != nil || len(builds) != 0 {
		t.Fatal("local installation queried the registry")
	}
	calls := 0
	rt := registryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("body-detail"))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"nextPageToken":"loop"}`))}, nil
	})
	a := registryAuthority{cfg: registryConfig{"test", "us-central1", "repo"}, tokens: compute.StaticTokenProvider{Token: "fixture"}, client: &http.Client{Transport: rt}}
	if _, err := a.listGatewayBuilds(context.Background(), "gateway-edge", 1); err == nil || strings.Contains(err.Error(), "body-detail") {
		t.Fatalf("unexpected error %v", err)
	}
	if _, err := a.listGatewayBuilds(context.Background(), "gateway-edge", 1); err != nil || calls != 11 {
		t.Fatalf("unbounded page count %d %v", calls, err)
	}
}
