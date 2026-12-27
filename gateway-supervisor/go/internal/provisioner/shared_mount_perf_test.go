package provisioner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"golang.org/x/sys/unix"
)

type countingSharedMountOps struct {
	mu      sync.Mutex
	anchors map[string]runtimerestore.PostgresAnchor
	reads   atomic.Int32
	writes  atomic.Int32
	queries atomic.Int32
}

func (c *countingSharedMountOps) ReadPostgresAgentAnchor(_ context.Context, file string) (*runtimerestore.PostgresAnchor, error) {
	c.reads.Add(1)
	if _, err := os.Stat(file); err != nil {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if a, ok := c.anchors[file]; ok {
		cp := a
		return &cp, nil
	}
	return nil, nil
}

func (c *countingSharedMountOps) WriteAnchorTempFile(_ context.Context, staged string, anchor runtimerestore.PostgresAnchor) error {
	c.writes.Add(1)
	raw, _ := json.Marshal(anchor)
	return os.WriteFile(staged, raw, 0o600)
}

func (c *countingSharedMountOps) QueryPostgresStore(_ context.Context, anchor runtimerestore.PostgresAnchor, sql string) ([]map[string]any, error) {
	c.queries.Add(1)
	if strings.Contains(sql, "pg_namespace") {
		return []map[string]any{{"inventory": strings.Repeat("opaque-namespace-hash,", 50000)}}, nil
	}
	id := "octogee-alice-coach"
	if strings.HasPrefix(anchor.Schema, "alice_proj_") {
		id = "octogee-alice-proj-" + strings.TrimPrefix(anchor.Schema, "alice_proj_") + "-coach"
	}
	if strings.Contains(sql, "openclaw_schema_meta") {
		return []map[string]any{{"store_id": anchor.StoreID}}, nil
	}
	return []map[string]any{{"agent_id": id}}, nil
}

func (c *countingSharedMountOps) SQLiteHasJournalTable(context.Context, string) (bool, error) {
	return true, nil
}

type multiAgentMountRPC struct {
	GatewayRPCClient
	root string
	cfg  map[string]any
}

func (r *multiAgentMountRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	if r.cfg == nil {
		r.cfg = map[string]any{"agents": map[string]any{"entries": map[string]any{}}}
	}
	return ConfigGetResult{Hash: "h1", Config: r.cfg, AppliedConfigHash: "r1", ConfigRevisionHash: "r1"}, nil
}

func (r *multiAgentMountRPC) AgentsCreate(_ context.Context, params map[string]any) (string, error) {
	id, _ := params["name"].(string)
	path := runtimerestore.AgentStorePath(r.root, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err := os.WriteFile(path, []byte("created"), 0o600); err != nil {
			return "", err
		}
	}
	if r.cfg == nil {
		r.cfg = map[string]any{"agents": map[string]any{"entries": map[string]any{}}}
	}
	entries := asMap(asMap(r.cfg["agents"])["entries"])
	entries[id] = params
	return id, nil
}

func TestRegisterSharedAgentsAvoidsRedundantAnchorReadsAndVerifications(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(root, "token")
	if err := os.WriteFile(tokenFile, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}

	existingID := "octogee-alice-coach"
	landedID := "octogee-alice-proj-p1-coach"
	createdID := "octogee-alice-proj-p2-coach"
	ids := []string{existingID, landedID, createdID}

	existingAnchor := fleetbroker.AgentAnchor{AgentID: existingID, StoreID: "11111111-1111-4111-8111-111111111111", Schema: "alice_coach"}
	landedAnchor := fleetbroker.AgentAnchor{AgentID: landedID, StoreID: "22222222-2222-4222-8222-222222222222", Schema: "alice_proj_p1"}
	createdAnchor := fleetbroker.AgentAnchor{AgentID: createdID, StoreID: "33333333-3333-4333-8333-333333333333", Schema: "alice_proj_p2"}

	ops := &countingSharedMountOps{
		anchors: map[string]runtimerestore.PostgresAnchor{
			runtimerestore.AgentStorePath(root, existingID): {StoreID: existingAnchor.StoreID, Schema: existingAnchor.Schema},
			runtimerestore.AgentStorePath(root, landedID):   {StoreID: landedAnchor.StoreID, Schema: landedAnchor.Schema},
			runtimerestore.AgentStorePath(root, createdID):  {StoreID: createdAnchor.StoreID, Schema: createdAnchor.Schema},
		},
	}

	existingPath := runtimerestore.AgentStorePath(root, existingID)
	if err := os.MkdirAll(filepath.Dir(existingPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existingPath, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}

	var reported bool
	generations := map[string]string{landedID: "landed", createdID: "fresh"}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/internal/fleet/agent-anchors/read":
			body, _ := json.Marshal(map[string]any{
				"anchors":                 []fleetbroker.AgentAnchor{existingAnchor, landedAnchor},
				"projectStoreGenerations": generations,
				"assignment":              map[string]any{"uid": "u1", "state": "serving", "epoch": 4},
			})
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
		case "/internal/fleet/agent-anchors/report":
			reported = true
			var report fleetbroker.ReportAgentAnchorsInput
			if err := json.NewDecoder(r.Body).Decode(&report); err != nil || len(report.ProjectStoreBirths) != 1 || report.ProjectStoreBirths[createdAnchor.StoreID] != "fresh" {
				t.Fatalf("expected proof only for newly created store, got %v (%v)", report.ProjectStoreBirths, err)
			}
			return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		default:
			t.Fatalf("unexpected broker path %s", r.URL.Path)
			return nil, nil
		}
	})

	env := map[string]string{
		"OPENCLAW_DIR":                          root,
		"OPENCLAW_STATE_DIR":                    root,
		"GATEWAY_ID":                            "gw",
		"GATEWAY_CLASS":                         "shared",
		"FLEET_BROKER_URL":                      "http://broker.local",
		"OCTOGEE_API_SA_TOKEN_PATH":             tokenFile,
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": tokenFile,
	}
	lookup := func(k string) string { return env[k] }
	httpClient := &http.Client{Transport: transport}
	broker := NewProvisionerBroker("gw", "rev-1", lookup, httpClient)
	rpc := &multiAgentMountRPC{root: root}
	l := NewLifecycleService("gw", "shared", root, false, "", broker, rpc, NewRuntimeTracker(), lookup, func(string) {})
	l.mountAnchorOps = ops
	l.birthInit = func(ctx context.Context, dir, id string) error {
		if id != createdID {
			t.Fatal("initialized a registered store")
		}
		path := filepath.Join(dir, "openclaw-agent.sqlite")
		anchor := ops.anchors[runtimerestore.AgentStorePath(root, id)]
		ops.anchors[path] = anchor
		return ops.WriteAnchorTempFile(ctx, path, anchor)
	}
	if err := os.WriteFile(l.OpenClawConfig, []byte(`{"database":{"families":{"agent":{"engine":"postgres"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	entries := []map[string]any{
		{"id": existingID, "workspace": filepath.Join(root, "customers", "alice")},
		{"id": landedID, "workspace": filepath.Join(root, "customers", "alice", "projects", "p1")},
		{"id": createdID, "workspace": filepath.Join(root, "customers", "alice", "projects", "p2")},
	}
	token := "project-token"
	snap := &BrokerUserSnapshot{UID: "u1", Slug: "alice", ProjectAgents: []BrokerProjectAgent{
		{ProjectID: "p1", Enabled: true, Token: &token, StoreGeneration: "landed"},
		{ProjectID: "p2", Enabled: true, Token: &token, StoreGeneration: "fresh"},
	}}

	initialize := l.birthInit
	l.birthInit = func(context.Context, string, string) error { return context.DeadlineExceeded }
	t.Run("bootstrap-failure", func(t *testing.T) {
		partial, err := l.projectMountSnapshot(t.Context(), snap, true)
		if err != nil || !partial.ProjectAgents[0].Active() || partial.ProjectAgents[1].Active() || !snap.ProjectAgents[1].Active() {
			t.Fatalf("local bootstrap failure affected healthy project or mutated snapshot: %v", err)
		}
	})
	l.birthInit = initialize
	admitted, err := l.projectMountSnapshot(t.Context(), snap, true)
	if err != nil || !admitted.ProjectAgents[1].Active() {
		t.Fatal("fresh project unavailable")
	}
	if err := l.registerSharedAgents(context.Background(), admitted, entries, ids, nil); err != nil {
		t.Fatalf("registerSharedAgents failed: %v", err)
	}
	if !reported {
		t.Fatal("expected ReportAgentAnchors to be called")
	}
	if got := ops.queries.Load(); got != 8 {
		t.Fatalf("expected 2 staged and 6 normal verification queries, got %d", got)
	}
	if got := ops.reads.Load(); got != 11 {
		t.Fatalf("expected 6 ordinary local reads, one staged read, three mount identity checks and one pre-registration identity check, got %d", got)
	}

	createdPath := runtimerestore.AgentStorePath(root, createdID)
	var valid [32]byte
	if n, err := unix.Getxattr(createdPath, birthAttr, valid[:]); err != nil || n != len(valid) {
		t.Fatal("missing fresh receipt", err)
	}
	if err := unix.Setxattr(createdPath, birthAttr, []byte(strings.Repeat("x", 33)), 0); err != nil {
		t.Fatal(err)
	}
	malformed, err := l.projectMountSnapshot(t.Context(), snap, true)
	if err != nil || !malformed.ProjectAgents[0].Active() || malformed.ProjectAgents[1].Active() {
		t.Fatal("oversized receipt affected other projects")
	}
	if err := unix.Setxattr(createdPath, birthAttr, valid[:], 0); err != nil {
		t.Fatal(err)
	}
	restored, err := l.projectMountSnapshot(t.Context(), snap, true)
	if err != nil || !restored.ProjectAgents[1].Active() {
		t.Fatal("valid receipt did not restore admission", err)
	}
	generations[createdID] = "replacement"
	snap.ProjectAgents[1].StoreGeneration = "replacement"
	projected, err := l.projectMountSnapshot(t.Context(), snap, true)
	if err != nil || !projected.ProjectAgents[0].Active() || projected.ProjectAgents[1].Active() || !snap.ProjectAgents[1].Active() {
		t.Fatal("Shared mount did not isolate stale project")
	}
	entries = BuildProjectAgentEntries(snap.Slug, root, l.AgentsDir, projected.ProjectAgents, "model", false, lookup)
	if len(entries) != 1 || entries[0]["id"] != landedID {
		t.Fatal("stale project reached the Shared roster")
	}

	// An older snapshot can no longer use the recorded project with stale credentials.
	generations[landedID] = "after-removal"
	for _, generation := range []string{"landed", ""} {
		snap.ProjectAgents[0].StoreGeneration = generation
		if _, err := l.projectMountSnapshot(t.Context(), snap, true); err == nil {
			t.Fatal("stale generation reached a registered store")
		}
	}
}
