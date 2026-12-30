package provisioner

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPreflightSignedScope(t *testing.T) {
	pub, key := testEd25519Pair(t)
	m := &MigrationHTTPState{PublicKey: pub, GatewayID: "gw-test"}
	path := "/durable-rebuild-preflight/gw-test"
	raw := `{"slug":"alice","migrationId":"mig-1"}`
	for job, want := range map[string]int{"mig-1": 401, "durable-rebuild-preflight/mig-1": 400} {
		req := httptest.NewRequest("POST", path, strings.NewReader(raw))
		req.Header.Set("X-Fleet-Controller-Signature", SignFleetHTTPRequest(key, FleetHTTPRequest{Method: "POST", Path: path, JobID: GatewayScopedJobID(job, m.GatewayID), RawBody: raw}, time.Now().UnixMilli()))
		rec := httptest.NewRecorder()
		m.HandleConfigPreflight(rec, req, m.GatewayID)
		if rec.Code != want {
			t.Fatalf("%s: %d %s", job, rec.Code, rec.Body)
		}
	}
}
func TestPreflightCandidateAuthority(t *testing.T) {
	for _, tc := range []string{"ready", "stale root", "absent configured file", "wrong instance", "drifted build", "changed owner", "changed config", "store sidecar", "unheld"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			pod := "octogee-gateway-gw-test-vm-123"
			m := &MigrationHTTPState{Lifecycle: &LifecycleService{Isolated: true, BuilderSlug: "alice"}, Runtime: NewRuntimeTracker(), ProcessGate: surgeopenclaw.NewGate(dir, nil), LookupEnv: func(k string) string {
				if k == "POD_UID" {
					return pod
				}
				return ""
			}, GatewayID: "gw-test", OpenClawDir: dir}
			if _, err := m.ProcessGate.Ensure(pod, tc == "unheld"); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "system_config", "openclaw.json")
			m.Lifecycle.OpenClawConfig = path
			if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			raw := `{"agents":{"entries":{"octogee-unmatched-route":{}}},"cron":{"enabled":false}}`
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "stale root":
				if err := os.WriteFile(filepath.Join(dir, "openclaw.json"), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			case "absent configured file":
				if err := os.Rename(path, filepath.Join(dir, "openclaw.json")); err != nil {
					t.Fatal(err)
				}
			}
			rev, sha := strings.Repeat("f", 40), strings.Repeat("b", 40)
			instance := "123"
			if tc == "wrong instance" {
				instance = "456"
			}
			p, err := m.configPreflight(&SignedMigrationEnvelope{Slug: "alice", MigrationID: "mig-id", Parsed: map[string]any{"gatewayId": "gw-test", "uid": "u", "expectedSystemConfigCommit": rev, "targetOpenClawSourceSha": sha, "isolatedCandidate": map[string]any{"targetInstanceId": instance, "targetRelease": map[string]any{"openclawSourceSha": sha}}}})
			if tc == "wrong instance" {
				if err == nil {
					t.Fatal("accepted wrong instance")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			p.installed = func(string) (string, error) {
				if tc == "drifted build" {
					return rev, nil
				}
				return sha, nil
			}
			calls := 0
			agent := "octogee-alice-coach"
			p.authority = func(_ context.Context, kind string, in map[string]any) (fleetbroker.ConfigPreflightAuthority, error) {
				calls++
				if in["uid"] != "u" || in["slug"] != "alice" || in["expectedSystemConfigCommit"] != rev || kind != "isolatedConfigPreflight" {
					t.Fatalf("authority %s %v", kind, in)
				}
				x := fleetbroker.ConfigPreflightAuthority{ConfigRevision: rev, AgentIDs: []string{agent}, Desired: map[string]any{}}
				if tc == "changed owner" && calls == 2 {
					x.AgentIDs = []string{"octogee-eve-coach"}
				}
				return x, nil
			}
			p.validate = func(_ context.Context, _ string, _ map[string]any, b map[string]any, _ []string, defaults bool, _ func(string) string) ([]sysconfig.ConfigProjectionOmission, error) {
				if !defaults || preflightObject(preflightObject(b["agents"])["entries"])[agent] == nil {
					t.Fatal("missing projection")
				}
				if tc == "changed config" {
					return nil, os.WriteFile(path, []byte("{}"), 0600)
				}
				if tc == "store sidecar" {
					sidecar := runtimerestore.AgentStorePath(dir, agent) + "-wal"
					if err := os.MkdirAll(filepath.Dir(sidecar), 0700); err != nil {
						t.Fatal(err)
					}
					return nil, os.WriteFile(sidecar, nil, 0600)
				}
				return []sysconfig.ConfigProjectionOmission{}, nil
			}
			got, err := p.run(t.Context())
			if tc != "ready" && tc != "stale root" {
				if err == nil {
					t.Fatalf("accepted %v", got)
				}
				return
			}
			after, readErr := os.ReadFile(path)
			if err != nil || got["configRevision"] != rev || calls != 2 || string(after) != raw || readErr != nil {
				t.Fatalf("got %v calls %d err %v readErr %v", got, calls, err, readErr)
			}
		})
	}
}
