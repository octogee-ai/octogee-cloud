package runtimerestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

type fakeAnchorOps struct {
	mu      sync.Mutex
	anchors map[string]PostgresAnchor
	sqlite  map[string]bool
	pgRows  map[string][]map[string]any
	pgErr   error
}

func (f *fakeAnchorOps) ReadPostgresAgentAnchor(_ context.Context, file string) (*PostgresAnchor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.anchors[file]; ok {
		cp := a
		return &cp, nil
	}
	raw, err := os.ReadFile(file)
	if err == nil && strings.HasPrefix(string(raw), "ANCHOR:") {
		var a PostgresAnchor
		if json.Unmarshal(raw[len("ANCHOR:"):], &a) == nil {
			return &a, nil
		}
	}
	return nil, nil
}

func (f *fakeAnchorOps) WriteAnchorTempFile(_ context.Context, staged string, anchor PostgresAnchor) error {
	payload, _ := json.Marshal(anchor)
	return os.WriteFile(staged, append([]byte("ANCHOR:"), payload...), 0o600)
}

func (f *fakeAnchorOps) QueryPostgresStore(_ context.Context, anchor PostgresAnchor, sql string) ([]map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pgErr != nil {
		return nil, f.pgErr
	}
	if rows, ok := f.pgRows[anchor.Schema+"|"+sql]; ok {
		return rows, nil
	}
	if strings.Contains(sql, "openclaw_schema_meta") {
		return []map[string]any{{"store_id": anchor.StoreID}}, nil
	}
	if strings.Contains(sql, "schema_meta") {
		return []map[string]any{{"agent_id": "octogee-alice-coach"}}, nil
	}
	return []map[string]any{}, nil
}

func (f *fakeAnchorOps) SQLiteHasJournalTable(_ context.Context, dbPath string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sqlite[dbPath], nil
}

type stubAnchorBroker struct {
	resp fleetbroker.AgentAnchorsResponse
	err  error
}

func (s stubAnchorBroker) ReadAgentAnchors(_ context.Context, _ fleetbroker.ReadAgentAnchorsInput) (fleetbroker.AgentAnchorsResponse, error) {
	return s.resp, s.err
}

func writeTestClaim(t *testing.T, dir, gatewayID, slug string) {
	t.Helper()
	claim, _ := json.Marshal(map[string]any{
		"schemaVersion":    1,
		"gatewayId":        gatewayID,
		"ownerUid":         "uid-" + slug,
		"builderSlug":      slug,
		"leaseId":          nil,
		"generation":       nil,
		"claimedAt":        float64(1700000000000),
		"overlayAppliedAt": nil,
	})
	if err := os.WriteFile(filepath.Join(dir, "builder-claim.json"), claim, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestIsolatedRuntimeStateRestorePolicyAndRecovery(t *testing.T) {
	dir := t.TempDir()
	writeTestClaim(t, dir, "gw-1", "alice")
	ops := &fakeAnchorOps{}

	lookup := func(k string) string {
		switch k {
		case "OPENCLAW_DIR":
			return dir
		case "GATEWAY_CLASS":
			return "isolated"
		case "GATEWAY_ID":
			return "gw-1"
		default:
			return ""
		}
	}

	stateFile := LocalStateStorePath(dir)
	if err := os.MkdirAll(filepath.Dir(stateFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateFile, []byte("sqlite-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := RunIsolatedRuntimeStateRestore(context.Background(), IsolatedRuntimeStateRestoreDeps{
		LookupEnv: lookup,
		Ops:       ops,
	})
	var policyErr *UserStatePolicyError
	if !errors.As(err, &policyErr) {
		t.Fatalf("expected UserStatePolicyError for retained SQLite, got %v", err)
	}
	if err := RunIsolatedRuntimeStateRestore(context.Background(), IsolatedRuntimeStateRestoreDeps{
		LookupEnv:      lookup,
		Ops:            ops,
		DeferMigration: true,
	}); err != nil {
		t.Fatalf("expected deferred migration to succeed cleanly, got %v", err)
	}

	_ = os.Remove(stateFile)
	storeID := "11111111-1111-4111-8111-111111111111"
	schema := "octogee_state_1111111111111111"
	err = RunIsolatedRuntimeStateRestore(context.Background(), IsolatedRuntimeStateRestoreDeps{
		LookupEnv: lookup,
		Ops:       ops,
		Broker: func(string, string) BrokerAnchorReader {
			return stubAnchorBroker{
				resp: fleetbroker.AgentAnchorsResponse{
					State: &fleetbroker.GatewayStateAnchor{StoreID: storeID, Schema: schema},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("expected state anchor recovery to succeed: %v", err)
	}
	gotAnchor, _ := ops.ReadPostgresAgentAnchor(context.Background(), stateFile)
	if gotAnchor == nil || gotAnchor.StoreID != storeID || gotAnchor.Schema != schema {
		t.Fatalf("expected landed state anchor, got %+v", gotAnchor)
	}
}

func TestAgentAnchorRestoreAndPrepareFreshPostgres(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(realRoot, ".openclaw")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestClaim(t, stateDir, "gw-alice", "alice")

	ops := &fakeAnchorOps{}
	lookup := func(k string) string {
		switch k {
		case "OPENCLAW_DIR", "OPENCLAW_STATE_DIR":
			return stateDir
		case "GATEWAY_CLASS":
			return "isolated"
		case "GATEWAY_RUNTIME_KIND":
			return "cluster"
		case "GATEWAY_ID":
			return "gw-alice"
		case "OPENCLAW_AGENT_STORE_DSN":
			return "postgres://u:p@db/app"
		default:
			return ""
		}
	}

	prepared, err := PrepareFreshIsolatedPostgresState(context.Background(), ops, stateDir, lookup, true, true, func(_ context.Context, anchor PostgresAnchor) error {
		return nil
	})
	if err != nil || !prepared {
		t.Fatalf("expected fresh postgres state preparation, prepared=%v err=%v", prepared, err)
	}
	stateAnchor, _ := ReadLocalGatewayStateAnchor(context.Background(), ops, stateDir)
	if stateAnchor == nil {
		t.Fatal("expected prepared state anchor on disk")
	}

	agentAnchorID := "22222222-2222-4222-8222-222222222222"
	auxStoreID := "33333333-3333-4333-8333-333333333333"
	var logs []string
	res, err := RunAgentAnchorRestore(context.Background(), AgentAnchorRestoreInput{
		LookupEnv: lookup,
		Ops:       ops,
		ReadConfig: func() (map[string]any, error) {
			return map[string]any{
				"agents": map[string]any{
					"entries": map[string]any{
						"octogee-alice-coach": map[string]any{},
					},
				},
			}, nil
		},
		Broker: stubAnchorBroker{
			resp: fleetbroker.AgentAnchorsResponse{
				State: &fleetbroker.GatewayStateAnchor{StoreID: stateAnchor.StoreID, Schema: stateAnchor.Schema},
				Auxiliary: []fleetbroker.AuxiliaryAnchor{{
					Family:  "workboard",
					StoreID: auxStoreID,
					Schema:  "octogee_wb_1",
				}},
				Anchors: []fleetbroker.AgentAnchor{
					{AgentID: "octogee-alice-coach", StoreID: agentAnchorID, Schema: "octogee_agent_1"},
					{AgentID: "octogee-alice-proj-retired-coach", StoreID: agentAnchorID, Schema: "octogee_agent_2"},
				},
			},
		},
		PrepareHost: func(context.Context, string, bool) (bool, error) { return false, nil },
		InitializeHost: func(context.Context, string) error {
			return nil
		},
		Log: func(m string) { logs = append(logs, m) },
	})
	if err != nil {
		t.Fatalf("RunAgentAnchorRestore failed: %v", err)
	}
	if res.Skipped || res.State != "preserved" || len(res.Landed) != 1 || res.Landed[0] != "octogee-alice-coach" {
		t.Fatalf("unexpected restore result: %+v logs=%v", res, logs)
	}
	wbPath, _ := AuxiliaryStorePath(stateDir, "workboard")
	wbAnchor, _ := ops.ReadPostgresAgentAnchor(context.Background(), wbPath)
	if wbAnchor == nil || wbAnchor.StoreID != auxStoreID {
		t.Fatalf("expected workboard anchor landed, got %+v", wbAnchor)
	}
	localAgents, err := ReadLocalAgentAnchors(context.Background(), ops, stateDir, []string{"octogee-alice-coach"})
	if err != nil || len(localAgents) != 1 || localAgents[0].StoreID != agentAnchorID {
		t.Fatalf("expected local agent anchor readable, got %+v err=%v", localAgents, err)
	}

	if err := os.Symlink(wbPath, filepath.Join(stateDir, "symlink-anchor")); err != nil {
		t.Fatal(err)
	}
	if err := AssertUserStorePath(stateDir, filepath.Join(stateDir, "symlink-anchor")); err == nil {
		t.Fatal("expected symlink store path rejection")
	}
}

type countingAnchorBroker struct {
	mu    sync.Mutex
	calls int
	resp  fleetbroker.AgentAnchorsResponse
}

func (c *countingAnchorBroker) ReadAgentAnchors(_ context.Context, _ fleetbroker.ReadAgentAnchorsInput) (fleetbroker.AgentAnchorsResponse, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.resp, nil
}

func TestPrebootAnchorCacheDeduplicatesReadAgentAnchors(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(realRoot, ".openclaw")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestClaim(t, stateDir, "gw-alice", "alice")

	cacheFile := filepath.Join(realRoot, "anchors-cache.json")
	lookup := func(k string) string {
		switch k {
		case "OPENCLAW_DIR", "OPENCLAW_STATE_DIR":
			return stateDir
		case "GATEWAY_CLASS":
			return "isolated"
		case "GATEWAY_RUNTIME_KIND":
			return "cluster"
		case "GATEWAY_ID":
			return "gw-alice"
		case PrebootAnchorsCacheEnv:
			return cacheFile
		default:
			return ""
		}
	}

	storeID := "11111111-1111-4111-8111-111111111111"
	agentStoreID := "22222222-2222-4222-8222-222222222222"
	broker := &countingAnchorBroker{
		resp: fleetbroker.AgentAnchorsResponse{
			State: &fleetbroker.GatewayStateAnchor{StoreID: storeID, Schema: "octogee_state_1111111111111111"},
			Anchors: []fleetbroker.AgentAnchor{
				{AgentID: "octogee-alice-coach", StoreID: agentStoreID, Schema: "octogee_agent_1"},
			},
		},
	}
	ops := &fakeAnchorOps{}

	if err := RunIsolatedRuntimeStateRestore(context.Background(), IsolatedRuntimeStateRestoreDeps{
		LookupEnv: lookup,
		Ops:       ops,
		Broker:    func(string, string) BrokerAnchorReader { return broker },
		Log:       func(string) {},
	}); err != nil {
		t.Fatalf("RunIsolatedRuntimeStateRestore failed: %v", err)
	}
	if broker.calls != 1 {
		t.Fatalf("expected 1 ReadAgentAnchors call after runtime state restore, got %d", broker.calls)
	}

	res, err := RunAgentAnchorRestore(context.Background(), AgentAnchorRestoreInput{
		LookupEnv: lookup,
		Ops:       ops,
		Broker:    broker,
		ReadConfig: func() (map[string]any, error) {
			return map[string]any{
				"agents": map[string]any{
					"entries": map[string]any{"octogee-alice-coach": map[string]any{}},
				},
			}, nil
		},
		PrepareHost:    func(context.Context, string, bool) (bool, error) { return false, nil },
		InitializeHost: func(context.Context, string) error { return nil },
		Log:            func(string) {},
	})
	if err != nil {
		t.Fatalf("RunAgentAnchorRestore failed: %v", err)
	}
	if broker.calls != 1 {
		t.Fatalf("expected AgentAnchorRestore to reuse cached anchors (1 total call), got %d", broker.calls)
	}
	if len(res.Landed) != 1 || res.Landed[0] != "octogee-alice-coach" {
		t.Fatalf("unexpected restore result: %+v", res)
	}
	if _, err := os.Stat(cacheFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected cache file to be consumed and removed, err=%v", err)
	}

	writePrebootAnchorsCache(cacheFile, "bob", broker.resp)
	if _, ok := consumePrebootAnchorsCache(cacheFile, "alice"); ok {
		t.Fatal("expected cache for wrong slug to be rejected")
	}
}

func TestRunAgentAnchorRestoreMarksOnlyFreshHomesConverged(t *testing.T) {
	for _, tc := range []struct {
		name          string
		agentRecorded bool
		pending       bool
		wantFlag      bool
	}{
		{name: "brand new home marks converged", wantFlag: true},
		{name: "migrating user omits mark converged", agentRecorded: true},
		{name: "interrupted preparation runs upgrade", pending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if resolved, err := filepath.EvalSymlinks(root); err == nil {
				root = resolved
			}
			stateDir := filepath.Join(root, ".openclaw")
			if err := os.MkdirAll(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			writeTestClaim(t, stateDir, "gw-fresh", "fresh")

			argsFile := filepath.Join(root, "openclaw-args.txt")
			fakeBin := filepath.Join(root, "fake-openclaw")
			script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
store_id=""
ns=""
while [ $# -gt 0 ]; do
  case "$1" in
    --expected-store-id) store_id="$2"; shift 2 ;;
    --expected-namespace) ns="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf '{"ok":true,"status":"prepared","storeId":"%%s","namespace":"%%s","path":"%s"}\n' "$store_id" "$ns"
`, argsFile, LocalStateStorePath(stateDir))
			if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			ops := &fakeAnchorOps{}
			lookup := func(k string) string {
				switch k {
				case "HOME":
					return root
				case "OPENCLAW_DIR", "OPENCLAW_STATE_DIR":
					return stateDir
				case "OPENCLAW_BIN":
					return fakeBin
				case "GATEWAY_CLASS":
					return "isolated"
				case "GATEWAY_RUNTIME_KIND":
					return "cluster"
				case "GATEWAY_ID":
					return "gw-fresh"
				case "OPENCLAW_AGENT_STORE_DSN":
					return "postgres://u:p@db/app"
				default:
					return ""
				}
			}

			if tc.pending {
				if err := publishPreparationReceipt(filepath.Join(stateDir, ".native-postgres-prepare"), expectedPostgresAnchor(newUUIDv4())); err != nil {
					t.Fatal(err)
				}
			}
			recorded := fleetbroker.AgentAnchorsResponse{}
			if tc.agentRecorded {
				recorded.Anchors = []fleetbroker.AgentAnchor{{AgentID: "octogee-fresh-retired", StoreID: "22222222-2222-4222-8222-222222222222", Schema: "octogee_agent_1"}}
			}
			result, err := RunAgentAnchorRestore(t.Context(), AgentAnchorRestoreInput{
				LookupEnv: lookup, Ops: ops, PreloadedAnchors: &recorded,
				ReadConfig: func() (map[string]any, error) { return map[string]any{}, nil },
			})
			if err != nil || result.Skipped {
				t.Fatalf("restore skipped=%t err=%v", result.Skipped, err)
			}
			rawArgs, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read recorded args: %v", err)
			}
			hasFlag := strings.Contains(string(rawArgs), "--mark-converged")
			if hasFlag != tc.wantFlag {
				t.Fatalf("got --mark-converged=%v want=%v (args=%q)", hasFlag, tc.wantFlag, string(rawArgs))
			}
		})
	}
}
