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
	"os"
	"os/exec"
	"path/filepath"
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

type staticProbeRunner struct{ outputs map[string]string }

func (r staticProbeRunner) Run(_ context.Context, _ string, args ...string) (string, string, error) {
	return r.outputs[args[len(args)-1]], "", nil
}

func TestCompareProbesRejectsMalformedTargetProof(t *testing.T) {
	runner := staticProbeRunner{outputs: map[string]string{
		"source": strings.Repeat("a", 64),
		"target": "not-a-sha256",
	}}
	err := compareProbes(t.Context(), runner, "ns", surge.SurgePod{Name: "one", UID: "source"}, surge.SurgePod{Name: "two", UID: "target"}, false)
	if err == nil || errors.Is(err, migration.ErrRuntimeDifferent) {
		t.Fatalf("expected unavailable error for malformed target digest, got %v", err)
	}
}

func runDualRuntimeProbe(t *testing.T, script string, fixture map[string]any) (string, error) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	rawFixture, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	shimPath := filepath.Join(t.TempDir(), "fs-shim.cjs")
	shim := `
const fs = require("node:fs");
const fixture = JSON.parse(process.env.FIXTURE);
const files = fixture.files || {};
const dirs = fixture.dirs || {};
const links = fixture.links || {};
const enoent = p => Object.assign(new Error("ENOENT: " + p), { code: "ENOENT" });
const mkStat = (kind, meta = {}) => ({
  ino: meta.ino ?? 1,
  mode: meta.mode ?? (kind === "dir" ? 0o40755 : kind === "link" ? 0o120777 : 0o100555),
  uid: meta.uid ?? 0,
  gid: meta.gid ?? 0,
  size: kind === "file" ? Buffer.byteLength(meta.content ?? "") : 0,
  mtimeMs: meta.mtimeMs ?? 1,
  isFile: () => kind === "file",
  isDirectory: () => kind === "dir",
  isSymbolicLink: () => kind === "link",
});
let nextFd = 100;
const openFds = new Map();
fs.readdirSync = p => {
  if (Object.hasOwn(dirs, p)) return dirs[p];
  throw enoent(p);
};
fs.readFileSync = (p, enc) => {
  if (Object.hasOwn(files, p)) return enc ? files[p].content : Buffer.from(files[p].content);
  throw enoent(p);
};
fs.readlinkSync = p => {
  if (Object.hasOwn(links, p)) return links[p];
  throw enoent(p);
};
fs.realpathSync = p => {
  if (Object.hasOwn(links, p)) return links[p];
  if (Object.hasOwn(files, p) || Object.hasOwn(dirs, p)) return p;
  throw enoent(p);
};
fs.lstatSync = p => {
  if (Object.hasOwn(links, p)) return mkStat("link", { ino: 10 });
  if (Object.hasOwn(dirs, p)) return mkStat("dir", { ino: 20 });
  if (Object.hasOwn(files, p)) return mkStat("file", files[p]);
  throw enoent(p);
};
fs.openSync = p => {
  if (!Object.hasOwn(files, p)) throw enoent(p);
  const fd = nextFd++;
  openFds.set(fd, { entry: files[p], buf: Buffer.from(files[p].content), pos: 0 });
  return fd;
};
fs.fstatSync = fd => mkStat("file", openFds.get(fd).entry);
fs.readSync = (fd, target, offset, length) => {
  const st = openFds.get(fd);
  const n = Math.min(length, st.buf.length - st.pos);
  if (n > 0) st.buf.copy(target, offset, st.pos, st.pos + n);
  st.pos += n;
  return n;
};
fs.closeSync = fd => { openFds.delete(fd); };
`
	if err := os.WriteFile(shimPath, []byte(shim), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), node, "-r", shimPath, "-e", script, "pod-uid-1")
	cmd.Env = []string{
		"POD_UID=pod-uid-1",
		"GATEWAY_CLASS=shared",
		"FIXTURE=" + string(rawFixture),
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func TestOpenClawLaunchProbeDualRuntime(t *testing.T) {
	baseFixture := func(exe string, cmdline []string, env []string) map[string]any {
		return map[string]any{
			"dirs":  map[string]any{"/proc": []string{"1", "42"}},
			"links": map[string]any{"/proc/42/exe": exe},
			"files": map[string]any{
				"/proc/1/cmdline":  map[string]any{"content": "octogee-supervisor\x00"},
				"/proc/42/cmdline": map[string]any{"content": strings.Join(cmdline, "\x00") + "\x00"},
				"/proc/42/environ": map[string]any{"content": strings.Join(env, "\x00") + "\x00"},
			},
		}
	}
	nodeCmd := []string{"/usr/local/bin/node", "/usr/local/bin/openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	aotViaLink := []string{"/usr/local/bin/openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	aotDirect := []string{"/opt/openclaw-aot/openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	aotBareArgv0 := []string{"openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	baseEnv := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/home/node", "OPENCLAW_GATEWAY_TOKEN=tok-a", "OPENCLAW_AGENT_STORE_DSN=dsn-a"}

	nodeHash, err := runDualRuntimeProbe(t, launchProbe, baseFixture("/usr/local/bin/node", nodeCmd, baseEnv))
	if err != nil || !runtimeProof.MatchString(nodeHash) {
		t.Fatalf("node launch probe failed: %q %v", nodeHash, err)
	}
	aotHash1, err := runDualRuntimeProbe(t, launchProbe, baseFixture("/opt/openclaw-aot/openclaw", aotViaLink, baseEnv))
	if err != nil || !runtimeProof.MatchString(aotHash1) {
		t.Fatalf("aot symlink launch probe failed: %q %v", aotHash1, err)
	}
	aotHash2, err := runDualRuntimeProbe(t, launchProbe, baseFixture("/opt/openclaw-aot/openclaw", aotDirect, baseEnv))
	if err != nil || aotHash2 != aotHash1 {
		t.Fatalf("aot direct launch probe mismatch: %q vs %q (%v)", aotHash2, aotHash1, err)
	}
	aotWithWorkers := func(workerEnv []string) map[string]any {
		f := baseFixture("/opt/openclaw-aot/openclaw", aotBareArgv0, baseEnv)
		f["dirs"].(map[string]any)["/proc"] = []string{"1", "42", "81", "106"}
		f["links"].(map[string]any)["/proc/81/exe"] = "/opt/openclaw-aot/openclaw"
		f["links"].(map[string]any)["/proc/106/exe"] = "/opt/openclaw-aot/openclaw"
		f["files"].(map[string]any)["/proc/81/cmdline"] = map[string]any{"content": strings.Join([]string{"/opt/openclaw-aot/openclaw", "--no-install", "/opt/openclaw-aot/runtime/dist/infra/directory-watch-host.worker.js", "42"}, "\x00") + "\x00"}
		f["files"].(map[string]any)["/proc/81/environ"] = map[string]any{"content": strings.Join(workerEnv, "\x00") + "\x00"}
		f["files"].(map[string]any)["/proc/106/cmdline"] = map[string]any{"content": strings.Join([]string{"/opt/openclaw-aot/openclaw", "--no-install", "/opt/openclaw-aot/runtime/dist/process/spawn-broker/worker.js"}, "\x00") + "\x00"}
		f["files"].(map[string]any)["/proc/106/environ"] = map[string]any{"content": strings.Join(append(slices.Clone(workerEnv), "NODE_CHANNEL_FD=3"), "\x00") + "\x00"}
		return f
	}
	aotHash3, err := runDualRuntimeProbe(t, launchProbe, aotWithWorkers(baseEnv))
	if err != nil || !runtimeProof.MatchString(aotHash3) || aotHash3 == aotHash1 {
		t.Fatalf("aot bare argv0 with runtime workers failed: %q vs %q (%v)", aotHash3, aotHash1, err)
	}
	aotHash3ModifiedWorkerEnv, err := runDualRuntimeProbe(t, launchProbe, aotWithWorkers(append(slices.Clone(baseEnv), "LD_PRELOAD=/tmp/inject.so")))
	if err != nil || aotHash3ModifiedWorkerEnv == aotHash3 {
		t.Fatalf("expected modified worker runtime env to change launch hash: %q vs %q (%v)", aotHash3ModifiedWorkerEnv, aotHash3, err)
	}
	if aotHash1 == nodeHash {
		t.Fatal("expected Node and AOT launch hashes to differ")
	}

	rogueWorker := baseFixture("/opt/openclaw-aot/openclaw", aotBareArgv0, baseEnv)
	rogueWorker["dirs"].(map[string]any)["/proc"] = []string{"1", "42", "81"}
	rogueWorker["links"].(map[string]any)["/proc/81/exe"] = "/opt/openclaw-aot/openclaw"
	rogueWorker["files"].(map[string]any)["/proc/81/cmdline"] = map[string]any{"content": strings.Join([]string{"/opt/openclaw-aot/openclaw", "--no-install", "/opt/openclaw-aot/runtime/dist/../../tmp/evil.js"}, "\x00") + "\x00"}
	rogueWorker["files"].(map[string]any)["/proc/81/environ"] = map[string]any{"content": strings.Join(baseEnv, "\x00") + "\x00"}
	if _, err := runDualRuntimeProbe(t, launchProbe, rogueWorker); err == nil {
		t.Fatal("expected path-traversal worker script to fail")
	}
	if _, err := runDualRuntimeProbe(t, launchProbe, baseFixture("/usr/local/bin/other", aotBareArgv0, baseEnv)); err == nil {
		t.Fatal("expected bare argv0 with unexpected executable to fail")
	}

	credDiffHash, err := runDualRuntimeProbe(t, launchProbe, baseFixture("/opt/openclaw-aot/openclaw", aotViaLink, []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/home/node", "OPENCLAW_GATEWAY_TOKEN=tok-b", "OPENCLAW_AGENT_STORE_DSN=dsn-b"}))
	if err != nil || credDiffHash != aotHash1 {
		t.Fatalf("expected local credentials excluded from hash: %q vs %q (%v)", credDiffHash, aotHash1, err)
	}
	for _, extra := range []string{"BUN_CONFIG_NO_CLEAR_TERMINAL_ON_RELOAD=1", "GIGACAGE_ENABLED=0"} {
		h, err := runDualRuntimeProbe(t, launchProbe, baseFixture("/opt/openclaw-aot/openclaw", aotViaLink, append(slices.Clone(baseEnv), extra)))
		if err != nil || h == aotHash1 {
			t.Fatalf("expected %s to change launch hash: %q vs %q (%v)", extra, h, aotHash1, err)
		}
	}
	if _, err := runDualRuntimeProbe(t, launchProbe, baseFixture("/usr/local/bin/other", aotViaLink, baseEnv)); err == nil {
		t.Fatal("expected unexpected executable to fail")
	}
}

func TestOpenClawFingerprintProbeDualRuntimeAndRWXGuard(t *testing.T) {
	makeFixture := func(exe string, cmdline []string, maps string, includeNodeRoot, includeAotRoot bool) map[string]any {
		dirs := map[string]any{"/proc": []string{"42"}}
		links := map[string]any{"/proc/42/exe": exe}
		files := map[string]any{
			"/proc/42/cmdline": map[string]any{"content": strings.Join(cmdline, "\x00") + "\x00"},
			"/proc/42/maps":    map[string]any{"content": maps},
		}
		if includeNodeRoot {
			dirs["/usr/local/lib/node_modules/openclaw"] = []string{"openclaw.mjs"}
			files["/usr/local/lib/node_modules/openclaw/openclaw.mjs"] = map[string]any{"content": "node-entry", "ino": 101}
			files["/usr/local/bin/node"] = map[string]any{"content": "node-bin", "ino": 102}
			links["/usr/local/bin/openclaw"] = "/usr/local/lib/node_modules/openclaw/openclaw.mjs"
		}
		if includeAotRoot {
			dirs["/opt/openclaw-aot"] = []string{"openclaw"}
			files["/opt/openclaw-aot/openclaw"] = map[string]any{"content": "\x7fELF-aot", "ino": 201}
			links["/usr/local/bin/openclaw"] = "/opt/openclaw-aot/openclaw"
		}
		return map[string]any{"dirs": dirs, "links": links, "files": files}
	}

	nodeCmd := []string{"/usr/local/bin/node", "/usr/local/bin/openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	nodeMaps := "5500-5600 r-xp 00000000 08:01 1 /usr/local/bin/node\n7f00-7f01 rwxp 00000000 00:00 0\n"
	if got, err := runDualRuntimeProbe(t, runtimeProbe, makeFixture("/usr/local/bin/node", nodeCmd, nodeMaps, true, false)); err != nil || !runtimeProof.MatchString(got) {
		t.Fatalf("node fingerprint failed: %q %v", got, err)
	}
	if _, err := runDualRuntimeProbe(t, runtimeProbe, makeFixture("/usr/local/bin/node", nodeCmd, nodeMaps, false, true)); err == nil {
		t.Fatal("expected node process missing nativePackage to fail")
	}

	aotCmd := []string{"/usr/local/bin/openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	aotDirectCmd := []string{"/opt/openclaw-aot/openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	aotBareCmd := []string{"openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	aotCleanMaps := "5500-5600 r-xp 00000000 08:01 1 /opt/openclaw-aot/openclaw\n7f00-7f01 ---p 00000000 00:00 0\n7f02-7f03 rw-p 00000000 00:00 0 [heap]\n"
	aotHash1, err := runDualRuntimeProbe(t, runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotCmd, aotCleanMaps, false, true))
	if err != nil || !runtimeProof.MatchString(aotHash1) {
		t.Fatalf("aot fingerprint failed: %q %v", aotHash1, err)
	}
	aotHash2, err := runDualRuntimeProbe(t, runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotDirectCmd, aotCleanMaps, false, true))
	if err != nil || aotHash2 != aotHash1 {
		t.Fatalf("aot direct fingerprint mismatch: %q vs %q (%v)", aotHash2, aotHash1, err)
	}
	aotWorkersFixture := makeFixture("/opt/openclaw-aot/openclaw", aotBareCmd, aotCleanMaps, false, true)
	aotWorkersFixture["dirs"].(map[string]any)["/proc"] = []string{"42", "81", "106"}
	aotWorkersFixture["links"].(map[string]any)["/proc/81/exe"] = "/opt/openclaw-aot/openclaw"
	aotWorkersFixture["links"].(map[string]any)["/proc/106/exe"] = "/opt/openclaw-aot/openclaw"
	aotWorkersFixture["files"].(map[string]any)["/proc/81/cmdline"] = map[string]any{"content": strings.Join([]string{"/opt/openclaw-aot/openclaw", "--no-install", "/opt/openclaw-aot/runtime/dist/infra/directory-watch-host.worker.js", "42"}, "\x00") + "\x00"}
	aotWorkersFixture["files"].(map[string]any)["/proc/81/maps"] = map[string]any{"content": aotCleanMaps}
	aotWorkersFixture["files"].(map[string]any)["/proc/106/cmdline"] = map[string]any{"content": strings.Join([]string{"/opt/openclaw-aot/openclaw", "--no-install", "/opt/openclaw-aot/runtime/dist/process/spawn-broker/worker.js"}, "\x00") + "\x00"}
	aotWorkersFixture["files"].(map[string]any)["/proc/106/maps"] = map[string]any{"content": aotCleanMaps}
	aotHash3, err := runDualRuntimeProbe(t, runtimeProbe, aotWorkersFixture)
	if err != nil || aotHash3 != aotHash1 {
		t.Fatalf("aot bare argv0 with runtime workers fingerprint mismatch: %q vs %q (%v)", aotHash3, aotHash1, err)
	}
	aotWorkerRWX := makeFixture("/opt/openclaw-aot/openclaw", aotBareCmd, aotCleanMaps, false, true)
	aotWorkerRWX["dirs"].(map[string]any)["/proc"] = []string{"42", "81"}
	aotWorkerRWX["links"].(map[string]any)["/proc/81/exe"] = "/opt/openclaw-aot/openclaw"
	aotWorkerRWX["files"].(map[string]any)["/proc/81/cmdline"] = map[string]any{"content": strings.Join([]string{"/opt/openclaw-aot/openclaw", "--no-install", "/opt/openclaw-aot/runtime/dist/infra/directory-watch-host.worker.js", "42"}, "\x00") + "\x00"}
	aotWorkerRWX["files"].(map[string]any)["/proc/81/maps"] = map[string]any{"content": aotCleanMaps + "7f10-7f11 rwxp 00000000 00:00 0\n"}
	if _, err := runDualRuntimeProbe(t, runtimeProbe, aotWorkerRWX); err == nil {
		t.Fatal("expected AOT worker with rwxp mapping to fail")
	}
	aotRogueWorker := makeFixture("/opt/openclaw-aot/openclaw", aotBareCmd, aotCleanMaps, false, true)
	aotRogueWorker["dirs"].(map[string]any)["/proc"] = []string{"42", "81"}
	aotRogueWorker["links"].(map[string]any)["/proc/81/exe"] = "/opt/openclaw-aot/openclaw"
	aotRogueWorker["files"].(map[string]any)["/proc/81/cmdline"] = map[string]any{"content": strings.Join([]string{"/opt/openclaw-aot/openclaw", "--no-install", "/opt/openclaw-aot/runtime/dist/../../tmp/evil.js"}, "\x00") + "\x00"}
	if _, err := runDualRuntimeProbe(t, runtimeProbe, aotRogueWorker); err == nil {
		t.Fatal("expected path-traversal worker script in fingerprint probe to fail")
	}

	aotExtraMapped := makeFixture("/opt/openclaw-aot/openclaw", aotBareCmd, aotCleanMaps+"5700-5800 r-xp 00000000 08:01 3 /usr/lib/x86_64-linux-gnu/libc.so.6\n", false, true)
	aotExtraMapped["files"].(map[string]any)["/usr/lib/x86_64-linux-gnu/libc.so.6"] = map[string]any{"content": "libc-bytes", "ino": 202}
	aotHashWithLibc, err := runDualRuntimeProbe(t, runtimeProbe, aotExtraMapped)
	if err != nil || !runtimeProof.MatchString(aotHashWithLibc) || aotHashWithLibc == aotHash1 {
		t.Fatalf("expected mapped system library outside imageRoots to hash cleanly and differ: %q vs %q (%v)", aotHashWithLibc, aotHash1, err)
	}
	aotExtraMappedChanged := makeFixture("/opt/openclaw-aot/openclaw", aotBareCmd, aotCleanMaps+"5700-5800 r-xp 00000000 08:01 3 /usr/lib/x86_64-linux-gnu/libc.so.6\n", false, true)
	aotExtraMappedChanged["files"].(map[string]any)["/usr/lib/x86_64-linux-gnu/libc.so.6"] = map[string]any{"content": "libc-bytes-modified", "ino": 202}
	aotHashWithLibcChanged, err := runDualRuntimeProbe(t, runtimeProbe, aotExtraMappedChanged)
	if err != nil || !runtimeProof.MatchString(aotHashWithLibcChanged) || aotHashWithLibcChanged == aotHashWithLibc {
		t.Fatalf("expected modifying mapped system library content to change fingerprint hash: %q vs %q (%v)", aotHashWithLibcChanged, aotHashWithLibc, err)
	}
	if _, err := runDualRuntimeProbe(t, runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotCmd, aotCleanMaps+"7f10-7f11 rwxp 00000000 00:00 0\n", false, true)); err == nil {
		t.Fatal("expected anonymous rwxp mapping in AOT mode to fail")
	}
	if _, err := runDualRuntimeProbe(t, runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotCmd, aotCleanMaps+"7f10-7f11 rwxp 00000000 08:01 2 /opt/openclaw-aot/openclaw\n", false, true)); err == nil {
		t.Fatal("expected file-backed rwxp mapping in AOT mode to fail")
	}
	if _, err := runDualRuntimeProbe(t, runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotCmd, "5500-5600 r-xp 00000000 08:01 1 /usr/local/bin/node\n", true, true)); err == nil {
		t.Fatal("expected AOT process without /opt/openclaw-aot/openclaw mapped to fail")
	}
	if _, err := runDualRuntimeProbe(t, runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotCmd, aotCleanMaps, true, false)); err == nil {
		t.Fatal("expected AOT process missing /opt/openclaw-aot root to fail")
	}
}
