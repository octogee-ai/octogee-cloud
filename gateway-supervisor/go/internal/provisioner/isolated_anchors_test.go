package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type isolatedAnchorOpsStub struct {
	mu          sync.Mutex
	anchors     map[string]runtimerestore.PostgresAnchor
	readCount   atomic.Int32
	verifyCount atomic.Int32
}

func (s *isolatedAnchorOpsStub) ReadPostgresAgentAnchor(_ context.Context, file string) (*runtimerestore.PostgresAnchor, error) {
	s.readCount.Add(1)
	if _, err := os.Stat(file); err != nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.anchors[file]; ok {
		cp := a
		return &cp, nil
	}
	return nil, nil
}

func (s *isolatedAnchorOpsStub) WriteAnchorTempFile(context.Context, string, runtimerestore.PostgresAnchor) error {
	return nil
}

func (s *isolatedAnchorOpsStub) QueryPostgresStore(_ context.Context, a runtimerestore.PostgresAnchor, sql string) ([]map[string]any, error) {
	s.verifyCount.Add(1)
	if strings.Contains(sql, "openclaw_schema_meta") {
		return []map[string]any{{"store_id": a.StoreID}}, nil
	}
	if a.Schema == "app1" {
		return []map[string]any{{"agent_id": "octogee-alice-proj-app1-coach"}}, nil
	}
	return []map[string]any{{"agent_id": "octogee-alice-coach"}}, nil
}

func (s *isolatedAnchorOpsStub) SQLiteHasJournalTable(context.Context, string) (bool, error) {
	return true, nil
}

func TestReportServingAnchorsCachesStatFingerprintBeforeAnchorReads(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(root, "token")
	if err := os.WriteFile(tokenFile, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}

	lease := "lease-1"
	gen := int64(2)
	applied := int64(1700000001000)
	if _, err := identity.WriteUserClaim(root, identity.UserClaimRecord{
		SchemaVersion:    1,
		GatewayID:        "gw-iso",
		OwnerUID:         "u1",
		BuilderSlug:      "alice",
		LeaseID:          &lease,
		Generation:       &gen,
		ClaimedAt:        1700000000000,
		OverlayAppliedAt: &applied,
	}); err != nil {
		t.Fatal(err)
	}

	gate := surgeopenclaw.NewGate(root, nil)
	gateBytes, _ := json.Marshal(surgeopenclaw.GateState{
		Version: 1,
		PodUID:  "pod-iso",
		Role:    "normal",
		Mode:    "permitted",
		Phase:   "running",
	})
	if err := os.WriteFile(filepath.Join(root, surgeopenclaw.SurgeOpenClawProcessGateFile), gateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteMountedMarker(filepath.Join(root, "customers"), "alice"); err != nil {
		t.Fatal(err)
	}

	coachID := "octogee-alice-coach"
	coachFile := runtimerestore.AgentStorePath(root, coachID)
	stateFile := runtimerestore.LocalStateStorePath(root)
	for _, p := range []string{coachFile, stateFile} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("v1"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ops := &isolatedAnchorOpsStub{
		anchors: map[string]runtimerestore.PostgresAnchor{
			coachFile: {StoreID: "11111111-1111-4111-8111-111111111111", Schema: "alice_coach_v1"},
			stateFile: {StoreID: "22222222-2222-4222-8222-222222222222", Schema: "alice_state_v1"},
		},
	}

	var epoch atomic.Int64
	epoch.Store(5)
	var reportCalls atomic.Int32
	var report fleetbroker.ReportAgentAnchorsInput
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonResp := func(v any) (*http.Response, error) {
			raw, _ := json.Marshal(v)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(raw))),
			}, nil
		}
		switch r.URL.Path {
		case "/internal/fleet/assignment-roster":
			return jsonResp(map[string]any{
				"assignments": []map[string]any{{"uid": "u1", "state": "serving", "epoch": epoch.Load()}},
			})
		case identity.UserIdentityRoute:
			return jsonResp(map[string]any{
				"identity": map[string]any{
					"gatewayId":   "gw-iso",
					"state":       "claimed",
					"bootMode":    "normal",
					"ownerUid":    "u1",
					"builderSlug": "alice",
					"leaseId":     lease,
					"generation":  gen,
				},
			})
		case "/internal/fleet/agent-anchors/read":
			return jsonResp(fleetbroker.AgentAnchorsResponse{Anchors: []fleetbroker.AgentAnchor{}, ProjectStoreGenerations: map[string]string{"octogee-alice-proj-app1-coach": "replacement"}})
		case "/internal/fleet/agent-anchors/report":
			reportCalls.Add(1)
			report = fleetbroker.ReportAgentAnchorsInput{}
			if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
				t.Fatal(err)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		default:
			t.Fatalf("unexpected broker path: %s", r.URL.Path)
			return nil, nil
		}
	})

	env := map[string]string{
		"OPENCLAW_DIR":                          root,
		"OPENCLAW_STATE_DIR":                    root,
		"GATEWAY_ID":                            "gw-iso",
		"GATEWAY_CLASS":                         "isolated",
		"POD_UID":                               "pod-iso",
		"FLEET_BROKER_URL":                      "http://broker.local",
		"OCTOGEE_API_SA_TOKEN_PATH":             tokenFile,
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": tokenFile,
	}
	lookup := func(k string) string { return env[k] }
	broker := NewProvisionerBroker("gw-iso", "rev-1", lookup, &http.Client{Transport: transport})
	l := NewLifecycleService("gw-iso", "isolated", root, true, "alice", broker, nil, NewRuntimeTracker(), lookup, func(string) {})
	l.ProcessGate = gate
	l.mountAnchorOps = ops

	if err := os.WriteFile(l.OpenClawConfig, []byte(`{"agents":{"entries":{"`+coachID+`":{}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fenced := false
	l.mu.Lock()
	l.desiredUsers["alice"] = DesiredUser{UID: "u1", EnsureAllowed: true}
	l.snapshotsBySlug["alice"] = &BrokerUserSnapshot{
		UID:                   "u1",
		Slug:                  "alice",
		GatewayID:             "gw-iso",
		Status:                "complete",
		RuntimeMutationFenced: &fenced,
	}
	l.mu.Unlock()

	if err := l.reportServingAnchors(context.Background()); err != nil {
		t.Fatalf("first reportServingAnchors failed: %v", err)
	}
	if reportCalls.Load() != 1 || ops.readCount.Load() == 0 || ops.verifyCount.Load() == 0 {
		t.Fatalf("expected initial report and reads: reports=%d reads=%d verifies=%d", reportCalls.Load(), ops.readCount.Load(), ops.verifyCount.Load())
	}

	readsBefore := ops.readCount.Load()
	verifiesBefore := ops.verifyCount.Load()
	if err := l.reportServingAnchors(context.Background()); err != nil {
		t.Fatalf("second reportServingAnchors failed: %v", err)
	}
	if ops.readCount.Load() != readsBefore || ops.verifyCount.Load() != verifiesBefore || reportCalls.Load() != 1 {
		t.Fatalf("expected stat cache hit with 0 anchor reads and 0 reports: reads=%d->%d verifies=%d->%d reports=%d",
			readsBefore, ops.readCount.Load(), verifiesBefore, ops.verifyCount.Load(), reportCalls.Load())
	}

	ops.mu.Lock()
	ops.anchors[coachFile] = runtimerestore.PostgresAnchor{StoreID: "33333333-3333-4333-8333-333333333333", Schema: "alice_coach_v2"}
	ops.mu.Unlock()
	tmpReplacement := coachFile + ".new"
	if err := os.WriteFile(tmpReplacement, []byte("v2-updated"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(tmpReplacement, future, future)
	if err := os.Rename(tmpReplacement, coachFile); err != nil {
		t.Fatal(err)
	}

	if err := l.reportServingAnchors(context.Background()); err != nil {
		t.Fatalf("third reportServingAnchors after anchor replacement failed: %v", err)
	}
	if reportCalls.Load() != 2 {
		t.Fatalf("expected cache invalidation and re-report after file change, reports=%d", reportCalls.Load())
	}

	epoch.Store(6)
	if err := l.reportServingAnchors(context.Background()); err != nil {
		t.Fatalf("fourth reportServingAnchors after epoch bump failed: %v", err)
	}
	if reportCalls.Load() != 3 {
		t.Fatalf("expected cache invalidation and re-report after epoch bump, reports=%d", reportCalls.Load())
	}

	snap := l.snapshotsBySlug["alice"]
	token := "project-token"
	snap.ProjectAgents = []BrokerProjectAgent{{ProjectID: "app1", Enabled: true, Token: &token, StoreGeneration: "first"}}
	project := "octogee-alice-proj-app1-coach"
	path := runtimerestore.AgentStorePath(root, project)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const first = "44444444-4444-4444-8444-444444444444"
	l.birthInit = func(_ context.Context, dir, id string) error {
		staged := filepath.Join(dir, filepath.Base(path))
		ops.anchors[staged] = runtimerestore.PostgresAnchor{StoreID: first, Schema: "app1"}
		return os.WriteFile(staged, []byte("app"), 0600)
	}
	if err := l.stageProjectBirth(t.Context(), path, project, "first", t.Context().Err); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.OpenClawConfig, []byte(`{"agents":{"entries":{"`+coachID+`":{},"`+project+`":{}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	checkBirth := func(store, want string) {
		t.Helper()
		ops.anchors[path] = runtimerestore.PostgresAnchor{StoreID: store, Schema: "app1"}
		epoch.Add(1)
		before := reportCalls.Load()
		if err := l.reportServingAnchors(t.Context()); err != nil || reportCalls.Load() != before+1 {
			t.Fatalf("expected a new report, err=%v", err)
		}
		if !slices.Contains(report.Anchors, fleetbroker.AgentAnchor{AgentID: project, Schema: "app1", StoreID: store}) {
			t.Fatalf("missing expected project in %v", report.Anchors)
		}
		if report.ProjectStoreBirths[store] != want {
			t.Fatalf("Builder report %v want %q", report.ProjectStoreBirths, want)
		}
	}
	ops.anchors[path] = runtimerestore.PostgresAnchor{StoreID: first, Schema: "app1"}
	before := reportCalls.Load()
	l.readBirthAttr = func(int, string, []byte) (int, error) { return 0, syscall.EIO }
	if err := l.reportServingAnchors(t.Context()); !errors.Is(err, syscall.EIO) || reportCalls.Load() != before {
		t.Fatal("transient receipt failure was published")
	}
	l.readBirthAttr = nil
	if err := l.reportServingAnchors(t.Context()); err != nil || reportCalls.Load() != before+1 || report.ProjectStoreBirths[first] != "first" {
		t.Fatal("unchanged store did not retry after EIO")
	}
	checkBirth(first, "first")
	retry := "activation-retry"
	snap.ProjectAgents[0].ActivationID = &retry
	checkBirth(first, "first")
	checkBirth("55555555-5555-4555-8555-555555555555", "")
	snap.ProjectAgents[0].StoreGeneration = "replacement"
	checkBirth(first, "")
	projected, err := l.projectMountSnapshot(t.Context(), snap, true)
	if err != nil || projected.ProjectAgents[0].Active() || !snap.ProjectAgents[0].Active() {
		t.Fatal("stale Builder store admitted or input mutated")
	}
}
