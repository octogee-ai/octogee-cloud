package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const supervisorRequest = `{"Image":"sha256:test","User":"65534:65534","Entrypoint":["/openshell-supervisor"],"Labels":{"openshell.ai/isolation-role":"supervisor","openshell.ai/managed-by":"openshell"},"HostConfig":{"NetworkMode":"bridge","CapDrop":["ALL"],"ReadonlyRootfs":true,"SecurityOpt":["no-new-privileges:true"]}}`

func TestPrivateSupervisorAdmission(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		ok       bool
	}{
		{"", "", true},
		{"bridge", "host", false},
		{"bridge", "octo-supervisors", false},
		{"sha256:test", "sha256:other", false},
		{"65534:65534", "0", false},
		{"/openshell-supervisor", "/bin/sh", false},
		{`"supervisor"`, `"staging"`, false},
		{"ALL", "SYS_ADMIN", false},
		{"Rootfs\":true", "Rootfs\":false", false},
		{`"Image":`, `"NetworkingConfig":{"EndpointsConfig":{"octo-supervisors":{}}},"Image":`, false},
	} {
		data := []byte(strings.Replace(supervisorRequest, tc.from, tc.to, 1))
		got, err := defaultQuotaConfig().boundedCreateWithAdmission(data, "", "sha256:test")
		if !tc.ok {
			if err == nil {
				t.Errorf("accepted %q -> %q", tc.from, tc.to)
			}
			continue
		}
		var body struct{ HostConfig struct{ NetworkMode string } }
		if err != nil || json.Unmarshal(got.body, &body) != nil || body.HostConfig.NetworkMode != "octo-supervisors" {
			t.Fatalf("invalid supervisor routing: %v %s", err, got.body)
		}
	}
}

func TestNoUntrustedSupervisorNetwork(t *testing.T) {
	for _, body := range []string{
		`{"HostConfig":{"NetworkMode":"octo-supervisors"}}`,
		`{"HostConfig":{"NetworkMode":"container:supervisor"}}`,
		`{"NetworkingConfig":{"EndpointsConfig":{"octo-supervisors":{}}}}`,
	} {
		if _, err := defaultQuotaConfig().boundedCreateWithAdmission([]byte(body), "", "sha256:test"); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
	for _, path := range []string{"/networks/octo-supervisors/connect", "/v1.47/networks/id/connect"} {
		h := handler(http.HandlerFunc(respondCreated), func() error { return nil })
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader("{}")))
		if w.Code != 403 {
			t.Errorf("%s got %d", path, w.Code)
		}
	}
}

func TestPrivateNetworkHelpers(t *testing.T) {
	for _, body := range []string{`{}`, `{"Labels":{"openshell.ai/managed-by":"openshell","openshell.ai/isolation-role":"identity"}}`} {
		adm, err := defaultQuotaConfig().boundedCreateWithAdmission([]byte(body), "", "pin")
		if err != nil || !strings.Contains(string(adm.body), `"NetworkMode":"none"`) || !strings.Contains(string(adm.body), "octosandboxes.slice") {
			t.Fatalf("%s %v", adm.body, err)
		}
	}
}

func TestPinnedSupervisorAdmissionPreservesBudgets(t *testing.T) {
	cfg, err := loadQuotaConfig()
	if err != nil || cfg.supervisorPinFile == "" {
		t.Fatal("production must require pin")
	}
	cfg.supervisorPinFile = filepath.Join(t.TempDir(), "pin")
	pin := "sha256:" + strings.Repeat("a", 64)
	data := strings.Replace(supervisorRequest, "sha256:test", pin, 1)
	h := newHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil || int64(len(raw)) != r.ContentLength {
			t.Fatal("invalid forwarded body")
		}
		for _, part := range []string{`"NetworkMode":"octo-supervisors"`, `"CgroupParent":"octosandboxes.slice"`, `"Memory":1073741824`, `"NanoCpus":1000000000`, `"PidsLimit":2048`} {
			if !strings.Contains(string(raw), part) {
				t.Fatalf("missing %s", part)
			}
		}
		w.WriteHeader(http.StatusCreated)
	}), func() error { return nil }, nil, cfg)
	request := func() *http.Request {
		return httptest.NewRequest("POST", "/containers/create", strings.NewReader(data))
	}
	expectResult(t, h, request(), 503)
	for _, v := range []struct {
		value  string
		status int
	}{{"", 503}, {"sha256:" + strings.Repeat("b", 64), 400}, {pin, 201}} {
		if err := os.WriteFile(cfg.supervisorPinFile, []byte(v.value), 0600); err != nil {
			t.Fatal(err)
		}
		expectResult(t, h, request(), v.status)
	}
}
