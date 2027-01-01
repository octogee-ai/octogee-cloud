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
	"strconv"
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
	repo := "test/repo/octogee-gateway"
	blobs := map[string][]byte{}
	home := map[string]string{}
	put := func(v any) map[string]any {
		data, ok := v.([]byte)
		if !ok {
			data, _ = json.Marshal(v)
		}
		hash := contentDigest(data)
		blobs[hash] = data
		home[hash] = repo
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
		digest := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		if req.URL.Host != host || !strings.HasPrefix(req.URL.Path, "/v2/"+home[digest]+"/") || req.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("wrong registry request")
		}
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
	repo = "test/split-repo/octogee-gateway"
	if err := registry.compareGatewayImages(t.Context(), src, build("app/gateway", "moved", "a", false)); err != nil {
		t.Errorf("same runtime in another repository: %v", err)
	}
	if err := registry.compareGatewayImages(t.Context(), src, build("usr/local/bin/node", "moved", "a", false)); !errors.Is(err, migration.ErrRuntimeDifferent) {
		t.Errorf("different runtime in another repository: %v", err)
	}
	requests = 0
	_, digest, _ := strings.Cut(src.ObservedGatewayImage, "@")
	for _, image := range []string{
		"other/" + src.ObservedGatewayImage,
		host + "/other/repo/octogee-gateway@" + digest,
		host + "/test/repo/nested/octogee-gateway@" + digest,
		host + "/test/repo/octogee-gateway-builder@" + digest,
	} {
		wrong := surge.SurgePod{ObservedGatewayImage: image}
		if registry.compareGatewayImages(t.Context(), src, wrong) == nil || registry.compareGatewayImages(t.Context(), wrong, src) == nil || requests != 0 {
			t.Errorf("queried %s", image)
		}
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

// probeFilesystem is a Node module that answers the probes' file reads from a fixture.
const probeFilesystem = `
const fs = require("node:fs");
module.exports = fixture => {
  const stub = {};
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
  stub.readdirSync = p => {
    if (p === "/proc" && fixture.procScans) return fixture.procScans.length > 1 ? fixture.procScans.shift() : fixture.procScans[0];
    if (Object.hasOwn(dirs, p)) return dirs[p];
    throw enoent(p);
  };
  stub.readFileSync = (p, enc) => {
    if (files[p]?.error) throw Object.assign(new Error(p), { code: files[p].error });
    if (files[p]?.contents?.length) files[p].content = files[p].contents.shift();
    if (Object.hasOwn(files, p)) return enc ? files[p].content : Buffer.from(files[p].content);
    throw enoent(p);
  };
  stub.readlinkSync = p => {
    if (Object.hasOwn(links, p)) return links[p];
    throw enoent(p);
  };
  stub.realpathSync = p => {
    if (Object.hasOwn(links, p)) return links[p];
    if (Object.hasOwn(files, p) || Object.hasOwn(dirs, p)) return p;
    throw enoent(p);
  };
  stub.lstatSync = p => {
    if (Object.hasOwn(links, p)) return mkStat("link", { ino: 10 });
    if (Object.hasOwn(dirs, p)) return mkStat("dir", { ino: 20 });
    if (Object.hasOwn(files, p)) return mkStat("file", files[p]);
    throw enoent(p);
  };
  stub.openSync = p => {
    if (!Object.hasOwn(files, p)) throw enoent(p);
    const fd = nextFd++;
    openFds.set(fd, { entry: files[p], buf: Buffer.from(files[p].content), pos: 0 });
    return fd;
  };
  stub.fstatSync = fd => mkStat("file", openFds.get(fd).entry);
  stub.readSync = (fd, target, offset, length) => {
    const st = openFds.get(fd);
    const n = Math.min(length, st.buf.length - st.pos);
    if (n > 0) st.buf.copy(target, offset, st.pos, st.pos + n);
    st.pos += n;
    return n;
  };
  stub.closeSync = fd => { openFds.delete(fd); };
  return stub;
};
`

// probeHost runs one probe per input line, each with its own process and filesystem objects.
const probeHost = `
const fs = require("node:fs");
const filesystem = require(process.argv[1]);
require("node:readline").createInterface({ input: process.stdin }).on("line", line => {
  const { script, fixture } = JSON.parse(line);
  const result = { out: "", code: 0 };
  const exited = new Error("exited");
  const probe = {
    argv: [process.argv[0], "pod-uid-1"],
    env: { POD_UID: "pod-uid-1", GATEWAY_CLASS: "shared" },
    versions: process.versions,
    stdout: { write: text => { result.out += text; } },
    exit: code => { result.code ||= code; throw exited; },
  };
  const say = (...text) => { result.out += text.join(" ") + "\n"; };
  const probeConsole = { log: say, info: say, warn: say, error: say };
  const probeFs = Object.assign(Object.create(fs), filesystem(fixture));
  try {
    new Function("require", "process", "console", script)(name => name === "node:fs" ? probeFs : require(name), probe, probeConsole);
  } catch (error) {
    if (error !== exited) Object.assign(result, { code: 1, out: String(error.stack) });
  }
  result.code ||= probe.exitCode ?? 0;
  process.stdout.write(JSON.stringify(result) + "\n");
});
`

type probeRunner func(script string, fixture map[string]any) (string, error)

// startProbes gives a runner that keeps one Node process for the whole test, and one that starts
// the probe the way the gateway container does.
func startProbes(t *testing.T) (shared, alone probeRunner) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	dir := t.TempDir()
	filesystem, preload := filepath.Join(dir, "filesystem.cjs"), filepath.Join(dir, "preload.cjs")
	for path, source := range map[string]string{
		filesystem: probeFilesystem,
		preload:    `Object.assign(require("node:fs"), require("./filesystem.cjs")(JSON.parse(process.env.FIXTURE)));`,
	} {
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	host := exec.CommandContext(t.Context(), node, "-e", probeHost, filesystem)
	host.Env, host.Stderr = []string{}, os.Stderr
	in, err := host.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := host.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		_ = host.Wait() // The test's context may have ended it first.
	})
	requests, results := json.NewEncoder(in), json.NewDecoder(out)
	shared = func(script string, fixture map[string]any) (string, error) {
		t.Helper()
		var result struct {
			Out  string
			Code int
		}
		if err := requests.Encode(map[string]any{"script": script, "fixture": fixture}); err != nil {
			t.Fatal(err)
		}
		if err := results.Decode(&result); err != nil {
			t.Fatalf("probe host ended: %v", err)
		}
		if result.Code != 0 {
			return result.Out, fmt.Errorf("probe exit status %d", result.Code)
		}
		return result.Out, nil
	}
	alone = func(script string, fixture map[string]any) (string, error) {
		raw, err := json.Marshal(fixture)
		if err != nil {
			return "", err
		}
		cmd := exec.CommandContext(t.Context(), node, "-r", preload, "-e", script, "pod-uid-1")
		cmd.Env = []string{"POD_UID=pod-uid-1", "GATEWAY_CLASS=shared", "FIXTURE=" + string(raw)}
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	return shared, alone
}

func TestOpenClawLaunchProbeDualRuntime(t *testing.T) {
	runProbe, _ := startProbes(t)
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

	nodeHash, err := runProbe(launchProbe, baseFixture("/usr/local/bin/node", nodeCmd, baseEnv))
	if err != nil || !runtimeProof.MatchString(nodeHash) {
		t.Fatalf("node launch probe failed: %q %v", nodeHash, err)
	}
	aotHash1, err := runProbe(launchProbe, baseFixture("/opt/openclaw-aot/openclaw", aotViaLink, baseEnv))
	if err != nil || !runtimeProof.MatchString(aotHash1) {
		t.Fatalf("aot symlink launch probe failed: %q %v", aotHash1, err)
	}
	aotHash2, err := runProbe(launchProbe, baseFixture("/opt/openclaw-aot/openclaw", aotDirect, baseEnv))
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
	aotHash3, err := runProbe(launchProbe, aotWithWorkers(baseEnv))
	if err != nil || aotHash3 != aotHash1 {
		t.Fatalf("aot bare argv0 with runtime workers mismatch: %q vs %q (%v)", aotHash3, aotHash1, err)
	}
	aotHash3ModifiedWorkerEnv, err := runProbe(launchProbe, aotWithWorkers(append(slices.Clone(baseEnv), "LD_PRELOAD=/tmp/inject.so")))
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
	if _, err := runProbe(launchProbe, rogueWorker); err == nil {
		t.Fatal("expected path-traversal worker script to fail")
	}
	if _, err := runProbe(launchProbe, baseFixture("/usr/local/bin/other", aotBareArgv0, baseEnv)); err == nil {
		t.Fatal("expected bare argv0 with unexpected executable to fail")
	}

	credDiffHash, err := runProbe(launchProbe, baseFixture("/opt/openclaw-aot/openclaw", aotViaLink, []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/home/node", "OPENCLAW_GATEWAY_TOKEN=tok-b", "OPENCLAW_AGENT_STORE_DSN=dsn-b"}))
	if err != nil || credDiffHash != aotHash1 {
		t.Fatalf("expected local credentials excluded from hash: %q vs %q (%v)", credDiffHash, aotHash1, err)
	}
	for _, extra := range []string{"BUN_CONFIG_NO_CLEAR_TERMINAL_ON_RELOAD=1", "GIGACAGE_ENABLED=0"} {
		h, err := runProbe(launchProbe, baseFixture("/opt/openclaw-aot/openclaw", aotViaLink, append(slices.Clone(baseEnv), extra)))
		if err != nil || h == aotHash1 {
			t.Fatalf("expected %s to change launch hash: %q vs %q (%v)", extra, h, aotHash1, err)
		}
	}
	if _, err := runProbe(launchProbe, baseFixture("/usr/local/bin/other", aotViaLink, baseEnv)); err == nil {
		t.Fatal("expected unexpected executable to fail")
	}
}

func TestOpenClawFingerprintProbeDualRuntimeAndRWXGuard(t *testing.T) {
	runProbe, _ := startProbes(t)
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
	if got, err := runProbe(runtimeProbe, makeFixture("/usr/local/bin/node", nodeCmd, nodeMaps, true, false)); err != nil || !runtimeProof.MatchString(got) {
		t.Fatalf("node fingerprint failed: %q %v", got, err)
	}
	if _, err := runProbe(runtimeProbe, makeFixture("/usr/local/bin/node", nodeCmd, nodeMaps, false, true)); err == nil {
		t.Fatal("expected node process missing nativePackage to fail")
	}

	aotCmd := []string{"/usr/local/bin/openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	aotDirectCmd := []string{"/opt/openclaw-aot/openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	aotBareCmd := []string{"openclaw", "gateway", "run", "--bind", "lan", "--port", "18789"}
	aotCleanMaps := "5500-5600 r-xp 00000000 08:01 1 /opt/openclaw-aot/openclaw\n7f00-7f01 ---p 00000000 00:00 0\n7f02-7f03 rw-p 00000000 00:00 0 [heap]\n"
	aotHash1, err := runProbe(runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotCmd, aotCleanMaps, false, true))
	if err != nil || !runtimeProof.MatchString(aotHash1) {
		t.Fatalf("aot fingerprint failed: %q %v", aotHash1, err)
	}
	aotHash2, err := runProbe(runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotDirectCmd, aotCleanMaps, false, true))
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
	aotHash3, err := runProbe(runtimeProbe, aotWorkersFixture)
	if err != nil || aotHash3 != aotHash1 {
		t.Fatalf("aot bare argv0 with runtime workers fingerprint mismatch: %q vs %q (%v)", aotHash3, aotHash1, err)
	}
	aotWorkerRWX := makeFixture("/opt/openclaw-aot/openclaw", aotBareCmd, aotCleanMaps, false, true)
	aotWorkerRWX["dirs"].(map[string]any)["/proc"] = []string{"42", "81"}
	aotWorkerRWX["links"].(map[string]any)["/proc/81/exe"] = "/opt/openclaw-aot/openclaw"
	aotWorkerRWX["files"].(map[string]any)["/proc/81/cmdline"] = map[string]any{"content": strings.Join([]string{"/opt/openclaw-aot/openclaw", "--no-install", "/opt/openclaw-aot/runtime/dist/infra/directory-watch-host.worker.js", "42"}, "\x00") + "\x00"}
	aotWorkerRWX["files"].(map[string]any)["/proc/81/maps"] = map[string]any{"content": aotCleanMaps + "7f10-7f11 rwxp 00000000 00:00 0\n"}
	if _, err := runProbe(runtimeProbe, aotWorkerRWX); err == nil {
		t.Fatal("expected AOT worker with rwxp mapping to fail")
	}
	aotRogueWorker := makeFixture("/opt/openclaw-aot/openclaw", aotBareCmd, aotCleanMaps, false, true)
	aotRogueWorker["dirs"].(map[string]any)["/proc"] = []string{"42", "81"}
	aotRogueWorker["links"].(map[string]any)["/proc/81/exe"] = "/opt/openclaw-aot/openclaw"
	aotRogueWorker["files"].(map[string]any)["/proc/81/cmdline"] = map[string]any{"content": strings.Join([]string{"/opt/openclaw-aot/openclaw", "--no-install", "/opt/openclaw-aot/runtime/dist/../../tmp/evil.js"}, "\x00") + "\x00"}
	if _, err := runProbe(runtimeProbe, aotRogueWorker); err == nil {
		t.Fatal("expected path-traversal worker script in fingerprint probe to fail")
	}

	aotExtraMapped := makeFixture("/opt/openclaw-aot/openclaw", aotBareCmd, aotCleanMaps+"5700-5800 r-xp 00000000 08:01 3 /usr/lib/x86_64-linux-gnu/libc.so.6\n", false, true)
	aotExtraMapped["files"].(map[string]any)["/usr/lib/x86_64-linux-gnu/libc.so.6"] = map[string]any{"content": "libc-bytes", "ino": 202}
	aotHashWithLibc, err := runProbe(runtimeProbe, aotExtraMapped)
	if err != nil || !runtimeProof.MatchString(aotHashWithLibc) || aotHashWithLibc == aotHash1 {
		t.Fatalf("expected mapped system library outside imageRoots to hash cleanly and differ: %q vs %q (%v)", aotHashWithLibc, aotHash1, err)
	}
	aotExtraMappedChanged := makeFixture("/opt/openclaw-aot/openclaw", aotBareCmd, aotCleanMaps+"5700-5800 r-xp 00000000 08:01 3 /usr/lib/x86_64-linux-gnu/libc.so.6\n", false, true)
	aotExtraMappedChanged["files"].(map[string]any)["/usr/lib/x86_64-linux-gnu/libc.so.6"] = map[string]any{"content": "libc-bytes-modified", "ino": 202}
	aotHashWithLibcChanged, err := runProbe(runtimeProbe, aotExtraMappedChanged)
	if err != nil || !runtimeProof.MatchString(aotHashWithLibcChanged) || aotHashWithLibcChanged == aotHashWithLibc {
		t.Fatalf("expected modifying mapped system library content to change fingerprint hash: %q vs %q (%v)", aotHashWithLibcChanged, aotHashWithLibc, err)
	}
	if _, err := runProbe(runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotCmd, aotCleanMaps+"7f10-7f11 rwxp 00000000 00:00 0\n", false, true)); err == nil {
		t.Fatal("expected anonymous rwxp mapping in AOT mode to fail")
	}
	if _, err := runProbe(runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotCmd, aotCleanMaps+"7f10-7f11 rwxp 00000000 08:01 2 /opt/openclaw-aot/openclaw\n", false, true)); err == nil {
		t.Fatal("expected file-backed rwxp mapping in AOT mode to fail")
	}
	if _, err := runProbe(runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotCmd, "5500-5600 r-xp 00000000 08:01 1 /usr/local/bin/node\n", true, true)); err == nil {
		t.Fatal("expected AOT process without /opt/openclaw-aot/openclaw mapped to fail")
	}
	if _, err := runProbe(runtimeProbe, makeFixture("/opt/openclaw-aot/openclaw", aotCmd, aotCleanMaps, true, false)); err == nil {
		t.Fatal("expected AOT process missing /opt/openclaw-aot root to fail")
	}
}

const aotOpenClaw = "/opt/openclaw-aot/openclaw"

type probedProcess struct {
	exe      string
	args     []string
	env      string
	maps     string
	lastMaps string // added to maps at the second look
	scan     string // "first" or "last" when only that look at /proc lists the process
	reading  string // "exited" at its cmdline, or "zombie" or an error code at its environ and maps
}

func probedProcesses(processes ...probedProcess) map[string]any {
	first, last := []string{}, []string{}
	links := map[string]any{"/usr/local/bin/openclaw": aotOpenClaw}
	files := map[string]any{
		aotOpenClaw:           map[string]any{"content": "\x7fELF-aot", "ino": 201},
		"/usr/local/bin/node": map[string]any{"content": "node-bin", "ino": 203},
		"/usr/local/lib/node_modules/openclaw/openclaw.mjs": map[string]any{"content": "node-entry", "ino": 204},
	}
	for i, p := range processes {
		pid := strconv.Itoa(i + 1)
		if p.scan != "last" {
			first = append(first, pid)
		}
		if p.scan != "first" {
			last = append(last, pid)
		}
		links["/proc/"+pid+"/exe"] = p.exe
		files["/proc/"+pid+"/cmdline"] = map[string]any{"content": strings.Join(p.args, "\x00") + "\x00"}
		environ := map[string]any{"content": "HOME=/home/node\x00" + p.env}
		firstMaps := "5500-5600 r-xp 00000000 08:01 1 " + p.exe + "\n" + p.maps
		maps := map[string]any{"contents": []string{firstMaps, firstMaps + p.lastMaps}}
		switch p.reading {
		case "":
		case "exited":
			files["/proc/"+pid+"/cmdline"] = map[string]any{"error": "ESRCH"}
		case "zombie":
			environ["content"], maps["contents"] = "", []string{"", ""}
		default:
			environ["error"], maps["error"] = p.reading, p.reading
		}
		files["/proc/"+pid+"/environ"], files["/proc/"+pid+"/maps"] = environ, maps
	}
	return map[string]any{
		"dirs":      map[string]any{"/opt/openclaw-aot": []string{"openclaw"}, "/usr/local/lib/node_modules/openclaw": []string{"openclaw.mjs"}},
		"procScans": [][]string{first, last}, "links": links, "files": files,
	}
}

func openClawGateway(name string) probedProcess {
	return probedProcess{exe: aotOpenClaw, args: []string{name, "gateway", "run", "--bind", "lan", "--port", "18789"}}
}

func openClawWorker(script string, args ...string) probedProcess {
	return probedProcess{exe: aotOpenClaw, args: append([]string{aotOpenClaw, "--no-install", "/opt/openclaw-aot/runtime/dist/" + script}, args...)}
}

func openClawWatchHost() probedProcess {
	return openClawWorker("infra/directory-watch-host.worker.js", "1")
}

func openClawSpawnBroker() probedProcess {
	p := openClawWorker("process/spawn-broker/worker.js")
	p.env = "OPENCLAW_GATEWAY_PORT=18789\x00NODE_CHANNEL_FD=3\x00"
	return p
}

func openClawShellSnapshot() probedProcess {
	p := openClawWorker("agents/shell-snapshot-env.worker.js")
	p.env = "PATH=/home/node/bin\x00LD_LIBRARY_PATH=/home/node/lib\x00"
	return p
}

func TestOpenClawProbesDoNotDependOnRunningWorkers(t *testing.T) {
	runProbe, runAlone := startProbes(t)
	gateway := openClawGateway("openclaw")
	with := func(p probedProcess, scan, reading string) []probedProcess {
		p.scan, p.reading = scan, reading
		return []probedProcess{gateway, p}
	}
	mapping := openClawShellSnapshot()
	mapping.maps = "5700-5800 r-xp 00000000 08:01 3 /usr/lib/libnss_files.so.2\n"
	for probe, script := range map[string]string{"launch": launchProbe, "fingerprint": runtimeProbe} {
		t.Run(probe, func(t *testing.T) {
			want, err := runAlone(script, probedProcesses(gateway))
			if err != nil || !runtimeProof.MatchString(want) {
				t.Fatalf("gateway alone: %q %v", want, err)
			}
			if got, err := runAlone(script, probedProcesses()); err == nil {
				t.Fatalf("accepted a container without a gateway with %q", got)
			}
			for name, processes := range map[string][]probedProcess{
				"gateway alone":                         {gateway},
				"watch host and spawn broker":           {gateway, openClawWatchHost(), openClawSpawnBroker()},
				"two spawn brokers":                     {gateway, openClawSpawnBroker(), openClawSpawnBroker()},
				"spawn broker that starts":              with(openClawSpawnBroker(), "last", ""),
				"spawn broker that exits":               with(openClawSpawnBroker(), "first", ""),
				"spawn broker gone before reading":      with(openClawSpawnBroker(), "", "ENOENT"),
				"spawn broker gone while reading":       with(openClawSpawnBroker(), "", "ESRCH"),
				"spawn broker zombie while reading":     with(openClawSpawnBroker(), "", "zombie"),
				"spawn broker gone at its command line": with(openClawSpawnBroker(), "", "exited"),
				"shell snapshot":                        {gateway, openClawShellSnapshot()},
				"shell snapshot mapping a library":      {gateway, mapping},
				"shell snapshot that starts":            with(openClawShellSnapshot(), "last", ""),
				"shell snapshot that exits":             with(openClawShellSnapshot(), "first", ""),
				"shell snapshot gone before reading":    with(openClawShellSnapshot(), "", "ENOENT"),
				"shell snapshot gone while reading":     with(openClawShellSnapshot(), "", "ESRCH"),
			} {
				if got, err := runProbe(script, probedProcesses(processes...)); err != nil || got != want {
					t.Errorf("%s: got %q, want %q (%v)", name, got, want, err)
				}
			}
		})
	}
}

func TestOpenClawLaunchProbeSeesCodeLoadedOnlyByAWorker(t *testing.T) {
	runProbe, _ := startProbes(t)
	launch := func(processes ...probedProcess) string {
		t.Helper()
		got, err := runProbe(launchProbe, probedProcesses(processes...))
		if err != nil || !runtimeProof.MatchString(got) {
			t.Fatalf("launch probe: %q %v", got, err)
		}
		return got
	}
	for _, variable := range []string{"LD_PRELOAD", "LD_AUDIT", "LD_LIBRARY_PATH", "BUN_OPTIONS", "BUN_BE_BUN"} {
		own, other := variable+"=own\x00", variable+"=other\x00"
		for change, env := range map[string]struct{ gateway, worker string }{
			"added": {"", other}, "changed": {own, other}, "removed": {own, ""},
		} {
			gateway := openClawGateway("openclaw")
			gateway.env = env.gateway
			alone := launch(gateway)
			for _, worker := range []probedProcess{openClawWatchHost(), openClawSpawnBroker()} {
				name := worker.args[2] + " with " + variable + " " + change
				same, different, exited := worker, worker, worker
				same.env += env.gateway
				different.env += env.worker
				exited.reading = "zombie"
				if launch(gateway, same, exited) != alone {
					t.Errorf("%s: the gateway's own value or an exited worker changes the hash", name)
				}
				got := launch(gateway, different)
				if got == alone {
					t.Errorf("%s: not noticed", name)
				}
				if launch(gateway, different, different) != got {
					t.Errorf("%s: a second equal worker changes the hash", name)
				}
			}
		}
	}
}

func TestOpenClawFingerprintProbeRefusesChangesDuringTheRun(t *testing.T) {
	runProbe, _ := startProbes(t)
	gateway := openClawGateway("openclaw")
	during := func(p probedProcess, scan, maps string) probedProcess {
		p.scan, p.maps = scan, maps
		return p
	}
	const writable, foreign = "7f10-7f11 rwxp 00000000 00:00 0\n", "5700-5800 r-xp 00000000 08:01 3 /tmp/inject.so\n"
	loading := gateway
	loading.lastMaps = "5700-5800 r-xp 00000000 08:01 3 /usr/lib/libnss_files.so.2\n"
	cases := map[string][]probedProcess{
		"replaced gateway":                {during(gateway, "first", ""), during(gateway, "last", "")},
		"gateway that loads another file": {loading},
	}
	for name, worker := range map[string]probedProcess{"spawn broker": openClawSpawnBroker(), "shell snapshot": openClawShellSnapshot()} {
		for _, scan := range []string{"first", "last"} {
			cases[name+" with writable code, "+scan+" look"] = []probedProcess{gateway, during(worker, scan, writable)}
			cases[name+" with a foreign library, "+scan+" look"] = []probedProcess{gateway, during(worker, scan, foreign)}
		}
	}
	for name, processes := range cases {
		if got, err := runProbe(runtimeProbe, probedProcesses(processes...)); err == nil {
			t.Errorf("%s: accepted with %q", name, got)
		}
	}
}

func TestOpenClawProbesRefuseAnythingButOneSharedGateway(t *testing.T) {
	runProbe, runAlone := startProbes(t)
	gateway := openClawGateway("openclaw")
	otherPort := []string{"gateway", "run", "--bind", "loopback", "--port", "18791"}
	compiled := func(args ...string) probedProcess {
		return probedProcess{exe: aotOpenClaw, args: append([]string{"openclaw"}, args...)}
	}
	node := func(exe, script string, args ...string) probedProcess {
		return probedProcess{exe: exe, args: append([]string{"/usr/local/bin/node", script}, args...)}
	}
	unreadable := openClawSpawnBroker()
	unreadable.reading = "EACCES"
	nodeGateway := node("/usr/local/bin/node", "/usr/local/bin/openclaw", gateway.args[1:]...)
	for probe, script := range map[string]string{"launch": launchProbe, "fingerprint": runtimeProbe} {
		t.Run(probe, func(t *testing.T) {
			for name, p := range map[string]probedProcess{"compiled": gateway, "Node": nodeGateway} {
				if got, err := runProbe(script, probedProcesses(p)); err != nil || !runtimeProof.MatchString(got) {
					t.Errorf("%s gateway alone: %q %v", name, got, err)
				}
			}
			if got, err := runAlone(script, probedProcesses(nodeGateway)); err != nil || !runtimeProof.MatchString(got) {
				t.Errorf("Node gateway in a process of its own: %q %v", got, err)
			}
			if got, err := runAlone(script, probedProcesses(nodeGateway, openClawShellSnapshot())); err == nil {
				t.Errorf("worker next to Node in a process of its own: accepted with %q", got)
			}
			for name, processes := range map[string][]probedProcess{
				"no gateway":                   {},
				"two gateways":                 {gateway, openClawGateway(aotOpenClaw)},
				"a second gateway elsewhere":   {gateway, compiled(otherPort...)},
				"a second gateway without run": {gateway, compiled("gateway", "--port", "18791")},
				"a second gateway by default":  {gateway, compiled("gateway")},
				"a second gateway on Node":     {gateway, nodeGateway},
				"other settings":               {compiled(otherPort...)},
				"other settings on Node":       {node("/usr/local/bin/node", "/usr/local/bin/openclaw", otherPort...)},
				"another Node executable":      {node("/tmp/node", "/usr/local/bin/openclaw", gateway.args[1:]...)},
				"another script on Node":       {node("/usr/local/bin/node", aotOpenClaw, gateway.args[1:]...)},
				"a worker next to Node":        {nodeGateway, openClawShellSnapshot()},
				"an unreadable worker":         {gateway, unreadable},
			} {
				if got, err := runProbe(script, probedProcesses(processes...)); err == nil {
					t.Errorf("%s: accepted with %q", name, got)
				}
			}
		})
	}
}
