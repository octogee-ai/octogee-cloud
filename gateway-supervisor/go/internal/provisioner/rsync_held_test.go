package provisioner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

type countingVerifyAnchorOps struct {
	runtimerestore.AnchorOps
	mu      sync.Mutex
	anchors map[string]runtimerestore.PostgresAnchor
	queries atomic.Int32
	reads   atomic.Int32
}

func (c *countingVerifyAnchorOps) ReadPostgresAgentAnchor(_ context.Context, file string) (*runtimerestore.PostgresAnchor, error) {
	c.reads.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if a, ok := c.anchors[file]; ok {
		cp := a
		return &cp, nil
	}
	return nil, nil
}

func (c *countingVerifyAnchorOps) QueryPostgresStore(_ context.Context, a runtimerestore.PostgresAnchor, sql string) ([]map[string]any, error) {
	c.queries.Add(1)
	id := "octogee-alice-coach"
	if strings.HasPrefix(a.Schema, "alice_proj_") {
		suffix := strings.TrimPrefix(a.Schema, "alice_proj_")
		id = "octogee-alice-proj-" + suffix + "-coach"
	}
	if strings.Contains(sql, "openclaw_schema_meta") {
		return []map[string]any{{"store_id": a.StoreID, "role": "agent", "agent_id": id, "schema_version": "16", "version": float64(16)}}, nil
	}
	return []map[string]any{{"agent_id": id}}, nil
}

func TestOfflineAttachVerifiesAnchorsO1TimesAcrossMultipleAgents(t *testing.T) {
	realRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(realRoot, "openclaw.json")
	cfgRaw := `{"agents":{"entries":{"` + SafeDefaultAgentID + `":{}}},"cron":{"enabled":false},"channels":{"mattermost":{"enabled":false}}}`

	agentIDs := []string{
		"octogee-alice-coach",
		"octogee-alice-proj-p1-coach",
		"octogee-alice-proj-p2-coach",
		"octogee-alice-proj-p3-coach",
	}
	schemas := []string{"alice_coach", "alice_proj_p1", "alice_proj_p2", "alice_proj_p3"}
	storeIDs := []string{
		"11111111-1111-4111-8111-111111111111",
		"22222222-2222-4222-8222-222222222222",
		"33333333-3333-4333-8333-333333333333",
		"44444444-4444-4444-8444-444444444444",
	}

	ops := &countingVerifyAnchorOps{anchors: map[string]runtimerestore.PostgresAnchor{}}
	var specs []GatewayRetainedAgentSpec
	var anchors []fleetbroker.AgentAnchor
	for i, id := range agentIDs {
		ws := filepath.Join(realRoot, "customers", "alice")
		if i > 0 {
			ws = filepath.Join(ws, "projects", strings.TrimPrefix(schemas[i], "alice_proj_"))
		}
		storeFile := runtimerestore.AgentStorePath(realRoot, id)
		if err := os.MkdirAll(filepath.Dir(storeFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(storeFile, []byte("anchor"), 0o600); err != nil {
			t.Fatal(err)
		}
		ops.anchors[storeFile] = runtimerestore.PostgresAnchor{StoreID: storeIDs[i], Schema: schemas[i]}
		anchors = append(anchors, fleetbroker.AgentAnchor{AgentID: id, StoreID: storeIDs[i], Schema: schemas[i]})
		specs = append(specs, GatewayRetainedAgentSpec{AgentID: id, Workspace: ws, StoreID: storeIDs[i], Schema: schemas[i]})
	}

	entriesMap := map[string]any{}
	accountsMap := map[string]any{}
	secretsMap := map[string]string{}
	bindingsList := []any{}
	for i, spec := range specs {
		if err := os.MkdirAll(spec.Workspace, 0o700); err != nil {
			t.Fatal(err)
		}
		accountID := "alice-coach"
		if i > 0 {
			accountID = "alice-proj-" + strings.TrimPrefix(schemas[i], "alice_proj_")
		}
		ref, err := mmsecrets.SecretRef(accountID)
		if err != nil {
			t.Fatal(err)
		}
		entriesMap[spec.AgentID] = map[string]any{"workspace": spec.Workspace}
		accountsMap[accountID] = map[string]any{"botToken": ref.AsMap()}
		secretsMap[accountID] = "tok-" + accountID
		bindingsList = append(bindingsList, map[string]any{
			"agentId": spec.AgentID,
			"match":   map[string]any{"channel": "mattermost", "accountId": accountID},
		})
	}
	secretsPath := filepath.Join(realRoot, "secrets", "mattermost-accounts.json")
	if err := os.MkdirAll(filepath.Dir(secretsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	secretsRaw, err := json.Marshal(secretsMap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretsPath, secretsRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	srcCfgRaw, err := json.Marshal(map[string]any{
		"agents":   map[string]any{"entries": entriesMap},
		"channels": map[string]any{"mattermost": map[string]any{"accounts": accountsMap}},
		"bindings": bindingsList,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, srcCfgRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "applied-fingerprints.json"), []byte(`{"alice":"fp-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	epoch := int64(4)
	custody := sourcetransferstage.IdentityCustody{
		MigrationID: "mig-1",
		UID:         "u1",
		GatewayID:   "gw-1",
		PodUID:      "pod-1",
		Epoch:       &epoch,
	}
	activation, err := sourcetransferstage.CaptureSharedSource(context.Background(), sourcetransferstage.WorkspacePlan{
		Root:    realRoot,
		Slug:    "alice",
		Agents:  agentIDs,
		Custody: custody,
		Current: func(context.Context) error { return nil },
	}, t.TempDir(), cfgPath)
	if err != nil {
		t.Fatalf("CaptureSharedSource failed: %v", err)
	}
	if err := os.WriteFile(cfgPath, []byte(cfgRaw), 0o600); err != nil {
		t.Fatal(err)
	}

	var added []string
	env := map[string]string{
		"POD_UID":              "pod-1",
		"OPENCLAW_STATE_DIR":   realRoot,
		"OPENCLAW_CONFIG_PATH": cfgPath,
	}
	m := &MigrationHTTPState{
		OpenClawDir:    realRoot,
		ProcessGate:    surgeopenclaw.NewGate(realRoot, nil),
		LookupEnv:      func(k string) string { return env[k] },
		finalCandidate: &finalTransferCandidate{},
	}
	m.finalCandidate.cli = func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "agents" && args[1] == "list" {
			return json.Marshal([]map[string]any{{"id": SafeDefaultAgentID}})
		}
		if len(args) >= 7 && args[0] == "agents" && args[1] == "add" {
			added = append(added, args[2])
			return json.Marshal(map[string]any{
				"agentId":   args[2],
				"workspace": args[4],
				"agentDir":  args[6],
			})
		}
		t.Fatalf("unexpected cli args: %v", args)
		return nil, nil
	}

	d := &sharedDelivery{
		m: m,
		builder: &builderAdmission{
			held: true,
			req:  surgeopenclaw.MigrationRequest{MigrationID: "mig-1", Slug: "alice", TargetPodUID: "pod-1"},
		},
		scope:   transferScope{slug: "alice"},
		specs:   specs,
		ops:     ops,
		version: 16,
		a:       activation,
		claim: transferClaim{
			custody: custody,
			roster:  fleetbroker.AgentAnchorsResponse{Anchors: anchors},
		},
	}

	var statusCalls atomic.Int32
	readStatus := func(context.Context) (surgeopenclaw.GateState, error) {
		statusCalls.Add(1)
		return surgeopenclaw.GateState{
			Version:      1,
			PodUID:       "pod-1",
			Role:         "target",
			Mode:         "held",
			Phase:        "held",
			MigrationID:  "mig-1",
			Slug:         "alice",
			TargetPodUID: "pod-1",
		}, nil
	}

	if err := d.offlineAttachWithStatus(context.Background(), readStatus); err != nil {
		t.Fatalf("offlineAttachWithStatus failed: %v", err)
	}
	if len(added) != len(agentIDs) {
		t.Fatalf("expected %d agents added, got %v", len(agentIDs), added)
	}
	if got := statusCalls.Load(); got != 2 {
		t.Fatalf("expected 2 held status checks (before and after loop), got %d", got)
	}
	if got := ops.reads.Load(); got != int32(2*len(agentIDs)) {
		t.Fatalf("expected 2 anchor verification passes (%d reads), got %d", 2*len(agentIDs), got)
	}
	if got := ops.queries.Load(); got != int32(2*len(agentIDs)) {
		t.Fatalf("expected 2 postgres schema verification passes (%d queries), got %d", 2*len(agentIDs), got)
	}
}
