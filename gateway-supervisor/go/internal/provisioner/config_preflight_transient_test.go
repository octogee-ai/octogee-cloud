package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func TestConfigPreflightTransientVsPermanentHTTP(t *testing.T) {
	pub, key := testEd25519Pair(t)
	sha := strings.Repeat("b", 40)
	rev := strings.Repeat("f", 40)
	const (
		gatewayID = "shared-dst"
		podUID    = "pod-shared-dst"
		slug      = "alice"
		migID     = "mig-transient-1"
		path      = "/durable-rebuild-preflight/shared-dst"
	)

	makeFixture := func(t *testing.T) (*MigrationHTTPState, string) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "openclaw.json"), []byte(`{"agents":{"entries":{"octogee-unmatched-route":{}}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		m := &MigrationHTTPState{
			GatewayID:   gatewayID,
			PublicKey:   pub,
			OpenClawDir: dir,
			Lifecycle:   &LifecycleService{},
			Runtime:     NewRuntimeTracker(),
			LookupEnv: func(k string) string {
				if k == "POD_UID" {
					return podUID
				}
				return ""
			},
		}
		return m, dir
	}

	rawBody := func(pod string) string {
		b, err := json.Marshal(map[string]any{
			"migrationId":                migID,
			"gatewayId":                  gatewayID,
			"uid":                        "u-alice",
			"slug":                       slug,
			"expectedSystemConfigCommit": rev,
			"targetOpenClawSourceSha":    sha,
			"plannedShared": map[string]any{
				"targetPodUid":  pod,
				"targetRelease": map[string]any{"openclawSourceSha": sha},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	sign := func(raw string) string {
		return SignFleetHTTPRequest(key, FleetHTTPRequest{
			Method:  http.MethodPost,
			Path:    path,
			JobID:   GatewayScopedJobID("durable-rebuild-preflight/"+migID, gatewayID),
			RawBody: raw,
		}, time.Now().UnixMilli())
	}

	t.Run("lock contention timeout returns 503 transient", func(t *testing.T) {
		m, _ := makeFixture(t)
		if err := m.lockConfig(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer m.unlockConfig()

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		raw := rawBody(podUID)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw)).WithContext(ctx)
		req.Header.Set(SignatureHeader, sign(raw))
		rec := httptest.NewRecorder()
		m.HandleConfigPreflight(rec, req, gatewayID)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "durable_config_preflight_transient") {
			t.Fatalf("got HTTP %d %s; want 503 durable_config_preflight_transient", rec.Code, rec.Body.String())
		}
	})

	t.Run("validation deadline exceeded is transient", func(t *testing.T) {
		m, _ := makeFixture(t)
		p, err := m.configPreflight(&SignedMigrationEnvelope{
			Slug:        slug,
			MigrationID: migID,
			Parsed: map[string]any{
				"gatewayId":                  gatewayID,
				"uid":                        "u-alice",
				"expectedSystemConfigCommit": rev,
				"targetOpenClawSourceSha":    sha,
				"plannedShared": map[string]any{
					"targetPodUid":  podUID,
					"targetRelease": map[string]any{"openclawSourceSha": sha},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		p.installed = func(string) (string, error) { return sha, nil }
		p.authority = func(context.Context, string, map[string]any) (fleetbroker.ConfigPreflightAuthority, error) {
			return fleetbroker.ConfigPreflightAuthority{ConfigRevision: rev, AgentIDs: []string{"octogee-alice-coach"}, Desired: map[string]any{}}, nil
		}
		p.validate = func(context.Context, string, map[string]any, map[string]any, []string, bool, func(string) string) ([]sysconfig.ConfigProjectionOmission, error) {
			return nil, context.DeadlineExceeded
		}
		_, runErr := p.run(t.Context())
		if !errors.Is(runErr, context.DeadlineExceeded) || !isTransientPreflightError(runErr) {
			t.Fatalf("got %v; want a deadline that is reported as transient", runErr)
		}
	})

	for status, transient := range map[int]bool{
		http.StatusBadRequest: false, http.StatusForbidden: false, http.StatusConflict: false,
		http.StatusTooManyRequests: true, http.StatusInternalServerError: true, http.StatusBadGateway: true,
		http.StatusServiceUnavailable: true, http.StatusGatewayTimeout: true,
	} {
		t.Run(fmt.Sprintf("authority answering %d is transient: %v", status, transient), func(t *testing.T) {
			m, _ := makeFixture(t)
			p, err := m.configPreflight(&SignedMigrationEnvelope{
				Slug:        slug,
				MigrationID: migID,
				Parsed: map[string]any{
					"gatewayId":                  gatewayID,
					"uid":                        "u-alice",
					"expectedSystemConfigCommit": rev,
					"targetOpenClawSourceSha":    sha,
					"plannedShared": map[string]any{
						"targetPodUid":  podUID,
						"targetRelease": map[string]any{"openclawSourceSha": sha},
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			p.installed = func(string) (string, error) { return sha, nil }
			p.authority = func(context.Context, string, map[string]any) (fleetbroker.ConfigPreflightAuthority, error) {
				return fleetbroker.ConfigPreflightAuthority{}, &fleetbroker.HTTPError{Status: status}
			}
			_, runErr := p.run(t.Context())
			var httpErr *fleetbroker.HTTPError
			kept := errors.As(runErr, &httpErr) && httpErr.Status == status
			if runErr == nil || kept != transient || isTransientPreflightError(runErr) != transient {
				t.Fatalf("got %v; want transient %v", runErr, transient)
			}
		})
	}

	t.Run("permanent refusal returns 409 durable_config_preflight_unavailable", func(t *testing.T) {
		m, _ := makeFixture(t)
		raw := rawBody(podUID)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
		req.Header.Set(SignatureHeader, sign(raw))
		rec := httptest.NewRecorder()
		m.HandleConfigPreflight(rec, req, gatewayID)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "durable_config_preflight_unavailable") {
			t.Fatalf("got HTTP %d %s; want 409 durable_config_preflight_unavailable", rec.Code, rec.Body.String())
		}
	})
}
