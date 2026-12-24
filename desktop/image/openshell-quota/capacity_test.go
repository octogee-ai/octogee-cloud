package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
)

const (
	builder     = "octogee"
	shared      = "ocw-4fcdf8041ee18da"
	builderName = "openshell-octogee--oc-45dgo6tn883adgbr-f2cac9aa-ddbd-4e9f-9160-ad75b9cc02d1"
	sharedName  = "openshell-ocw-4fcdf8041ee18da--oc-25kkfhek1cah1eyt-01d3a20f-439d-4438-a52f-da58fcead349"
)

func driverLabels(workspace, id string) map[string]string {
	return map[string]string{
		"openshell.ai/managed-by":        "openshell",
		"openshell.ai/isolation-role":    "sandbox",
		"openshell.ai/sandbox-workspace": workspace,
		"openshell.ai/sandbox-id":        id,
	}
}

func createRequest(name string, labels map[string]string) *http.Request {
	b, _ := json.Marshal(map[string]any{"Image": "sbx", "Labels": labels})
	return httptest.NewRequest("POST", "/v1.47/containers/create?name="+name, bytes.NewReader(b))
}

func respondCreated(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }

func expectResult(t *testing.T, h http.Handler, r *http.Request, status int) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s got %d want %d: %s", r.URL, w.Code, status, w.Body.String())
	}
}

func TestRetainedWorkloads(t *testing.T) {
	for workspace, name := range map[string]string{builder: builderName, shared: sharedName} {
		t.Run(workspace, func(t *testing.T) {
			tr := newFakeDockerTransport()
			for _, state := range []string{"exited", "dead"} {
				tr.containers[state] = &fakeContainer{id: state, name: name + "-" + state, state: state, cgroupParent: slice, labels: driverLabels(workspace, state)}
			}
			h := newHandler(http.HandlerFunc(respondCreated), func() error { return nil }, tr, testConfig(t))
			expectResult(t, h, createRequest(name, driverLabels(workspace, "new")), 429)
			delete(tr.containers, "dead")
			expectResult(t, h, createRequest(name, driverLabels(workspace, "new")), 201)
		})
	}
}

func testConfig(t *testing.T) quotaConfig {
	cfg := defaultQuotaConfig()
	cfg.stateDir = t.TempDir()
	cfg.free = func(string) (storage, error) { return storage{minFreeBytes, minFreeInodes, false}, nil }
	return cfg
}

func helperLabels(role string) map[string]string {
	return map[string]string{"openshell.ai/managed-by": "openshell", "openshell.ai/isolation-role": role}
}

func TestRetainedWorkerLimitAllowsRecovery(t *testing.T) {
	tr := newFakeDockerTransport()
	cfg := testConfig(t)
	h := newHandler(http.HandlerFunc(respondCreated), func() error { return nil }, tr, cfg)
	for i, workspace := range []string{shared, shared, "ocw-0123456789abcde", "ocw-fedcba987654321"} {
		id := fmt.Sprint(i)
		tr.containers[id] = &fakeContainer{id: id, name: id, state: "exited", cgroupParent: slice, labels: driverLabels(workspace, id)}
	}
	expectResult(t, h, createRequest(builderName, driverLabels(builder, "new")), 429)
	for _, role := range []string{"supervisor", "staging", "identity"} {
		expectResult(t, h, createRequest(sharedName+"-"+role, helperLabels(role)), 201)
	}
	expectResult(t, h, createRequest("extractor", nil), 201)
	expectResult(t, h, httptest.NewRequest("POST", "/containers/0/start", nil), 201)
	if removed, err := purgeContainers(tr, shared); err != nil || removed != 2 {
		t.Fatalf("reclaim: removed %d: %v", removed, err)
	}
	expectResult(t, h, createRequest(builderName, driverLabels(builder, "new")), 201)
}

func TestActiveWorkspaceIncludesHelpers(t *testing.T) {
	for workspace, name := range map[string]string{builder: builderName, shared: sharedName} {
		t.Run(workspace, func(t *testing.T) {
			tr := newFakeDockerTransport()
			tr.containers["supervisor"] = &fakeContainer{id: "supervisor", name: name + "-supervisor", state: "running", cgroupParent: slice, labels: helperLabels("supervisor")}
			cfg := testConfig(t)
			cfg.maxWorkspaceContainers = 1
			h := newHandler(http.HandlerFunc(respondCreated), func() error { return nil }, tr, cfg)
			expectResult(t, h, createRequest(name, driverLabels(workspace, "new")), 429)
			expectResult(t, h, createRequest("other", driverLabels("ocw-0123456789abcde", "new")), 201)
		})
	}
}

func TestConcurrentCreates(t *testing.T) {
	tr := newFakeDockerTransport()
	h := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Labels map[string]string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		id := body.Labels["openshell.ai/sandbox-id"]
		tr.mu.Lock()
		tr.containers[id] = &fakeContainer{id: id, name: r.URL.Query().Get("name"), state: "created", cgroupParent: slice, labels: body.Labels}
		tr.mu.Unlock()
		w.WriteHeader(201)
	}), func() error { return nil }, tr, testConfig(t))
	codes := make(chan int, 12)
	for i := 0; i < cap(codes); i++ {
		go func() {
			id := fmt.Sprint(i)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, createRequest(sharedName+"-"+id, driverLabels(shared, id)))
			codes <- w.Code
		}()
	}
	counts := map[int]int{}
	for i := 0; i < cap(codes); i++ {
		counts[<-codes]++
	}
	if counts[201] != 2 || counts[429] != 10 {
		t.Fatal(counts)
	}
}

type listResponse string

func (body listResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "GET" || r.URL.RequestURI() != "/containers/json?all=true" {
		return nil, fmt.Errorf("unexpected inventory request %s", r.URL)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

func TestIncompleteInventoryAndIdentity(t *testing.T) {
	cfg := testConfig(t)
	for _, body := range []listResponse{"null", "[]x", "[{}]", `[{"Id":"x","State":"exited","Labels":{"openshell.ai/isolation-role":"sandbox"}}]`} {
		h := newHandler(http.HandlerFunc(respondCreated), func() error { return nil }, body, cfg)
		expectResult(t, h, createRequest(sharedName, driverLabels(shared, "new")), 503)
	}
	h := newHandler(http.HandlerFunc(respondCreated), func() error { return nil }, newFakeDockerTransport(), cfg)
	for _, labels := range []map[string]string{
		nil, helperLabels("unknown"), helperLabels("sandbox"), driverLabels("invalid", "id"),
		driverLabels(builder, "id"), driverLabels(shared, ""), {"openshell.ai/managed-by": "openshell"},
	} {
		expectResult(t, h, createRequest(sharedName, labels), 400)
	}
}

func TestStorageAdmission(t *testing.T) {
	const blocks = 1 << 20
	for _, root := range []string{"/var/lib/docker", "/var/lib/containerd"} {
		t.Run(root, func(t *testing.T) {
			cfg := testConfig(t)
			stat := syscall.Statfs_t{Bsize: 4096, Blocks: blocks, Bavail: blocks, Files: 65536, Ffree: 65536}
			cfg.free = func(path string) (storage, error) {
				if path == root {
					return filesystemStorage(stat)
				}
				return storage{4 << 30, 65536, false}, nil
			}
			h := newHandler(http.HandlerFunc(respondCreated), func() error { return nil }, newFakeDockerTransport(), cfg)
			admit := func(status int) {
				t.Helper()
				expectResult(t, h, createRequest(builderName, driverLabels(builder, "new")), status)
			}
			admit(201)
			stat.Ffree--
			admit(429)
			stat.Ffree, stat.Files = 0, 0
			admit(503)
			expectResult(t, h, createRequest(builderName+"-supervisor", helperLabels("supervisor")), 201)
			stat.Type = 0x9123683e // Btrfs has no fixed inode count.
			admit(201)
			stat.Bavail--
			admit(429)
			stat.Bavail++
			stat.Ffree = 1
			admit(503)
			stat.Files = 65536
			admit(429)
		})
	}
}

func TestPurgeUsesDriverIdentityBeforeTemplateLabels(t *testing.T) {
	tr := newFakeDockerTransport()
	const other = "ocw-0123456789abcde"
	for id, labels := range map[string]map[string]string{"workload": driverLabels(shared, "sandbox"), "supervisor": helperLabels("supervisor")} {
		labels["annotation"] = other
		tr.containers[id] = &fakeContainer{id: id, name: sharedName + "-" + id, state: "running", cgroupParent: slice, labels: labels}
	}
	if n, err := purgeContainers(tr, other); err != nil || n != 0 {
		t.Fatalf("removed %d other workspace containers: %v", n, err)
	}
	if n, err := purgeContainers(tr, shared); err != nil || n != 2 {
		t.Fatalf("removed %d owned containers: %v", n, err)
	}
}

func TestQuotaEnvOverridesRetainedCaps(t *testing.T) {
	t.Setenv("OCTO_OPENSHELL_MAX_CONTAINERS", "6")
	t.Setenv("OCTO_OPENSHELL_MAX_WORKSPACE_CONTAINERS", "3")
	cfg, err := loadQuotaConfig()
	if err != nil {
		t.Fatalf("loadQuotaConfig: %v", err)
	}
	cfg.stateDir = t.TempDir()
	cfg.supervisorPinFile = ""
	cfg.free = func(string) (storage, error) { return storage{minFreeBytes, minFreeInodes, false}, nil }

	tr := newFakeDockerTransport()
	h := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Labels map[string]string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		id := body.Labels["openshell.ai/sandbox-id"]
		tr.mu.Lock()
		tr.containers[id] = &fakeContainer{id: id, name: r.URL.Query().Get("name"), state: "exited", cgroupParent: slice, labels: body.Labels}
		tr.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}), func() error { return nil }, tr, cfg)

	// Workspace cap overridden to 3 (previously silently capped at 2).
	for i := 1; i <= 3; i++ {
		expectResult(t, h, createRequest(sharedName+fmt.Sprintf("-%d", i), driverLabels(shared, fmt.Sprintf("s-%d", i))), http.StatusCreated)
	}
	expectResult(t, h, createRequest(sharedName+"-4", driverLabels(shared, "s-4")), http.StatusTooManyRequests)

	// Total cap overridden to 6 (previously silently capped at 4).
	const otherWS = "ocw-0123456789abcde"
	otherName := "openshell-" + otherWS + "--oc-25kkfhek1cah1eyt-01d3a20f-439d-4438-a52f-da58fcead349"
	for i := 1; i <= 3; i++ {
		expectResult(t, h, createRequest(otherName+fmt.Sprintf("-%d", i), driverLabels(otherWS, fmt.Sprintf("o-%d", i))), http.StatusCreated)
	}
	expectResult(t, h, createRequest(builderName, driverLabels(builder, "b-1")), http.StatusTooManyRequests)
}
