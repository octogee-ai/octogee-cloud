package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

func TestCreate(t *testing.T) {
	for _, tc := range []struct {
		path, body     string
		cpu, mem, pids int64
	}{
		{"/containers/create", `{"Image":"test"}`, 1e9, 1 << 30, 2048},
		{"/v1.47/containers/create?name=worker", `{"Image":"test","HostConfig":{"NetworkMode":"none","Memory":0,"NanoCpus":null}}`, 1e9, 1 << 30, 2048},
		{"/containers/create", `{"Image":"test","HostConfig":{"Memory":536870912,"NanoCpus":500000000,"PidsLimit":128}}`, 5e8, 1 << 29, 128},
	} {
		checked := false
		h := handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !checked || r.URL.RequestURI() != tc.path {
				t.Fatal("missing check or altered route")
			}
			b, err := io.ReadAll(r.Body)
			if err != nil || int64(len(b)) != r.ContentLength {
				t.Fatal("wrong length")
			}
			var got struct {
				Image      string
				HostConfig struct {
					NanoCpus, Memory, MemorySwap, PidsLimit, ShmSize int64
					CgroupParent, NetworkMode                        string
				}
			}
			if err = json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			c := got.HostConfig
			if got.Image != "test" || c.NanoCpus != tc.cpu || c.Memory != tc.mem || c.MemorySwap != tc.mem || c.PidsLimit != tc.pids || c.ShmSize != maxShmSize || c.CgroupParent != slice || strings.Contains(tc.body, "none") && c.NetworkMode != "none" {
				t.Errorf("wrong create %s", b)
			}
			w.WriteHeader(201)
		}), func() error { checked = true; return nil })
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body)))
		if w.Code != 201 {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestRejectBeforeDocker(t *testing.T) {
	h := handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected call to Docker") }), func() error { return errors.New("missing budget") })
	for _, data := range []string{
		`null`,
		`{`,
		`{"hostconfig":{}}`,
		`{"HostConfig":{"StorageOpt":{"size":"999G"}}}`,
		`{"HostConfig":{"storageopt":{"size":"1G"}}}`,
		`{"HostConfig":{"Memory":-1}}`,
		`{"HostConfig":{"NanoCpus":1000000001}}`,
		`{"HostConfig":{"PidsLimit":2049}}`,
		`{"HostConfig":{"Memory":2147483648}}`,
		`{"HostConfig":{"CpuQuota":4000}}`,
		`{"HostConfig":{"ShmSize":-1}}`,
		`{"HostConfig":{"ShmSize":67108865}}`,
		`{"HostConfig":{"privileged":true}}`,
		`{"HostConfig":{"Privileged":true,"Privileged":false}}`,
		`{"HostConfig":{"Privileged":true}}`,
		`{"HostConfig":{"NetworkMode":"host"}}`,
		`{"HostConfig":{"PidMode":"host"}}`,
		`{"HostConfig":{"IpcMode":"host"}}`,
		`{"HostConfig":{"UtsMode":"host"}}`,
		`{"HostConfig":{"UsernsMode":"host"}}`,
		`{"HostConfig":{"networkmode":"none"}}`,
		`{"HostConfig":{"VolumesFrom":["other"]}}`,
		`{"HostConfig":{"Devices":[{"PathOnHost":"/dev/kmsg","PathInContainer":"/dev/kmsg"}]}}`,
		`{"HostConfig":{"DeviceRequests":[{"Count":1}]}}`,
		`{"HostConfig":{"CapAdd":["SYS_MODULE"]}}`,
		`{"HostConfig":{"CapAdd":["cap_bpf"]}}`,
		`{"HostConfig":{"CapAdd":["CAP_MAC_ADMIN"]}}`,
		`{"HostConfig":{"CapAdd":["SYS_RAWIO"]}}`,
		`{"HostConfig":{"CapAdd":["ALL"]}}`,
		`{"HostConfig":{"capadd":["NET_ADMIN"]}}`,
		`{"HostConfig":{"Binds":["/run/docker.sock:/run/docker.sock:ro"]}}`,
		`{"HostConfig":{"Binds":["/var/run/docker.sock:/var/run/docker.sock:ro"]}}`,
		`{"HostConfig":{"Binds":["/run/octo-openshell-quota/docker.sock:/sock:ro"]}}`,
		`{"HostConfig":{"Binds":["/var/lib/octo-openshell-quota:/state:ro"]}}`,
		`{"HostConfig":{"Binds":["/var/lib/octogee/openshell/tls:/tls:ro"]}}`,
		`{"HostConfig":{"Binds":["/var/lib/octogee/openshell/client:/client:ro"]}}`,
		`{"HostConfig":{"Binds":["/root:/mnt/root:ro"]}}`,
		`{"HostConfig":{"Binds":["/home/octo:/mnt/home:ro"]}}`,
		`{"HostConfig":{"Binds":["/srv/octogee/tokens:/tokens:ro"]}}`,
		`{"HostConfig":{"Binds":["/etc/octogee-registry-credentials:/creds:ro"]}}`,
		`{"HostConfig":{"Binds":["/etc/shadow:/shadow:ro"]}}`,
		`{"HostConfig":{"Binds":["/etc/ssh:/ssh:ro"]}}`,
		`{"HostConfig":{"Binds":["/etc/resolv.conf:/etc/resolv.conf:rw"]}}`,
		`{"HostConfig":{"Binds":["/etc:/etc:ro"]}}`,
		`{"HostConfig":{"Binds":["/proc:/hostproc:ro"]}}`,
		`{"HostConfig":{"Binds":["/sys:/hostsys:ro"]}}`,
		`{"HostConfig":{"Binds":["/dev:/hostdev:ro"]}}`,
		`{"HostConfig":{"Binds":["/dev/sda:/dev/sda:ro"]}}`,
		`{"HostConfig":{"Mounts":[{"Type":"bind","Source":"/var/run/docker.sock","ReadOnly":true}]}}`,
		`{"HostConfig":{"Mounts":[{"Type":"bind","Source":"/etc/hosts","ReadOnly":false}]}}`,
		`{"HostConfig":{"Mounts":[{"type":"bind","Source":"/root","ReadOnly":true}]}}`,
		`{"HostConfig":{"NetworkMode":"container:../evil"}}`,
		strings.Repeat(" ", maxCreate+1),
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1.45/containers/create", strings.NewReader(data)))
		if w.Code != 400 {
			t.Errorf("expected 400 for %s, got %d (%s)", data[:min(len(data), 100)], w.Code, w.Body.String())
		}
	}
	// Path normalization bypass attempts.
	for path, status := range map[string]int{
		"/containers/create":               503,
		"//containers/create":              503,
		"/containers/x/../create":          503,
		"/v1.47//containers/create":        503,
		"/v1.47/containers/fixture/update": 403,
		"/containers/fixture/update/":      403,
		"//v1.47/containers/foo/update/":   403,
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader("{}")))
		if w.Code != status {
			t.Errorf("path %s: got %d, want %d", path, w.Code, status)
		}
	}
}

func TestAllowsDriverSupervisorCapsAndSafeBinds(t *testing.T) {
	body := `{
		"Image": "sandbox",
		"HostConfig": {
			"CapAdd": ["NET_ADMIN", "SYS_ADMIN", "SETUID", "SETGID", "CHOWN", "DAC_OVERRIDE"],
			"Binds": [
				"/etc/resolv.conf:/etc/resolv.conf:ro",
				"/etc/hosts:/etc/hosts:ro",
				"/etc/localtime:/etc/localtime:ro",
				"/etc/ssl/certs:/etc/ssl/certs:ro",
				"/etc/ca-certificates:/etc/ca-certificates:ro",
				"/dev/null:/dev/null:rw",
				"/dev/urandom:/dev/urandom:ro",
				"/dev/random:/dev/random:ro",
				"/dev/net/tun:/dev/net/tun:rw",
				"sandbox-vol:/sandbox:rw"
			],
			"Mounts": [
				{"Type": "bind", "Source": "/etc/resolv.conf", "ReadOnly": true},
				{"Type": "volume", "Source": "named-vol", "ReadOnly": false}
			],
			"ShmSize": 33554432
		}
	}`
	h := handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}), func() error { return nil })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1.47/containers/create", strings.NewReader(body)))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid supervisor config, got %d: %s", w.Code, w.Body.String())
	}
}

func TestSlice(t *testing.T) {
	d := fstest.MapFS{}
	for k, v := range map[string]string{"cpu.max": "200000 100000", "memory.max": "4294967296", "memory.swap.max": "0", "pids.max": "4096"} {
		d[k] = &fstest.MapFile{Data: []byte(v + "\n")}
	}
	if err := checkSlice(d); err != nil {
		t.Fatal(err)
	}
	d["memory.max"].Data = []byte("max")
	if checkSlice(d) == nil {
		t.Fatal("accepted unlimited slice")
	}
	delete(d, "memory.max")
	if checkSlice(d) == nil {
		t.Fatal("accepted missing control")
	}

	t.Setenv("OCTO_OPENSHELL_SLICE_CPU_MAX", "400000 100000")
	t.Setenv("OCTO_OPENSHELL_SLICE_MEMORY_MAX", "8589934592")
	t.Setenv("OCTO_OPENSHELL_SLICE_SWAP_MAX", "0")
	t.Setenv("OCTO_OPENSHELL_SLICE_PIDS_MAX", "8192")
	d2 := fstest.MapFS{
		"cpu.max":         &fstest.MapFile{Data: []byte("400000 100000\n")},
		"memory.max":      &fstest.MapFile{Data: []byte("8589934592\n")},
		"memory.swap.max": &fstest.MapFile{Data: []byte("0\n")},
		"pids.max":        &fstest.MapFile{Data: []byte("8192\n")},
	}
	if err := checkSlice(d2); err != nil {
		t.Fatalf("expected env-configured slice to pass: %v", err)
	}
}

type infoResponse string

func (info infoResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != "/info" || r.Method != "GET" {
		return nil, errors.New("wrong route")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(info)))}, nil
}

func TestEngine(t *testing.T) {
	const info = `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"SwapLimit":true,"CpuCfsQuota":true,"PidsLimit":true}`
	cfg := quotaConfig{layerMiB: 12288}
	btrfs := `{"Driver":"btrfs",` + info[1:]
	if err := cfg.checkEngine(infoResponse(btrfs)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{info, strings.Replace(btrfs, "btrfs", "overlay2", 1),
		`{"DriverStatus":[["driver-type","io.containerd.snapshotter.v1"]],` + btrfs[1:]} {
		if cfg.checkEngine(infoResponse(bad)) == nil {
			t.Fatal("accepted unqualified storage driver")
		}
	}
	if err := defaultQuotaConfig().checkEngine(infoResponse(info)); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"systemd", "CgroupVersion", "MemoryLimit", "SwapLimit", "CpuCfsQuota", "PidsLimit"} {
		if defaultQuotaConfig().checkEngine(infoResponse(strings.Replace(info, key, "missing", 1))) == nil {
			t.Errorf("accepted missing %s", key)
		}
	}
}

func TestOperatorLayerLimit(t *testing.T) {
	const option = "OCTO_OPENSHELL_LAYER_MIB"
	for _, bad := range []string{"0", "-1", "1.5", "9223372036854775807"} {
		t.Setenv(option, bad)
		if _, err := loadQuotaConfig(); err == nil {
			t.Fatalf("accepted unsafe layer size %s", bad)
		}
	}
	t.Setenv(option, "12288")
	cfg, err := loadQuotaConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.supervisorPinFile = ""
	h := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			HostConfig struct{ StorageOpt map[string]string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.HostConfig.StorageOpt) != 1 ||
			req.HostConfig.StorageOpt["size"] != "12288M" {
			t.Fatalf("wrong operator storage policy %+v, %v", req, err)
		}
		w.WriteHeader(201)
	}), func() error { return nil }, nil, cfg)
	for _, body := range []string{`{}`, `{"HostConfig":{"StorageOpt":{}}}`, `{"HostConfig":{"StorageOpt":null}}`} {
		expectResult(t, h, httptest.NewRequest("POST", "/containers/create", strings.NewReader(body)), 201)
	}
}

type fakeContainer struct {
	id           string
	name         string
	state        string
	cgroupParent string
	labels       map[string]string
}

type fakeDockerTransport struct {
	mu         sync.Mutex
	containers map[string]*fakeContainer
	deleted    []string
}

func newFakeDockerTransport() *fakeDockerTransport {
	return &fakeDockerTransport{containers: map[string]*fakeContainer{}}
}

func (f *fakeDockerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	jsonResp := func(status int, v any) *http.Response {
		b, _ := json.Marshal(v)
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(b))),
		}
	}

	if r.Method == http.MethodGet && r.URL.Path == "/containers/json" {
		all := r.URL.Query().Get("all") == "true"
		out := []map[string]any{}
		for _, c := range f.containers {
			if !all && c.state != "running" {
				continue
			}
			out = append(out, map[string]any{
				"Id":     c.id,
				"Names":  []string{"/" + c.name},
				"State":  c.state,
				"Labels": c.labels,
			})
		}
		return jsonResp(http.StatusOK, out), nil
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json") {
		ref := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/json")
		ref, _ = url.PathUnescape(ref)
		for _, c := range f.containers {
			if c.id == ref || c.name == ref {
				return jsonResp(http.StatusOK, map[string]any{
					"Id":         c.id,
					"Name":       "/" + c.name,
					"Config":     map[string]any{"Labels": c.labels},
					"HostConfig": map[string]any{"CgroupParent": c.cgroupParent},
				}), nil
			}
		}
		return jsonResp(http.StatusNotFound, map[string]any{"message": "not found"}), nil
	}
	if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/containers/") {
		id := strings.TrimPrefix(r.URL.Path, "/containers/")
		id, _ = url.PathUnescape(id)
		f.deleted = append(f.deleted, r.URL.RequestURI())
		if _, ok := f.containers[id]; ok {
			delete(f.containers, id)
			return jsonResp(http.StatusNoContent, ""), nil
		}
		return jsonResp(http.StatusNotFound, map[string]any{"message": "not found"}), nil
	}
	return nil, fmt.Errorf("unexpected %s %s", r.Method, r.URL.RequestURI())
}

func TestSharedContainerRefVerification(t *testing.T) {
	tr := newFakeDockerTransport()
	tr.containers["sbx-sup"] = &fakeContainer{id: "sbx-sup", name: "sbx-sup", state: "running", cgroupParent: slice}
	tr.containers["host-gw"] = &fakeContainer{id: "host-gw", name: "host-gw", state: "running", cgroupParent: "system.slice"}

	h := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}), func() error { return nil }, tr, defaultQuotaConfig())

	// Allowed: container inside octosandboxes.slice.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/containers/create", strings.NewReader(`{"Image":"sbx","HostConfig":{"NetworkMode":"container:sbx-sup"}}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for shared ref in %s, got %d: %s", slice, w.Code, w.Body.String())
	}

	// Rejected: container outside octosandboxes.slice.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/containers/create", strings.NewReader(`{"Image":"sbx","HostConfig":{"NetworkMode":"container:host-gw"}}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for shared ref outside %s, got %d", slice, w.Code)
	}

	// Rejected: missing container.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/containers/create", strings.NewReader(`{"Image":"sbx","HostConfig":{"PidMode":"container:nonexistent"}}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing shared ref, got %d", w.Code)
	}
}

func TestActiveQuotasAndPerWorkspaceFairness(t *testing.T) {
	const wsA = "ocw-0123456789abcde"
	const wsB = "ocw-fedcba987654321"
	tr := newFakeDockerTransport()
	// Exited container must not count against quotas.
	tr.containers["exited-a"] = &fakeContainer{id: "exited-a", name: "exited-a", state: "exited", cgroupParent: slice, labels: map[string]string{"ws": wsA}}
	// Active containers for wsA (cap=2).
	tr.containers["a1"] = &fakeContainer{id: "a1", name: "a1", state: "running", cgroupParent: slice, labels: map[string]string{"ws": wsA}}
	tr.containers["a2"] = &fakeContainer{id: "a2", name: "a2", state: "created", cgroupParent: slice, labels: map[string]string{"ws": wsA}}

	var seq atomic.Int64
	cfg := quotaConfig{maxContainers: 3, maxWorkspaceContainers: 2}
	h := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := fmt.Sprintf("c-%d", seq.Add(1))
		tr.mu.Lock()
		tr.containers[id] = &fakeContainer{id: id, name: r.URL.Query().Get("name"), state: "created", cgroupParent: slice}
		tr.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}), func() error { return nil }, tr, cfg)

	// wsA is at 2/2 -> 429.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/containers/create", strings.NewReader(`{"Image":"sbx","Labels":{"ws":"`+wsA+`"}}`)))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for wsA over workspace cap, got %d: %s", w.Code, w.Body.String())
	}

	// wsB is at 0/2 and total is 2/3 -> allowed!
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/containers/create?name=sbx-"+wsB, strings.NewReader(`{"Image":"sbx"}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for wsB within caps, got %d: %s", w.Code, w.Body.String())
	}

	// Now total is 3/3 -> even wsB is rejected with 429.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/containers/create?name=sbx-"+wsB+"-2", strings.NewReader(`{"Image":"sbx"}`)))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when global container cap reached, got %d", w.Code)
	}
}

func TestPurgeWorkspaceAndPurgeAll(t *testing.T) {
	const wsA = "ocw-0123456789abcde"
	const wsB = "ocw-fedcba987654321"
	tr := newFakeDockerTransport()
	tr.containers["host"] = &fakeContainer{id: "host", name: "octogee-gateway", state: "running", cgroupParent: "system.slice", labels: map[string]string{"ws": wsA}}
	tr.containers["a-lbl"] = &fakeContainer{id: "a-lbl", name: "worker-1", state: "running", cgroupParent: slice, labels: map[string]string{"workspace": wsA}}
	tr.containers["a-name"] = &fakeContainer{id: "a-name", name: "sbx-" + wsA, state: "exited", cgroupParent: slice}
	tr.containers["b-lbl"] = &fakeContainer{id: "b-lbl", name: "worker-2", state: "running", cgroupParent: slice, labels: map[string]string{"workspace": wsB}}

	if _, err := purgeContainers(tr, "not-a-workspace"); err == nil {
		t.Fatal("expected invalid workspace name to be rejected")
	}

	removed, err := purgeContainers(tr, wsA)
	if err != nil {
		t.Fatalf("purgeContainers(wsA): %v", err)
	}
	if removed != 2 {
		t.Fatalf("expected 2 removed for wsA, got %d", removed)
	}
	if _, ok := tr.containers["host"]; !ok {
		t.Fatal("expected non-slice container to survive purge-workspace")
	}
	if _, ok := tr.containers["b-lbl"]; !ok {
		t.Fatal("expected wsB container to survive purge-workspace(wsA)")
	}
	for _, uri := range tr.deleted {
		if !strings.Contains(uri, "force=true&v=true") {
			t.Fatalf("expected force=true&v=true, got %s", uri)
		}
	}

	removedAll, err := purgeContainers(tr, "")
	if err != nil {
		t.Fatalf("purgeContainers(all): %v", err)
	}
	if removedAll != 1 {
		t.Fatalf("expected 1 remaining slice container removed by purge-all, got %d", removedAll)
	}
	if _, ok := tr.containers["host"]; !ok {
		t.Fatal("expected non-slice container to survive purge-all")
	}
}

func TestRejectsVolumeDriverConfigAndUnsafeSecurityOpt(t *testing.T) {
	tr := newFakeDockerTransport()
	h := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}), func() error { return nil }, tr, defaultQuotaConfig())

	rejected := []string{
		`{"Image":"sbx","HostConfig":{"Mounts":[{"Type":"volume","Target":"/host","VolumeOptions":{"DriverConfig":{"Name":"local","Options":{"type":"none","o":"bind","device":"/"}}}}]}}`,
		`{"Image":"sbx","HostConfig":{"Mounts":[{"Target":"/host","VolumeOptions":{"DriverConfig":{"Name":"local","Options":{"o":"bind","device":"/var/run/docker.sock"}}}}]}}`,
		`{"Image":"sbx","HostConfig":{"Mounts":[{"Type":"image","Target":"/x"}]}}`,
		`{"Image":"sbx","HostConfig":{"SecurityOpt":["seccomp=unconfined"]}}`,
		`{"Image":"sbx","HostConfig":{"SecurityOpt":["label=disable"]}}`,
		`{"Image":"sbx","HostConfig":{"SecurityOpt":["apparmor=unconfined"]}}`,
		`{"Image":"sbx","HostConfig":{"SecurityOpt":["no-new-privileges=false"]}}`,
	}
	for _, body := range rejected {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/containers/create", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for %s, got %d: %s", body, w.Code, w.Body.String())
		}
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/containers/create", strings.NewReader(`{"Image":"sbx","HostConfig":{"SecurityOpt":["no-new-privileges:true"],"Mounts":[{"Type":"volume","Target":"/data"}]}}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for safe SecurityOpt and volume mount without DriverConfig, got %d: %s", w.Code, w.Body.String())
	}
}
