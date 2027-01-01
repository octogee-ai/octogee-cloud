package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

type fakeAtomicAgentFs struct {
	*fakeAgentFs
	renames [][2]string
}

func (f *fakeAtomicAgentFs) Rename(oldPath, newPath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	file, ok := f.files[oldPath]
	if !ok {
		return os.ErrNotExist
	}
	f.files[newPath] = file
	delete(f.files, oldPath)
	f.renames = append(f.renames, [2]string{oldPath, newPath})
	return nil
}

type execCall struct {
	method string
	path   string
	body   map[string]any
}

type fakeReloadDockerEngine struct {
	running        bool
	calls          []execCall
	listOut        string
	failSetTarget  string
	setStderr      string
	revisionStatus string
	setExecCount   int
	execTargets    map[string]string
}

func dockerMultiplexFrame(stream byte, payload string) []byte {
	hdr := make([]byte, 8)
	hdr[0] = stream
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	return append(hdr, []byte(payload)...)
}

func (f *fakeReloadDockerEngine) Request(_ context.Context, method, path string, body any, _ map[string]string) (*DockerResponse, error) {
	var bodyMap map[string]any
	if body != nil {
		b, _ := json.Marshal(body)
		_ = json.Unmarshal(b, &bodyMap)
	}
	f.calls = append(f.calls, execCall{method: method, path: path, body: bodyMap})

	switch {
	case method == http.MethodGet && path == "/containers/octogee-gateway/json":
		if !f.running {
			return &DockerResponse{Status: http.StatusNotFound}, nil
		}
		raw := []byte(`{"Id":"gw-1","State":{"Running":true,"Status":"running"}}`)
		return &DockerResponse{Status: http.StatusOK, Raw: raw}, nil
	case method == http.MethodPost && path == "/containers/octogee-gateway/exec":
		id := "exec-set"
		target := ""
		if bodyMap != nil {
			if rawCmd, ok := bodyMap["Cmd"].([]any); ok && len(rawCmd) > 0 {
				for i, arg := range rawCmd {
					if arg == "get" {
						id = "exec-get"
						break
					}
					if arg == "list" {
						id = "exec-list"
						break
					}
					if arg == "set" && i+1 < len(rawCmd) {
						if s, ok := rawCmd[i+1].(string); ok {
							target = s
							f.setExecCount++
							id = "exec-set-" + s
						}
					}
				}
			}
		}
		if f.execTargets == nil {
			f.execTargets = map[string]string{}
		}
		if target != "" {
			f.execTargets[id] = target
		}
		raw := []byte(`{"Id":"` + id + `"}`)
		return &DockerResponse{Status: http.StatusCreated, Raw: raw}, nil
	case method == http.MethodPost && path == "/exec/exec-get/start":
		return &DockerResponse{Status: 200, Raw: dockerMultiplexFrame(1, f.revisionStatus)}, nil
	case method == http.MethodPost && path == "/exec/exec-list/start":
		raw := dockerMultiplexFrame(1, f.listOut)
		return &DockerResponse{Status: http.StatusOK, Raw: raw}, nil
	case method == http.MethodGet && (path == "/exec/exec-list/json" || path == "/exec/exec-get/json"):
		return &DockerResponse{Status: http.StatusOK, Raw: []byte(`{"ExitCode":0}`)}, nil
	case method == http.MethodPost && strings.HasPrefix(path, "/exec/exec-set-") && strings.HasSuffix(path, "/start"):
		return &DockerResponse{Status: http.StatusOK, Raw: dockerMultiplexFrame(2, f.setStderr)}, nil
	case method == http.MethodGet && strings.HasPrefix(path, "/exec/exec-set-") && strings.HasSuffix(path, "/json"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/exec/"), "/json")
		if f.failSetTarget != "" && f.execTargets[id] == f.failSetTarget {
			return &DockerResponse{Status: http.StatusOK, Raw: []byte(`{"ExitCode":1}`)}, nil
		}
		return &DockerResponse{Status: http.StatusOK, Raw: []byte(`{"ExitCode":0}`)}, nil
	default:
		return &DockerResponse{Status: http.StatusNotFound}, nil
	}
}

func TestOpenShellPolicyChangeDoesNotChangeContainerSpecVersion(t *testing.T) {
	for _, desktopAuth := range []bool{false, true} {
		ctx := PlanContext{StateRoot: "/srv/octogee", InstanceID: "12345", DesktopAuth: desktopAuth}
		base := openshellBundleFixture()
		plan1, err := PlanBundle(base, ctx)
		if err != nil {
			t.Fatalf("plan1 failed: %v", err)
		}
		gw1 := plan1.Services[0]

		withRule := openshellBundleFixture()
		withRule.OpenShell.Policy = &OpenShellPolicyConfig{
			LandlockMode: OpenShellHardRequirementLandlock,
			NetworkPolicies: []OpenShellNetworkPolicy{
				{
					Key:      "approved_aprv_1",
					Name:     "Approved api.github.com",
					Host:     "api.github.com",
					Port:     443,
					Protocol: "rest",
					Rules:    []OpenShellHTTPRule{{Method: "GET", Path: "/**"}},
					Binaries: []string{"/usr/local/bin/node"},
				},
			},
		}
		plan2, err := PlanBundle(withRule, ctx)
		if err != nil {
			t.Fatalf("plan2 failed: %v", err)
		}
		gw2 := plan2.Services[0]

		if gw1.Config.Labels[OpenShellPolicyLabel] != gw2.Config.Labels[OpenShellPolicyLabel] {
			t.Fatalf("mount label changed on policy-only rule addition: %q != %q", gw1.Config.Labels[OpenShellPolicyLabel], gw2.Config.Labels[OpenShellPolicyLabel])
		}
		for i, service := range plan1.Services {
			if before, after := SpecVersion(service), SpecVersion(plan2.Services[i]); before != after {
				t.Fatalf("a policy-only rule restarts %s: %q != %q", service.Name, before, after)
			}
		}

		fp1, err := OpenShellPolicyFingerprint(base.OpenShell)
		if err != nil {
			t.Fatal(err)
		}
		fp2, err := OpenShellPolicyFingerprint(withRule.OpenShell)
		if err != nil {
			t.Fatal(err)
		}
		if fp1 == fp2 {
			t.Fatal("OpenShellPolicyFingerprint must change when policy.yaml rules change")
		}
	}
}

func TestMaterializeOpenShellStateTracksPolicyChangedAndAtomicWrites(t *testing.T) {
	fs := &fakeAtomicAgentFs{fakeAgentFs: newFakeAgentFs(nil)}
	dir := "/srv/octogee"
	cfg := openshellBundleFixture().OpenShell

	res1, err := MaterializeOpenShellState(fs, dir, cfg)
	if err != nil {
		t.Fatalf("first materialize failed: %v", err)
	}
	if !res1.PolicyChanged {
		t.Fatal("expected PolicyChanged=true on initial write")
	}
	if len(fs.renames) == 0 {
		t.Fatal("expected atomic temp+rename write path to be used")
	}

	res2, err := MaterializeOpenShellState(fs, dir, cfg)
	if err != nil {
		t.Fatalf("second materialize failed: %v", err)
	}
	if res2.PolicyChanged {
		t.Fatal("expected PolicyChanged=false on identical rewrite")
	}

	cfg2 := *cfg
	cfg2.Policy = &OpenShellPolicyConfig{
		LandlockMode: OpenShellHardRequirementLandlock,
		NetworkPolicies: []OpenShellNetworkPolicy{
			{
				Key:      "approved_rule_1",
				Host:     "api.example.com",
				Port:     443,
				Protocol: "rest",
				Rules:    []OpenShellHTTPRule{{Method: "GET", Path: "/**"}},
				Binaries: []string{"/usr/bin/curl"},
			},
		},
	}
	res3, err := MaterializeOpenShellState(fs, dir, &cfg2)
	if err != nil {
		t.Fatalf("third materialize failed: %v", err)
	}
	if !res3.PolicyChanged {
		t.Fatal("expected PolicyChanged=true when network policy rule changed")
	}
	data, err := fs.ReadFile(res3.PolicyHostPath)
	if err != nil || data == nil {
		t.Fatalf("expected updated policy.yaml, got err=%v", err)
	}
	if !strings.Contains(*data, "api.example.com") {
		t.Fatalf("expected updated policy.yaml to contain api.example.com, got:\n%s", *data)
	}
}

func TestHotReloadOpenShellPoliciesExecsActiveSandboxes(t *testing.T) {
	engine := &fakeReloadDockerEngine{
		running: true,
		listOut: `[{"name":"sbx-active-1","status":"ready"},{"name":"sbx-stopped","status":"stopped"},{"name":"sbx_Active.2","state":"running"}]`,
	}
	var logs []string
	deps := &VmAgentDeps{
		Engine: engine,
		Log:    func(msg string, _ ...LogContext) { logs = append(logs, msg) },
	}
	if err := HotReloadOpenShellPolicies(context.Background(), deps, "octogee", "fp-1"); err != nil {
		t.Fatalf("hot reload failed: %v", err)
	}

	var execCmds [][]string
	for _, call := range engine.calls {
		if call.method == http.MethodPost && call.path == "/containers/octogee-gateway/exec" {
			if call.body["User"] != "node" {
				t.Fatalf("expected exec User=node, got %v", call.body["User"])
			}
			rawCmd := call.body["Cmd"].([]any)
			cmd := make([]string, len(rawCmd))
			for i, v := range rawCmd {
				cmd[i] = v.(string)
			}
			execCmds = append(execCmds, cmd)
		}
	}
	if len(execCmds) != 3 {
		t.Fatalf("expected 1 list + 2 policy set exec calls, got %d: %#v", len(execCmds), execCmds)
	}
	wantList := []string{"/usr/local/bin/openshell", "--gateway", "openshell", "--gateway-endpoint", "https://127.0.0.1:17670", "--workspace", "octogee", "sandbox", "list", "--output", "json"}
	if strings.Join(execCmds[0], " ") != strings.Join(wantList, " ") {
		t.Fatalf("unexpected list cmd: %#v", execCmds[0])
	}
	wantSet1 := []string{"/usr/local/bin/openshell", "--gateway", "openshell", "--gateway-endpoint", "https://127.0.0.1:17670", "--workspace", "octogee", "policy", "set", "sbx-active-1", "--policy", "/etc/octogee/openshell/policy.yaml", "--wait", "--timeout", "10"}
	if strings.Join(execCmds[1], " ") != strings.Join(wantSet1, " ") {
		t.Fatalf("unexpected set cmd 1: %#v", execCmds[1])
	}
	wantSet2 := []string{"/usr/local/bin/openshell", "--gateway", "openshell", "--gateway-endpoint", "https://127.0.0.1:17670", "--workspace", "octogee", "policy", "set", "sbx_Active.2", "--policy", "/etc/octogee/openshell/policy.yaml", "--wait", "--timeout", "10"}
	if strings.Join(execCmds[2], " ") != strings.Join(wantSet2, " ") {
		t.Fatalf("unexpected set cmd 2: %#v", execCmds[2])
	}

	// Malformed active sandbox names or bare null fail closed instead of silently skipping.
	for _, bad := range []string{"", "null", `[{"name":"INVALID!NAME","status":"ready"}]`} {
		if _, err := parseOpenShellSandboxNames(bad); err == nil {
			t.Fatalf("expected parseOpenShellSandboxNames(%q) to fail closed", bad)
		}
	}
}

func TestHotReloadOpenShellPoliciesSkipsWhenGatewayStoppedOrEmpty(t *testing.T) {
	fs := &fakeAtomicAgentFs{fakeAgentFs: newFakeAgentFs(nil)}
	dir := "/srv/octogee"
	cfg := openshellBundleFixture().OpenShell
	mat, err := MaterializeOpenShellState(fs, dir, cfg)
	if err != nil {
		t.Fatalf("materialize failed: %v", err)
	}
	if !mat.PolicyReloadNeeded {
		t.Fatal("expected PolicyReloadNeeded=true before applied-policy.sha256 is written")
	}

	markerPath := dir + "/openshell/" + OpenShellAppliedPolicyFilename

	// 1. Gateway stopped returns an error and leaves applied-policy.sha256 unwritten.
	stopped := &fakeReloadDockerEngine{running: false}
	deps := &VmAgentDeps{Engine: stopped, Fs: fs, StateRoot: dir, Log: func(string, ...LogContext) {}}
	if err := HotReloadOpenShellPolicies(context.Background(), deps, "octogee", mat.PolicyFingerprint); err == nil {
		t.Fatal("expected error when gateway stopped so marker is not written")
	}
	if len(stopped.calls) != 1 {
		t.Fatalf("expected only inspect call when gateway stopped, got %d", len(stopped.calls))
	}
	if raw, _ := fs.ReadFile(markerPath); raw != nil {
		t.Fatal("applied-policy.sha256 must not be written when gateway is stopped")
	}

	// 2. Partial sandbox failure (1 of 2 fails, including transitional status "provisioning") returns error and leaves marker unwritten.
	partial := &fakeReloadDockerEngine{
		running:       true,
		listOut:       `[{"name":"sbx-ok","status":"ready"},{"name":"sbx-prov","status":"provisioning"},{"name":"sbx-stopped","status":"stopped"}]`,
		failSetTarget: "sbx-prov",
	}
	depsPartial := &VmAgentDeps{Engine: partial, Fs: fs, StateRoot: dir, Log: func(string, ...LogContext) {}}
	if err := HotReloadOpenShellPolicies(context.Background(), depsPartial, "octogee", mat.PolicyFingerprint); err == nil {
		t.Fatal("expected error when policy set fails on provisioning sandbox")
	}
	if partial.setExecCount != 2 {
		t.Fatalf("expected policy set attempted on both non-terminal sandboxes (ready + provisioning), got %d", partial.setExecCount)
	}
	if raw, _ := fs.ReadFile(markerPath); raw != nil {
		t.Fatal("applied-policy.sha256 must not be written after partial failure")
	}
	// Re-materializing identical policy.yaml MUST still request reload.
	matRetry, err := MaterializeOpenShellState(fs, dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !matRetry.PolicyReloadNeeded {
		t.Fatal("expected PolicyReloadNeeded=true on retry even when policy.yaml is unchanged")
	}

	// 3. Retry succeeds for all non-terminal sandboxes -> marker written, next pass needs no reload.
	partial.failSetTarget = ""
	if err := HotReloadOpenShellPolicies(context.Background(), depsPartial, "octogee", matRetry.PolicyFingerprint); err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if raw, _ := fs.ReadFile(markerPath); raw == nil || strings.TrimSpace(*raw) != matRetry.PolicyFingerprint {
		t.Fatalf("expected applied-policy.sha256=%q, got %v", matRetry.PolicyFingerprint, raw)
	}
	matDone, err := MaterializeOpenShellState(fs, dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if matDone.PolicyReloadNeeded {
		t.Fatal("expected PolicyReloadNeeded=false after marker matches current policy fingerprint")
	}

	// 4. Empty sandbox list with running gateway succeeds and records the marker.
	fsEmpty := &fakeAtomicAgentFs{fakeAgentFs: newFakeAgentFs(nil)}
	matEmpty, err := MaterializeOpenShellState(fsEmpty, dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	empty := &fakeReloadDockerEngine{running: true, listOut: `[]`}
	deps2 := &VmAgentDeps{Engine: empty, Fs: fsEmpty, StateRoot: dir, Log: func(string, ...LogContext) {}}
	if err := HotReloadOpenShellPolicies(context.Background(), deps2, "octogee", matEmpty.PolicyFingerprint); err != nil {
		t.Fatalf("expected success when no active sandboxes, got %v", err)
	}
	if empty.setExecCount != 0 {
		t.Fatal("must not call policy set when sandbox list is empty")
	}
	if raw, _ := fsEmpty.ReadFile(markerPath); raw == nil || strings.TrimSpace(*raw) != matEmpty.PolicyFingerprint {
		t.Fatalf("expected marker written when 0 non-terminal sandboxes exist, got %v", raw)
	}
}

func TestOpenShellCLIWrappedSandboxList(t *testing.T) {
	names, err := parseOpenShellSandboxNames(`{"sandboxes":[{"phase":"Stopped","name":"retired"},{"phase":"Completed","name":"done"},{"phase":"Error","name":"failed"},{"phase":"Ready","name":"live","status":"stopped"}],"next_page_token":""}`)
	if err != nil || len(names) != 1 || names[0] != "live" {
		t.Fatalf("unexpected active names %q, %v", names, err)
	}
	for _, partial := range []string{
		`{"sandboxes":[],"next_page_token":"more"}`,
		`{"sandboxes":[],"nextPageToken":"more"}`,
		`{"sandboxes":null}`,
	} {
		if _, err := parseOpenShellSandboxNames(partial); err == nil {
			t.Errorf("accepted incomplete listing %q", partial)
		}
	}
}

func TestOpenShellRetryRequiresLoadedPolicy(t *testing.T) {
	engine := &fakeReloadDockerEngine{running: true, listOut: `{"sandboxes":[{"name":"live","phase":"Ready"}]}`, setStderr: "· Policy unchanged (version 17, hash: abcdef123456)"}
	deps := &VmAgentDeps{Engine: engine, Log: func(string, ...LogContext) {}}
	reload := func() error { return HotReloadOpenShellPolicies(context.Background(), deps, "octogee", "fp") }
	engine.revisionStatus = `{"status":"failed","version":17,"active_version":16}`
	if err := reload(); err == nil {
		t.Fatal("accepted failed policy revision")
	}
	engine.revisionStatus = `{"status":"loaded","version":17,"active_version":17}`
	if err := reload(); err != nil {
		t.Fatal(err)
	}
	engine.setStderr = "Policy version 17 was superseded (active version: 18)"
	if err := reload(); err == nil {
		t.Fatal("accepted superseded policy revision")
	}
}
