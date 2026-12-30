package provisioner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublishInitialRuntimeStatusReadsBuildInfoWithoutSubprocess(t *testing.T) {
	openclawDir := t.TempDir()
	installDir := t.TempDir()
	binPath := filepath.Join(installDir, "openclaw")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	distDir := filepath.Join(installDir, "runtime", "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(distDir, "build-info.json"), []byte(`{"version":"2026.12.30-aot","commit":"0123456789abcdef0123456789abcdef01234567"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	ver, needsProbe := PublishInitialRuntimeStatus(openclawDir, binPath, func(string) string { return "" }, time.Now)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("PublishInitialRuntimeStatus blocked for %v", elapsed)
	}
	if ver != "2026.12.30-aot" || needsProbe {
		t.Fatalf("got ver=%q needsProbe=%v, want 2026.12.30-aot / false", ver, needsProbe)
	}

	raw, err := os.ReadFile(filepath.Join(openclawDir, "system_config.status.json"))
	if err != nil {
		t.Fatalf("expected system_config.status.json written immediately: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("invalid system_config.status.json: %v", err)
	}
	if doc["openclawVersion"] != "2026.12.30-aot" {
		t.Fatalf("openclawVersion = %v, want 2026.12.30-aot", doc["openclawVersion"])
	}
	if doc["openclawForkSha"] != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("openclawForkSha = %v", doc["openclawForkSha"])
	}
}

func TestPublishInitialRuntimeStatusAndAsyncProbeUpdatesStatusAndFleetState(t *testing.T) {
	openclawDir := t.TempDir()
	missingBin := filepath.Join(t.TempDir(), "missing-openclaw")

	buildInfo, needsProbe := PublishInitialRuntimeStatusWithOptions(InitialRuntimeStatusOptions{
		OpenClawDir:        openclawDir,
		BinaryPath:         missingBin,
		LookupEnv:          func(string) string { return "" },
		BuildMetadataPaths: []string{},
		Now:                time.Now,
	})
	ver := buildInfo.Version
	if ver != "unknown" || !needsProbe {
		t.Fatalf("got ver=%q needsProbe=%v, want unknown / true", ver, needsProbe)
	}

	// system_config.status.json must ALREADY exist with non-empty version & sha
	// so gateway-edge CapabilityHeartbeat never stalls for a 5s ticker cycle.
	raw, err := os.ReadFile(filepath.Join(openclawDir, "system_config.status.json"))
	if err != nil {
		t.Fatalf("expected immediate system_config.status.json: %v", err)
	}
	var initial map[string]any
	if err := json.Unmarshal(raw, &initial); err != nil {
		t.Fatal(err)
	}
	if initial["openclawVersion"] != "unknown" || initial["openclawForkSha"] != "unknown" {
		t.Fatalf("unexpected initial status: %+v", initial)
	}

	var currentVer atomic.Value
	currentVer.Store(ver)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(pub)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	handler := NewHTTPHandler(ServerOptions{
		GatewayID:       "gw-probe-1",
		Version:         "v1",
		OpenClawVersion: ver,
		OpenClawVersionFn: func() string {
			v, _ := currentVer.Load().(string)
			return v
		},
		OpenClawDir: openclawDir,
		PublicKey:   pubPEM,
		LookupEnv:   func(string) string { return "" },
	})

	callFleetState := func() string {
		t.Helper()
		body := `{"requestId":"req-1","gatewayId":"gw-probe-1"}`
		req := httptest.NewRequest(http.MethodPost, "/fleet-state/gw-probe-1", strings.NewReader(body))
		req.Header.Set(SignatureHeader, SignFleetHTTPRequest(priv, FleetHTTPRequest{
			Method:  http.MethodPost,
			Path:    "/fleet-state/gw-probe-1",
			JobID:   "req-1",
			RawBody: body,
		}, time.Now().UnixMilli()))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("fleet-state status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		s, _ := out["openclawVersion"].(string)
		return s
	}

	// Handler serves immediately before the slow probe finishes.
	if got := callFleetState(); got != "unknown" {
		t.Fatalf("pre-probe fleet-state openclawVersion = %q, want unknown", got)
	}

	releaseProbe := make(chan struct{})
	updated := make(chan string, 1)
	go StartAsyncOpenClawVersionProbe(context.Background(), openclawDir, missingBin, func(string) string {
		<-releaseProbe
		return "2026.12.30-probed"
	}, func(probed string) {
		currentVer.Store(probed)
		updated <- probed
	})

	// Still responsive while probe is blocked.
	if got := callFleetState(); got != "unknown" {
		t.Fatalf("during-probe fleet-state openclawVersion = %q, want unknown", got)
	}

	close(releaseProbe)
	select {
	case got := <-updated:
		if got != "2026.12.30-probed" {
			t.Fatalf("updated = %q, want 2026.12.30-probed", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async version probe update")
	}

	if got := callFleetState(); got != "2026.12.30-probed" {
		t.Fatalf("post-probe fleet-state openclawVersion = %q, want 2026.12.30-probed", got)
	}
	rawAfter, err := os.ReadFile(filepath.Join(openclawDir, "system_config.status.json"))
	if err != nil {
		t.Fatal(err)
	}
	var after map[string]any
	if err := json.Unmarshal(rawAfter, &after); err != nil {
		t.Fatal(err)
	}
	if after["openclawVersion"] != "2026.12.30-probed" {
		t.Fatalf("post-probe system_config.status.json openclawVersion = %v, want 2026.12.30-probed", after["openclawVersion"])
	}
}

func TestPublishInitialRuntimeStatusUnknownVersionTriggersProbeAndRefreshKeepsCommit(t *testing.T) {
	openclawDir := t.TempDir()
	metaFile := filepath.Join(t.TempDir(), "build-info.json")
	if err := os.WriteFile(metaFile, []byte(`{"version":"unknown","commit":"abcdef0123456789abcdef0123456789abcdef01"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	info, needsProbe := PublishInitialRuntimeStatusWithOptions(InitialRuntimeStatusOptions{
		OpenClawDir:        openclawDir,
		LookupEnv:          func(string) string { return "" },
		BuildMetadataPaths: []string{metaFile},
		Now:                time.Now,
	})
	if info.Version != "unknown" || !needsProbe {
		t.Fatalf("expected unknown version to schedule async probe, got info=%+v needsProbe=%v", info, needsProbe)
	}
	if info.Commit != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("unexpected commit: %q", info.Commit)
	}

	status, err := RefreshSystemConfigRuntimeHealth(context.Background(), RuntimeHealthOptions{
		OpenClawDir:             openclawDir,
		LookupEnv:               func(string) string { return "" },
		FallbackOpenClawForkSha: info.Commit,
		ProbeHealthy:            func(context.Context) bool { return true },
	})
	if err != nil {
		t.Fatalf("RefreshSystemConfigRuntimeHealth: %v", err)
	}
	if status["openclawForkSha"] != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("openclawForkSha = %v, want retained commit", status["openclawForkSha"])
	}
}
