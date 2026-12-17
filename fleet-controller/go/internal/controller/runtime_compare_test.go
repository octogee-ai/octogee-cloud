package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestMixedSharedRuntimeComparison(t *testing.T) {
	const host = "us-central1-docker.pkg.dev"
	const repo = "test/repo/octogee-gateway"
	blobs := map[string][]byte{}
	put := func(v any) map[string]any {
		data, ok := v.([]byte)
		if !ok {
			data, _ = json.Marshal(v)
		}
		hash := contentDigest(data)
		blobs[hash] = data
		return map[string]any{"digest": hash, "size": len(data)}
	}
	layer := func(name, content string) (map[string]any, string) {
		var raw, compressed bytes.Buffer
		tw := tar.NewWriter(&raw)
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(content)), Mode: 0644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(&compressed)
		if _, err := gz.Write(raw.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return put(compressed.Bytes()), contentDigest(raw.Bytes())
	}
	common, base := layer("usr/local/bin/node", "same")
	build := func(name, content, env string, corrupt bool) surge.SurgePod {
		suffix, diff := layer(name, content)
		if corrupt {
			diff = base
		}
		cfg := put(map[string]any{"config": map[string]any{"Env": []any{"BUILD_SHA=" + content, "PATH=" + env}, "Entrypoint": []string{"/entrypoint"}}, "os": "linux", "architecture": "amd64", "rootfs": map[string]any{"type": "layers", "diff_ids": []string{base, diff}}})
		manifest := put(map[string]any{"schemaVersion": 2, "layers": []any{common, suffix}, "config": cfg})
		return surge.SurgePod{ObservedGatewayImage: host + "/" + repo + "@" + manifest["digest"].(string)}
	}
	requests := 0
	transport := registryTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Host != host || !strings.HasPrefix(req.URL.Path, "/v2/"+repo+"/") || req.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("wrong registry request")
		}
		digest := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		if digest == common["digest"] {
			t.Fatal("downloaded common image layers")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(blobs[digest]))}, nil
	})
	registry := registryAuthority{cfg: registryConfig{ProjectID: "test", Location: "us-central1", Repository: "repo"}, tokens: compute.StaticTokenProvider{Token: "fixture"}, client: &http.Client{Transport: transport}}
	src := build("app/gateway", "old", "a", false)
	for _, tc := range []struct {
		name, path, env          string
		corrupt, allowed, budget bool
	}{
		{"irrelevant change", "app/gateway", "a", false, true, false},
		{"native executable", "usr/local/bin/node", "a", false, false, false},
		{"native extension", "octogee/extensions/demo", "a", false, false, false},
		{"whiteout", "usr/local/.wh.bin", "a", false, false, true},
		{"invalid path", "../lib/foo", "a", false, false, false},
		{"wrong diff id", "app/gateway", "a", true, false, false},
		{"launch change", "app/gateway", "b", false, false, false},
	} {
		target := build(tc.path, "new", tc.env, tc.corrupt)
		err := registry.compareGatewayImages(t.Context(), src, target)
		changed := tc.name == "native executable" || tc.name == "native extension" || tc.name == "launch change"
		if (err == nil) != tc.allowed || errors.Is(err, migration.ErrRuntimeBudget) != tc.budget || errors.Is(err, migration.ErrRuntimeDifferent) != changed {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	requests = 0
	wrong := src
	wrong.ObservedGatewayImage = "other/" + src.ObservedGatewayImage
	if err := registry.compareGatewayImages(t.Context(), src, wrong); err == nil || requests != 0 {
		t.Fatal("queried a non-central digest")
	}
}

type launchRunner struct{ mismatch bool }

func (r launchRunner) Run(_ context.Context, cmd string, args ...string) (string, string, error) {
	if cmd != "kubectl" || !slices.Contains(args, "gateway") || !slices.Contains(args, "/usr/local/bin/node") || !slices.Contains(args, "-e") || args[len(args)-1] == "" {
		return "", "", errors.New("invalid probe")
	}
	if r.mismatch && args[len(args)-1] == "target" {
		return strings.Repeat("b", 64), "", nil
	}
	return strings.Repeat("a", 64), "", nil
}
func TestLaunchProof(t *testing.T) {
	for _, full := range []bool{true, false} {
		for _, mismatch := range []bool{true, false} {
			err := compareProbes(t.Context(), launchRunner{mismatch}, "ns", surge.SurgePod{Name: "one", UID: "source"}, surge.SurgePod{Name: "two", UID: "target"}, full)
			if (err != nil) != mismatch || errors.Is(err, migration.ErrRuntimeDifferent) != mismatch {
				t.Fatalf("%t %t %v", full, mismatch, err)
			}
		}
	}
}

type countingProbeRunner struct {
	calls    atomic.Int32
	failOnce atomic.Bool
	mismatch bool
}

func (r *countingProbeRunner) Run(_ context.Context, _ string, args ...string) (string, string, error) {
	r.calls.Add(1)
	if r.failOnce.Swap(false) {
		return "", "", errors.New("transient exec error")
	}
	if r.mismatch && args[len(args)-1] == "target" {
		return strings.Repeat("b", 64), "", nil
	}
	return strings.Repeat("a", 64), "", nil
}

func TestMeasureSharedPairCachesDeterministicResultsAndSkipsTransientErrors(t *testing.T) {
	const host = "us-central1-docker.pkg.dev"
	const repo = "test/repo/octogee-gateway"
	blobs := map[string][]byte{}
	put := func(v any) map[string]any {
		data, ok := v.([]byte)
		if !ok {
			data, _ = json.Marshal(v)
		}
		hash := contentDigest(data)
		blobs[hash] = data
		return map[string]any{"digest": hash, "size": len(data)}
	}
	layer := func(name, content string) (map[string]any, string) {
		var raw, compressed bytes.Buffer
		tw := tar.NewWriter(&raw)
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(content)), Mode: 0644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(&compressed)
		if _, err := gz.Write(raw.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return put(compressed.Bytes()), contentDigest(raw.Bytes())
	}
	common, base := layer("usr/local/bin/node", "same")
	buildPod := func(name, uid, ip, path, content string) surge.SurgePod {
		suffix, diff := layer(path, content)
		cfg := put(map[string]any{"config": map[string]any{"Env": []any{"BUILD_SHA=" + content}, "Entrypoint": []string{"/entrypoint"}}, "os": "linux", "architecture": "amd64", "rootfs": map[string]any{"type": "layers", "diff_ids": []string{base, diff}}})
		manifest := put(map[string]any{"schemaVersion": 2, "layers": []any{common, suffix}, "config": cfg})
		img := host + "/" + repo + "@" + manifest["digest"].(string)
		return surge.SurgePod{Name: name, UID: uid, PodIP: ip, Ready: true, GatewayContainerRunning: true, Image: img, EdgeImage: img, ObservedGatewayImage: img, ObservedEdgeImage: img, GatewayContainerID: uid + "-gateway", EdgeContainerID: uid + "-gateway-edge"}
	}

	var registryReqs atomic.Int32
	var failRegistry atomic.Bool
	transport := registryTransport(func(req *http.Request) (*http.Response, error) {
		registryReqs.Add(1)
		if failRegistry.Swap(false) {
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("unavailable"))}, nil
		}
		digest := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(blobs[digest]))}, nil
	})
	src := buildPod("pod-src", "source", "10.0.0.1", "app/gateway", "old")
	dstOK := buildPod("pod-dst", "target", "10.0.0.2", "app/gateway", "new")
	dstDiff := buildPod("pod-diff", "target-diff", "10.0.0.3", "usr/local/bin/node", "changed")

	probes := &countingProbeRunner{}
	d := &deploymentReconciler{
		namespace:   "ns",
		registry:    &registryAuthority{cfg: registryConfig{ProjectID: "test", Location: "us-central1", Repository: "repo"}, tokens: compute.StaticTokenProvider{Token: "fixture"}, client: &http.Client{Transport: transport}},
		k8s:         kube.NewClient("ns", &sharedRebuildPods{endpoints: map[string]surge.SurgePod{"shared-a": src, "shared-b": dstOK}}),
		probeRunner: probes,
	}
	state := migration.MoveState{Request: migration.HandoffRequest{From: "shared-a", To: "shared-b"}}

	failRegistry.Store(true)
	if err := d.measureSharedPair(t.Context(), state, src, dstOK); err == nil {
		t.Fatal("expected transient registry error")
	}
	probes.failOnce.Store(true)
	if err := d.measureSharedPair(t.Context(), state, src, dstOK); err == nil {
		t.Fatal("expected transient probe error")
	}
	if err := d.measureSharedPair(t.Context(), state, src, dstOK); err != nil {
		t.Fatalf("expected compatible pair after transient failures, got %v", err)
	}
	reqsAfterFirst := registryReqs.Load()
	probesAfterFirst := probes.calls.Load()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := d.measureSharedPair(t.Context(), state, src, dstOK); err != nil {
				t.Errorf("cached compatible call failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if registryReqs.Load() != reqsAfterFirst || probes.calls.Load() != probesAfterFirst {
		t.Fatalf("cache miss: registry %d->%d probes %d->%d", reqsAfterFirst, registryReqs.Load(), probesAfterFirst, probes.calls.Load())
	}

	if err := d.measureSharedPair(t.Context(), state, src, dstDiff); !errors.Is(err, migration.ErrRuntimeDifferent) {
		t.Fatalf("expected ErrRuntimeDifferent, got %v", err)
	}
	reqsAfterDiff := registryReqs.Load()
	if err := d.measureSharedPair(t.Context(), state, src, dstDiff); !errors.Is(err, migration.ErrRuntimeDifferent) {
		t.Fatalf("expected cached ErrRuntimeDifferent, got %v", err)
	}
	if registryReqs.Load() != reqsAfterDiff {
		t.Fatalf("ErrRuntimeDifferent was not cached: %d->%d", reqsAfterDiff, registryReqs.Load())
	}

	for i := range maxSharedPairCacheEntries + 10 {
		d.storeSharedPair(fmt.Sprintf("img-%d\x00dst-%d", i, i), nil)
	}
	d.sharedPairMu.Lock()
	size := len(d.sharedPairCache)
	d.sharedPairMu.Unlock()
	if size != maxSharedPairCacheEntries {
		t.Fatalf("cache size = %d, want %d", size, maxSharedPairCacheEntries)
	}
}
