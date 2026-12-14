package edgeroutes

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestImportApprovalMatchesTypeScript(t *testing.T) {
	// Synthetic AgentImportService.previewGithub result for the request alongside it.
	data, err := os.ReadFile("testdata/import-preview.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Request json.RawMessage
		Preview importMap
	}
	if err = json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	body, err := readImportGithubBody(httptest.NewRequest("POST", "/", bytes.NewReader(golden.Request)))
	if err != nil {
		t.Fatal(err)
	}
	a := importObj(body["artifacts"])
	original, err := normalizedImportArtifacts(a)
	if err != nil {
		t.Fatal(err)
	}
	preview := golden.Preview
	policy := importObj(body["workspacePolicy"])
	config := planImportConfig(original, importObj(preview["doctor"]), policy)
	if !sameImportJSON(config, preview["config"]) {
		t.Errorf("plan mismatch: %+v", config)
	}
	plan := importMap{"artifacts": a, "source": preview["source"], "workspacePolicy": policy, "destinationHead": preview["destinationHead"]}
	workspace := importObj(preview["workspace"])
	hash, err := importApprovalHash(plan, workspace, workspace)
	if err != nil || hash != preview["approvalHash"] {
		t.Fatalf("approval hash: got %s want %v err %v", hash, preview["approvalHash"], err)
	}
	alternative := strings.NewReplacer("<", "\\u003c", "&", "\\u0026", "768", "768.00").Replace(string(golden.Request))
	alternateBody, err := readImportGithubBody(httptest.NewRequest("POST", "/", strings.NewReader(alternative)))
	if err != nil {
		t.Fatal(err)
	}
	plan["artifacts"] = alternateBody["artifacts"]
	if alternate, err := importApprovalHash(plan, workspace, workspace); err != nil || alternate != hash {
		t.Fatalf("wire encoding affected digest: %v %v", alternate, err)
	}
	changed := planImportConfig(original, importMap{"outcome": "failed"}, policy)
	if changed["effectiveOutcome"] != "safe_baseline" || len(importObj(changed["runtimePatch"])) > 0 {
		t.Fatal("Doctor failure applied runtime preferences")
	}
	policy["preserveConvergedContextFiles"] = false
	if next, _ := importApprovalHash(plan, workspace, workspace); next == hash {
		t.Fatal("policy not bound to approval")
	}
}

func TestImportSafetyAndConfigDecisions(t *testing.T) {
	for _, tc := range []struct {
		path    string
		allowed bool
	}{
		{"notes/one.md", true}, {"nested/ok..txt", true}, {"auth-profiles/index", false}, {"workspace/.env", false}, {".git/config", false}, {"openclaw-workspace-state.json", false}, {"secrets.txt", false}, {"openclaw.json.bak", false}, {"../sibling", false},
	} {
		if allowedImportWorkspacePath(tc.path) != tc.allowed {
			t.Errorf("unexpected decision %q", tc.path)
		}
	}
	const id = "primary"
	agent := importMap{"name": "Example", "timeoutSeconds": float64(30)}
	candidate := importMap{"agents": importMap{"entries": importMap{id: agent}}}
	portable := importMap{"sourceAgentId": id, "name": "Example", "timeoutSeconds": float64(30)}
	a := importMap{"portableAgent": portable, "formatVersion": 1, "configInventory": []any{}, "doctorCandidate": candidate}
	if err := validateImportArtifacts(a); err != nil {
		t.Fatal(err)
	}
	repaired := importMap{"agents": importMap{"entries": importMap{id: importMap{"name": "Example", "timeoutSeconds": float64(10)}}}}
	plan := planImportConfig(a, importMap{"outcome": "migrated", "repairedCandidate": repaired}, importMap{"preserveConvergedContextFiles": false})
	if importObj(plan["runtimePatch"])["timeoutSeconds"] != int64(10) || importObj(plan["workspaceRuntimePatch"])["skipBootstrap"] != true {
		t.Fatal(plan)
	}
	for k, v := range (importMap{"workspace": "/tmp", "token": "not-real", "env": importMap{}, "timeoutSeconds": float64(35)}) {
		old := agent[k]
		agent[k] = v
		if err := validateImportArtifacts(a); err == nil {
			t.Errorf("unexpected acceptance: %s", k)
		}
		if old == nil {
			delete(agent, k)
		} else {
			agent[k] = old
		}
	}
}

func TestImportPerUserBudget(t *testing.T) {
	var limits importLimits
	now := time.Unix(0, 0)
	for intent, budget := range map[string]int{"preview": 12, "status": 120, "source_listing": 60, "apply": 12, "rollback": 12, "abandon": 12} {
		for i := 0; i < budget; i++ {
			if !limits.allow("u1", intent, now) {
				t.Fatal(intent, i)
			}
		}
		if limits.allow("u1", intent, now) || !limits.allow("u2", intent, now) {
			t.Fatal(intent)
		}
	}
	if !limits.allow("u1", "preview", now.Add(time.Minute)) {
		t.Fatal("window did not reset")
	}
}

func localPreviewArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for k, v := range map[string]string{
		"manifest.json":         `{"formatVersion":1,"sourceAgentId":"coach","hadGit":false,"uncommittedFileCount":1}`,
		"portable-agent.json":   `{"sourceAgentId":"coach","name":"Demo","timeoutSeconds":10}`,
		"config-inventory.json": "[]",
		"doctor-candidate.json": `{"agents":{"list":[{"id":"coach","name":"Demo","timeoutSeconds":10}]}}`,
		"workspace/pic.bin":     "\x00x",
		"workspace/README.md":   "imported\n",
	} {
		w, err := zw.Create(k)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write([]byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestLocalImportLifecycle(t *testing.T) {
	root, target := importTestWorkspace(t)
	remote := t.TempDir()
	gitForImportTest(t, remote, "init", "--bare", "--initial-branch", "main")
	gitForImportTest(t, target, "remote", "add", "origin", remote)
	var lifecycle importTestBroker
	const auth = "fixture"
	token := filepath.Join(root, "projected")
	if err := os.WriteFile(token, []byte(auth), 0600); err != nil {
		t.Fatal(err)
	}
	bin, err := exec.LookPath("gitleaks")
	if err != nil {
		// Keep staging tests hermetic on workers without the optional scanner binary.
		bin = filepath.Join(root, "fixture-scan")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n[ \"$1\" = detect ] && [ -f \"$5\" ]\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := filepath.Abs("../../../agent-import-gitleaks.toml")
	if err != nil {
		t.Fatal(err)
	}
	archive := localPreviewArchive(t)
	var calls []string
	var plan importMap
	var fail, changed bool
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		endpoint := strings.TrimPrefix(r.URL.Path, "/internal/agent-imports/")
		lane, _, _ := strings.Cut(endpoint, "/")
		calls = append(calls, r.Method+" "+lane)
		switch r.Method + " " + lane {
		case "PUT plans":
			if err := json.NewDecoder(r.Body).Decode(&plan); err != nil {
				t.Error(err)
			}
		case "PUT archives":
			if fail {
				http.Error(w, "failure", 503)
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(data, archive) {
				t.Error("unexpected archive")
			}
		case "GET plans":
			_ = json.NewEncoder(w).Encode(plan)
			return
		case "PUT blobs", "PUT records", "GET records", "DELETE staging", "DELETE blobs", "GET identity", "PATCH identity", "PUT identity":
			lifecycle.serve(t, w, r, lane)
			return
		case "GET archives":
			if changed {
				_, _ = w.Write([]byte("changed"))
				return
			}
			_, _ = w.Write(archive)
			return
		default:
			t.Error(r.URL)
		}
		w.WriteHeader(204)
	}))
	defer broker.Close()
	doctor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent-import/doctor" {
			t.Error(r.URL)
		}
		fmt.Fprint(w, `{"outcome":"unchanged","doctorVersion":"fixture","changedPaths":[],"diagnostics":[]}`)
	}))
	defer doctor.Close()
	env := map[string]string{"CUSTOMERS_DIR": root, "OPENCLAW_DIR": root, "OPENCLAW_GATEWAY_TOKEN": auth, "FLEET_CONTROLLER_PORT": strings.TrimPrefix(doctor.URL, "http://127.0.0.1:")}
	rt := &defaultAgentImportRuntime{store: &httpAgentImportStore{httpClient: broker.Client(), baseURL: broker.URL, tokenPath: token}, getenv: func(k string) string { return env[k] }, gitleaksBin: bin, gitleaksConfig: cfg}
	policy := importMap{"preserveConvergedContextFiles": true}
	ctx := t.Context()
	value, err := rt.PreviewLocal(ctx, "u1", "alice", "gw", policy, archive)
	if err != nil {
		t.Fatal(err)
	}
	preview := importObj(value)
	workspace := importObj(preview["workspace"])
	if preview["preview"] != nil || preview["uid"] != nil || workspace["historyPreserved"] != false || fmt.Sprint(workspace["totalBytes"]) != "11" || strings.Join(calls, ",") != "PUT plans,PUT archives,PUT records" {
		t.Fatal(preview, calls)
	}
	id := importStr(preview["id"])
	if err := checkImportApproval(plan, plan, "u1", importStr(preview["approvalHash"]), policy); err != nil {
		t.Fatal(err)
	}
	if err := checkImportApproval(plan, plan, "u1", "different", policy); err == nil {
		t.Fatal("mismatched approval")
	}
	src, err := rt.prepareImportSource(ctx, plan, id)
	if err != nil {
		t.Fatal(err)
	}
	defer src.cleanup()
	if src.inspection["workspaceDigest"] != workspace["workspaceDigest"] {
		t.Fatal("replay changed workspace")
	}
	changed = true
	_, err = rt.prepareImportSource(ctx, plan, id)
	var outcome *AgentImportError
	if !errors.As(err, &outcome) || outcome.Code != "local_archive_missing" {
		t.Fatal("archive mismatch", err)
	}
	changed = false
	rt.remote = localImportRemote
	lifecycle.exercise(t, rt, target, id, importStr(preview["approvalHash"]), policy)
	if gitForImportTest(t, remote, "rev-parse", "refs/heads/main") != gitForImportTest(t, target, "rev-parse", "HEAD") {
		t.Fatal("remote not restored")
	}
	calls = nil
	fail = true
	value, err = rt.PreviewLocal(ctx, "u1", "alice", "gw", policy, archive)
	if value != nil || err == nil || strings.Join(calls, ",") != "PUT plans,PUT archives,DELETE staging" {
		t.Fatal(value, err, calls)
	}
}
