package provisioner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

type quarantineTestRPC struct {
	GatewayRPCClient
	entries map[string]any
}

func (r *quarantineTestRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{
		Config:             map[string]any{"agents": map[string]any{"entries": r.entries}},
		Hash:               "h1",
		ConfigRevisionHash: "r1",
		AppliedConfigHash:  "r1",
	}, nil
}

func TestHandleQuarantineOrphanedAgents(t *testing.T) {
	const (
		gwID     = "alice-m-89a8471b"
		podUID   = "octogee-gateway-alice-m-89a8471b-vm-42"
		slug     = "alice"
		ownerUID = "uid-alice"
		opID     = "op-quarantine-1"
		orphaned = "octogee-alice-coach"
		genOnly  = "octogee-alice-proj-clean-coach"
	)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	customersDir := filepath.Join(root, "customers", slug, "projects", "app")
	gitMetaDir := filepath.Join(root, "git-metadata", slug, "app.git")
	orphanedAgentDir := filepath.Join(root, "agents", orphaned, "agent")
	orphanedSessionsDir := filepath.Join(root, "agents", orphaned, "sessions")
	orphanedCodexDir := filepath.Join(orphanedAgentDir, "codex-home")
	genOnlyAgentDir := filepath.Join(root, "agents", genOnly, "agent")
	genOnlySessionsDir := filepath.Join(root, "agents", genOnly, "sessions")
	genOnlyCodexDir := filepath.Join(genOnlyAgentDir, "codex-home")
	for _, d := range []string{customersDir, gitMetaDir, orphanedSessionsDir, orphanedCodexDir, genOnlySessionsDir, genOnlyCodexDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	customerSentinel := filepath.Join(customersDir, "README.md")
	gitSentinel := filepath.Join(gitMetaDir, "HEAD")
	if err := os.WriteFile(customerSentinel, []byte("keep-customer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitSentinel, []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Orphaned detached dir: non-empty sessions/ + codex-home/, zero openclaw-agent.sqlite, zero .octogee-prelaunch-anchors.
	if err := os.WriteFile(filepath.Join(orphanedAgentDir, "models.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanedSessionsDir, "history.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanedCodexDir, "installation_id"), []byte("codex"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Generated-only dir with empty sessions/ and empty codex-home/: must NOT be quarantined.
	if err := os.WriteFile(filepath.Join(genOnlyAgentDir, "models.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	var rosterEmpty atomic.Bool
	rosterEmpty.Store(true)
	var sawNativeBoot atomic.Bool
	var identityState atomic.Value
	identityState.Store("claimed")
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/internal/fleet/assignment-roster":
			rows := []map[string]any{}
			if !rosterEmpty.Load() {
				rows = append(rows, map[string]any{"uid": ownerUID, "state": "serving", "epoch": 1})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"assignments": rows})
		case identity.UserIdentityRoute:
			var reqBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			if reqBody["nativeBoot"] == true {
				sawNativeBoot.Store(true)
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "nativeBoot refused on failed lease"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"identity": map[string]any{
					"gatewayId":   gwID,
					"state":       identityState.Load(),
					"bootMode":    "normal",
					"ownerUid":    ownerUID,
					"builderSlug": slug,
					"leaseId":     "lease-1",
					"generation":  1,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(broker.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("fixture-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	lookup := func(k string) string {
		switch k {
		case "POD_UID":
			return podUID
		case "FLEET_BROKER_URL":
			return broker.URL
		case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
			return tokenFile
		default:
			return ""
		}
	}
	brokerClient := fleetbroker.NewClient(gwID, "rev-1", fleetbroker.ClientOptions{LookupEnv: lookup})
	rpc := &quarantineTestRPC{entries: map[string]any{SafeDefaultAgentID: map[string]any{}}}
	gate := surgeopenclaw.NewGate(root, nil)
	if _, err := gate.Ensure(podUID, false); err != nil {
		t.Fatal(err)
	}
	rt := NewRuntimeTracker()
	mig := &MigrationHTTPState{
		GatewayID:   gwID,
		PublicKey:   pubB64,
		OpenClawDir: root,
		LookupEnv:   lookup,
		Runtime:     rt,
		RPC:         rpc,
		ProcessGate: gate,
		Lifecycle: &LifecycleService{
			Isolated:    true,
			BuilderSlug: slug,
			Broker:      &ProvisionerBroker{Base: brokerClient},
		},
		finalCandidate: &finalTransferCandidate{},
	}
	handler := NewHTTPHandler(ServerOptions{
		GatewayID:   gwID,
		PublicKey:   pubB64,
		OpenClawDir: root,
		LookupEnv:   lookup,
		Runtime:     rt,
		Migration:   mig,
	})

	callWithJobID := func(body map[string]any, jobID string) (int, map[string]any) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		path := "/quarantine-orphaned-agents/" + gwID
		sig := SignFleetHTTPRequest(priv, FleetHTTPRequest{
			Method:  http.MethodPost,
			Path:    path,
			JobID:   jobID,
			RawBody: string(raw),
		}, time.Now().UnixMilli())
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(SignatureHeader, sig)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	call := func(body map[string]any) (int, map[string]any) {
		t.Helper()
		migID, _ := body["migrationId"].(string)
		return callWithJobID(body, GatewayScopedJobID(migID, gwID))
	}

	baseReq := func(dryRun bool, op string) map[string]any {
		return map[string]any{
			"migrationId":  "mig-quarantine-" + op,
			"operationId":  op,
			"slug":         slug,
			"ownerUid":     ownerUID,
			"targetPodUid": podUID,
			"dryRun":       dryRun,
		}
	}

	// Rejects unscoped Ed25519 signature and mismatched migrationId.
	if code, _ := callWithJobID(baseReq(true, opID), "mig-quarantine-"+opID); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unscoped signature, got %d", code)
	}
	badMig := baseReq(true, opID)
	badMig["migrationId"] = "mig-other"
	if code, _ := call(badMig); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mismatched migrationId, got %d", code)
	}
	// Rejects broker identity whose state is not "claimed".
	identityState.Store("unclaimed")
	if code, out := call(baseReq(true, opID)); code != http.StatusConflict || out["error"] != "broker builder identity mismatch" {
		t.Fatalf("expected 409 for non-claimed builder identity, got %d %v", code, out)
	}
	identityState.Store("claimed")

	// Refusal checks (all before mutation):
	t.Run("refuses when prelaunch anchors dir or symlink exists", func(t *testing.T) {
		anchors := filepath.Join(root, ".octogee-prelaunch-anchors")
		if err := os.Mkdir(anchors, 0o700); err != nil {
			t.Fatal(err)
		}
		if code, out := call(baseReq(false, "op-refuse-dir")); code != http.StatusConflict || out["reason"] != "held-anchors-present" {
			t.Fatalf("expected 409 held-anchors-present for dir, got %d %v", code, out)
		}
		if err := os.Remove(anchors); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(customersDir, anchors); err != nil {
			t.Fatal(err)
		}
		if code, out := call(baseReq(false, "op-refuse-sym")); code != http.StatusConflict || out["reason"] != "held-anchors-present" {
			t.Fatalf("expected 409 held-anchors-present for symlink, got %d %v", code, out)
		}
		if err := os.Remove(anchors); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("refuses when openclaw-agent.sqlite exists", func(t *testing.T) {
		dbPath := filepath.Join(orphanedAgentDir, "openclaw-agent.sqlite")
		if err := os.WriteFile(dbPath, []byte("sqlite"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, out := call(baseReq(false, "op-refuse-db")); code != http.StatusConflict || out["reason"] != "stores" {
			t.Fatalf("expected 409 stores with openclaw-agent.sqlite present, got %d %v", code, out)
		}
		if err := os.Remove(dbPath); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("refuses when target is mounted or roster non-empty or live agent in unheld openclaw", func(t *testing.T) {
		rt.MarkMounted(slug)
		if code, out := call(baseReq(false, "op-refuse-mounted")); code != http.StatusConflict || out["error"] != "target is not untouched" {
			t.Fatalf("expected 409 target is not untouched when mounted, got %d %v", code, out)
		}
		rt.UnmarkMounted(slug)

		rosterEmpty.Store(false)
		if code, out := call(baseReq(false, "op-refuse-roster")); code != http.StatusConflict || out["error"] != "broker assignment roster is not empty" {
			t.Fatalf("expected 409 broker assignment roster is not empty, got %d %v", code, out)
		}
		rosterEmpty.Store(true)

		// Unhold gate and put live owner agent in OpenClaw config.
		if _, err := gate.Ensure(podUID, true); err != nil {
			t.Fatal(err)
		}
		rpc.entries[orphaned] = map[string]any{}
		if code, out := call(baseReq(false, "op-refuse-live")); code != http.StatusConflict || out["error"] != "openclaw still has live owner agents" {
			t.Fatalf("expected 409 openclaw still has live owner agents, got %d %v", code, out)
		}
		delete(rpc.entries, orphaned)
		if _, err := gate.Ensure(podUID, false); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("refuses on active publication markers or unexpected file or symlink", func(t *testing.T) {
		pubDir := filepath.Join(root, publicationRoot, slug)
		if err := os.MkdirAll(pubDir, 0o700); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(pubDir, "incoming.json")
		if err := os.WriteFile(marker, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, out := call(baseReq(false, "op-refuse-incoming")); code != http.StatusConflict || out["error"] != "active migration publication marker present" {
			t.Fatalf("expected 409 active migration publication marker present, got %d %v", code, out)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}

		stray := filepath.Join(orphanedAgentDir, "notes.txt")
		if err := os.WriteFile(stray, []byte("stray"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, out := call(baseReq(false, "op-refuse-stray")); code != http.StatusConflict || out["reason"] != "detached-file" {
			t.Fatalf("expected 409 detached-file, got %d %v", code, out)
		}
		if err := os.Remove(stray); err != nil {
			t.Fatal(err)
		}

		link := filepath.Join(orphanedSessionsDir, "link")
		if err := os.Symlink(customerSentinel, link); err != nil {
			t.Fatal(err)
		}
		if code, out := call(baseReq(false, "op-refuse-link")); code != http.StatusConflict || out["reason"] != "source-tree" {
			t.Fatalf("expected 409 source-tree on symlink, got %d %v", code, out)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	})

	// Dry-run returns only the orphaned detached agent (skips generated-only agent with empty sessions/codex-home).
	code, out := call(baseReq(true, opID))
	if code != http.StatusOK || out["dryRun"] != true {
		t.Fatalf("dry-run failed: %d %v", code, out)
	}
	would, _ := out["wouldQuarantine"].([]any)
	if len(would) != 1 || would[0] != orphaned {
		t.Fatalf("expected wouldQuarantine=[%s], got %v", orphaned, out["wouldQuarantine"])
	}
	if _, err := os.Stat(filepath.Join(root, "agents", orphaned)); err != nil {
		t.Fatalf("dry-run mutated disk: %v", err)
	}

	// Apply moves only the orphaned detached agent; customers/, git-metadata/, and generated-only agent stay intact.
	code, out = call(baseReq(false, opID))
	if code != http.StatusOK {
		t.Fatalf("apply failed: %d %v", code, out)
	}
	quarantined, _ := out["quarantined"].([]any)
	if len(quarantined) != 1 || quarantined[0] != orphaned {
		t.Fatalf("expected quarantined=[%s], got %v", orphaned, out["quarantined"])
	}
	if _, err := os.Lstat(filepath.Join(root, "agents", orphaned)); !os.IsNotExist(err) {
		t.Fatalf("expected orphaned agent moved out of agents/, lstat err = %v", err)
	}
	dest := filepath.Join(root, publicationRoot, slug, "quarantined-orphaned-agents-"+opID, orphaned, "sessions", "history.jsonl")
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("expected quarantined history preserved at %s: %v", dest, err)
	}
	for _, intact := range []string{customerSentinel, gitSentinel, filepath.Join(genOnlyAgentDir, "models.json")} {
		if _, err := os.Stat(intact); err != nil {
			t.Fatalf("expected %s intact, err = %v", intact, err)
		}
	}

	// Subsequent VerifyRetainedAgent for the remaining generated-only agent succeeds cleanly
	// (while the quarantined orphaned dir is no longer present under agents/).
	plan, _, _ := anchorTransferFixture(t)
	freshLanding, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	incomingGenOnly := runtimerestore.AgentStorePath(freshLanding, genOnly)
	if err := os.MkdirAll(filepath.Dir(incomingGenOnly), 0o700); err != nil {
		t.Fatal(err)
	}
	plan.Anchors = []fleetbroker.AgentAnchor{{AgentID: genOnly, StoreID: plan.Anchors[0].StoreID, Schema: plan.Anchors[0].Schema}}
	if err := plan.Ops.WriteAnchorTempFile(t.Context(), incomingGenOnly, runtimerestore.PostgresAnchor{StoreID: plan.Anchors[0].StoreID, Schema: plan.Anchors[0].Schema}); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, freshLanding, genOnly); err != nil {
		t.Fatalf("VerifyRetainedAgent for generated-only agent after quarantine failed: %v", err)
	}

	// Idempotent repeat apply returns empty list cleanly.
	code, out = call(baseReq(false, "op-quarantine-2"))
	if code != http.StatusOK {
		t.Fatalf("repeat apply failed: %d %v", code, out)
	}
	if q, _ := out["quarantined"].([]any); len(q) != 0 {
		t.Fatalf("expected empty quarantined slice on repeat apply, got %v", out["quarantined"])
	}
	if sawNativeBoot.Load() {
		t.Fatal("quarantine-orphaned-agents must not pass NativeBoot: true to BuilderIdentity")
	}
}
