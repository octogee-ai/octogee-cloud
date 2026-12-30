package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/projectstorage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

func TestRetainedBuilderPreCopy(t *testing.T) {
	testRetainedBuilderPreCopy(t, false, false, false, 0)
}
func TestRetainedBuilderAgent(t *testing.T) {
	testRetainedBuilderPreCopy(t, true, false, false, 0)
}
func TestRetainedBuilderAgentHeld(t *testing.T) {
	testRetainedBuilderPreCopy(t, true, true, false, 0)
}
func TestRetainedBuilderAgentSuperseded(t *testing.T) {
	testRetainedBuilderPreCopy(t, true, true, true, 0)
}

func TestRetainedOperatorRebind(t *testing.T) {
	testRetainedBuilderPreCopy(t, true, true, false, 1)
}

func TestRetainedOperatorReactivation(t *testing.T) {
	testRetainedBuilderPreCopy(t, true, true, false, 2)
}

func TestRetainedBuilderGeneratedOnly(t *testing.T) {
	plan, landing, _ := anchorTransferFixture(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := plan.Anchors[0].AgentID
	dir := filepath.Dir(runtimerestore.AgentStorePath(root, id))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"models.json", ".platform-openrouter-managed"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, root, id); err == nil {
		t.Fatal("accepted generated files without incoming identity")
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err != nil {
		t.Fatalf("generated files should not need an archive: %v", err)
	}
	// Prelaunch can leave an empty sessions directory next to the generated
	// catalog. Historical identities do not belong to that empty directory.
	sessions := filepath.Join(filepath.Dir(dir), "sessions")
	if err := os.Mkdir(sessions, 0700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(root, ".octogee-prelaunch-anchors", "held-abc123", id+".sqlite")
	if err := os.MkdirAll(filepath.Dir(stale), 0700); err != nil {
		t.Fatal(err)
	}
	if err := plan.Ops.WriteAnchorTempFile(t.Context(), stale, runtimerestore.PostgresAnchor{StoreID: plan.Anchors[0].StoreID, Schema: "different"}); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err != nil {
		t.Fatalf("empty sessions directory required a historical identity: %v", err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, root, id); err == nil {
		t.Fatal("empty sessions directory replaced the incoming identity")
	}
	history := filepath.Join(sessions, "history.jsonl")
	if err := os.WriteFile(history, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err != nil {
		t.Fatalf("rejected session entries of a superseded identity: %v", err)
	}
	if err := os.Remove(history); err != nil {
		t.Fatal(err)
	}
	// Verify distinct failure reasons for .octogee-prelaunch-anchors states
	// when a detached agent requires a held anchor.
	anchorsRoot := filepath.Join(root, ".octogee-prelaunch-anchors")
	if err := os.RemoveAll(anchorsRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(history, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if reason, err := plan.VerifyRetainedAgentReason(t.Context(), root, landing, id); err == nil || reason != "held-dir-missing" {
		t.Fatalf("expected held-dir-missing when .octogee-prelaunch-anchors absent, got reason=%q err=%v", reason, err)
	}
	if err := os.Mkdir(anchorsRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if reason, err := plan.VerifyRetainedAgentReason(t.Context(), root, landing, id); err == nil || reason != "held-missing" {
		t.Fatalf("expected held-missing when .octogee-prelaunch-anchors empty, got reason=%q err=%v", reason, err)
	}
	if err := os.Remove(anchorsRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(anchorsRoot, []byte("not-a-dir"), 0600); err != nil {
		t.Fatal(err)
	}
	if reason, err := plan.VerifyRetainedAgentReason(t.Context(), root, landing, id); err == nil || reason != "held-dir" {
		t.Fatalf("expected held-dir when .octogee-prelaunch-anchors is regular file, got reason=%q err=%v", reason, err)
	}
	if err := os.Remove(anchorsRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(history); err != nil {
		t.Fatal(err)
	}
	// An empty codex-home directory mirrors an empty sessions directory:
	// it must not require a historical held anchor until it holds children.
	codexHome := filepath.Join(dir, "codex-home")
	if err := os.Mkdir(codexHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err != nil {
		t.Fatalf("empty codex-home directory required a historical identity: %v", err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, root, id); err == nil {
		t.Fatal("empty codex-home directory replaced the incoming identity")
	}
	codexFile := filepath.Join(codexHome, "installation_id")
	if err := os.WriteFile(codexFile, []byte("codex"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err == nil {
		t.Fatal("accepted non-empty codex-home with conflicting identity")
	}
	if err := os.Remove(codexFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(codexHome); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("local history"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err == nil {
		t.Fatal("accepted unknown agent files without a held anchor")
	}
}

func TestRetainedBuilderUnrecognizedAgentFiles(t *testing.T) {
	for name, kind := range map[string]string{
		"openclaw-agent.sqlite.private-name.lock": "store",
		"auth-private-name.json":                  "auth",
		"models.json.private-name":                "models",
		"private-name.txt":                        "other",
		"../private-name.txt":                     "other",
	} {
		t.Run(name, func(t *testing.T) {
			check := retainedCheck(t)
			plan, landing, _ := anchorTransferFixture(t)
			root, err := filepath.EvalSymlinks(t.TempDir())
			check(err)
			anchor := plan.Anchors[0]
			file := filepath.Join(filepath.Dir(runtimerestore.AgentStorePath(root, anchor.AgentID)), name)
			check(os.MkdirAll(filepath.Dir(runtimerestore.AgentStorePath(root, anchor.AgentID)), 0700))
			check(os.WriteFile(file, []byte("private content"), 0600))
			held := filepath.Join(root, ".octogee-prelaunch-anchors", "held-abc123", anchor.AgentID+".sqlite")
			check(os.MkdirAll(filepath.Dir(held), 0700))
			var logs []string
			m := &MigrationHTTPState{finalCandidate: &finalTransferCandidate{ops: plan.Ops}, Log: func(line string) { logs = append(logs, line) }}
			tx := &publication{root: root, prelaunch: true}
			tx.Slug, tx.Retained, tx.current = plan.Slug, &retainedCheckout{}, plan.Current
			claim := transferClaim{}
			claim.roster.Anchors = plan.Anchors
			verify := func() error {
				logs = nil
				_, err := m.retainedAgentDigest(t.Context(), tx, claim, filepath.Join("agents", anchor.AgentID), landing)
				return err
			}
			refuse := func(reason string) {
				t.Helper()
				err := verify()
				want := []string{"[native-sync] publish-agent-retained-unrecognized-" + kind + " failed", "[native-sync] publish-agent-retained-" + reason + " failed"}
				if err == nil || !slices.Equal(logs, want) {
					t.Fatalf("got %v with logs %q, want %q", err, logs, want)
				}
			}
			refuse("held-missing")
			check(plan.Ops.WriteAnchorTempFile(t.Context(), held, runtimerestore.PostgresAnchor{StoreID: anchor.StoreID, Schema: "different"}))
			if err := verify(); err != nil || !slices.Equal(logs, []string{"[native-sync] publish-agent-retained-superseded accepted"}) {
				t.Fatalf("refused files of a superseded identity: %v %q", err, logs)
			}
			check(os.Remove(held))
			check(plan.Ops.WriteAnchorTempFile(t.Context(), held, runtimerestore.PostgresAnchor{StoreID: anchor.StoreID, Schema: anchor.Schema}))
			if err := verify(); err != nil || len(logs) != 0 {
				t.Fatalf("refused a file next to a matching held identity: %v %q", err, logs)
			}
			tx.Retained.First = firstBuilderHome{LeaseID: "first"}
			refuse("detached-file")
			tx.Retained.First = firstBuilderHome{}
			unknown := filepath.Join(filepath.Dir(file), "unknown")
			check(os.Mkdir(unknown, 0700))
			if err := verify(); err == nil {
				t.Fatal("accepted an unrecognized directory")
			}
			check(os.Remove(unknown))
			check(os.Link(file, filepath.Join(root, "second-link")))
			if err := verify(); err == nil {
				t.Fatal("accepted a hard-linked file")
			}
		})
	}
}

func TestRetainedBuilderDetachedCodexHome(t *testing.T) {
	plan, landing, _ := anchorTransferFixture(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := plan.Anchors[0].AgentID
	agentDir := filepath.Dir(runtimerestore.AgentStorePath(root, id))
	codexHome := filepath.Join(agentDir, "codex-home")
	for _, dir := range []string{
		filepath.Join(codexHome, "tmp"),
		filepath.Join(codexHome, "skills"),
		filepath.Join(filepath.Dir(agentDir), "sessions"),
	} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		filepath.Join(agentDir, "models.json"),
		filepath.Join(codexHome, "state_5.sqlite"),
		filepath.Join(codexHome, "state_5.sqlite-wal"),
		filepath.Join(codexHome, "state_5.sqlite-shm"),
		filepath.Join(codexHome, ".sqlite-maintenance.lock"),
		filepath.Join(codexHome, "installation_id"),
	} {
		if err := os.WriteFile(rel, []byte("codex"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Without a matching held anchor, codex-home state must be rejected.
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err == nil {
		t.Fatal("accepted codex-home without a held anchor")
	}
	held := filepath.Join(root, ".octogee-prelaunch-anchors", "held-abc123", id+".sqlite")
	if err := os.MkdirAll(filepath.Dir(held), 0700); err != nil {
		t.Fatal(err)
	}
	if err := plan.Ops.WriteAnchorTempFile(t.Context(), held, runtimerestore.PostgresAnchor{StoreID: plan.Anchors[0].StoreID, Schema: plan.Anchors[0].Schema}); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err != nil {
		t.Fatalf("rejected detached agent with codex-home and matching held anchor: %v", err)
	}
	// An agent store file inside codex-home must still be rejected.
	badAnchor := filepath.Join(codexHome, "openclaw-agent.sqlite")
	if err := os.WriteFile(badAnchor, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err == nil {
		t.Fatal("accepted openclaw-agent.sqlite inside codex-home")
	}
	if err := os.Remove(badAnchor); err != nil {
		t.Fatal(err)
	}
	// Stray sqlite files outside codex-home must still be rejected.
	stray := filepath.Join(agentDir, "stray.sqlite")
	if err := os.WriteFile(stray, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err == nil {
		t.Fatal("accepted stray sqlite file outside codex-home")
	}
}

func TestRetainedBuilderDetachedDoctorMigrationBackup(t *testing.T) {
	plan, landing, _ := anchorTransferFixture(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := plan.Anchors[0].AgentID
	agentDir := filepath.Dir(runtimerestore.AgentStorePath(root, id))
	backupDir := filepath.Join(agentDir, "openclaw-agent.sqlite.pre-startup-migration-51dcb841-22d9-4436-a974-01234d87cb75.postgres.bak")
	for _, dir := range []string{
		backupDir,
		filepath.Join(filepath.Dir(agentDir), "sessions"),
	} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		filepath.Join(agentDir, "models.json"),
		filepath.Join(agentDir, "openclaw-agent.sqlite.pre-startup-migration-61dcb841-22d9-4436-a974-01234d87cb75.scoped.bak"),
		filepath.Join(backupDir, "database.sqlite"),
		filepath.Join(backupDir, "anchor.sqlite"),
		filepath.Join(backupDir, "manifest.json"),
	} {
		if err := os.WriteFile(rel, []byte("backup"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err == nil {
		t.Fatal("accepted pre-startup migration backup without a held anchor")
	}
	held := filepath.Join(root, ".octogee-prelaunch-anchors", "held-abc123", id+".sqlite")
	if err := os.MkdirAll(filepath.Dir(held), 0700); err != nil {
		t.Fatal(err)
	}
	if err := plan.Ops.WriteAnchorTempFile(t.Context(), held, runtimerestore.PostgresAnchor{StoreID: plan.Anchors[0].StoreID, Schema: plan.Anchors[0].Schema}); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err != nil {
		t.Fatalf("rejected detached agent with pre-startup migration backup and matching held anchor: %v", err)
	}
	nested := filepath.Join(backupDir, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err == nil {
		t.Fatal("accepted nested directory inside pre-startup migration backup")
	}
	if err := os.Remove(nested); err != nil {
		t.Fatal(err)
	}
	badAnchor := filepath.Join(backupDir, "openclaw-agent.sqlite")
	if err := os.WriteFile(badAnchor, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err == nil {
		t.Fatal("accepted openclaw-agent.sqlite inside pre-startup migration backup")
	}
}

func TestRetainedBuilderDetachedLegacyMkdirTempHeldArchive(t *testing.T) {
	plan, landing, _ := anchorTransferFixture(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := plan.Anchors[0].AgentID
	agentDir := filepath.Dir(runtimerestore.AgentStorePath(root, id))
	sessionsDir := filepath.Join(filepath.Dir(agentDir), "sessions")
	for _, dir := range []string{agentDir, sessionsDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, "prior.jsonl"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Earlier Go prelaunch runs used os.MkdirTemp(archiveRoot, "held-"), producing held-<uint32>.
	held := filepath.Join(root, ".octogee-prelaunch-anchors", "held-3948172645", id+".sqlite")
	if err := os.MkdirAll(filepath.Dir(held), 0700); err != nil {
		t.Fatal(err)
	}
	if err := plan.Ops.WriteAnchorTempFile(t.Context(), held, runtimerestore.PostgresAnchor{StoreID: plan.Anchors[0].StoreID, Schema: plan.Anchors[0].Schema}); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err != nil {
		t.Fatalf("rejected detached agent with legacy os.MkdirTemp held anchor: %v", err)
	}
	// Homes that detached before superseded archives were pruned still hold
	// several generations. Directory order must not decide the outcome.
	for _, name := range []string{"held-123456789", "held-zzzzzz"} {
		superseded := filepath.Join(root, ".octogee-prelaunch-anchors", name, id+".sqlite")
		if err := os.MkdirAll(filepath.Dir(superseded), 0700); err != nil {
			t.Fatal(err)
		}
		if err := plan.Ops.WriteAnchorTempFile(t.Context(), superseded, runtimerestore.PostgresAnchor{StoreID: "22222222-2222-4222-8222-222222222222", Schema: plan.Anchors[0].Schema}); err != nil {
			t.Fatal(err)
		}
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err != nil {
		t.Fatalf("rejected a matching held anchor next to superseded ones: %v", err)
	}
	damaged := filepath.Join(root, ".octogee-prelaunch-anchors", "held-damage", id+".sqlite")
	if err := os.MkdirAll(filepath.Dir(damaged), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(damaged, []byte("not an anchor"), 0600); err != nil {
		t.Fatal(err)
	}
	if reason, err := plan.VerifyRetainedAgentReason(t.Context(), root, landing, id); err == nil || reason != "held-invalid" {
		t.Fatalf("expected held-invalid for a damaged held anchor, got reason=%q err=%v", reason, err)
	}
	if err := os.RemoveAll(filepath.Dir(damaged)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(held)); err != nil {
		t.Fatal(err)
	}
	if reason, err := plan.VerifyRetainedAgentReason(t.Context(), root, landing, id); err != nil || reason != sourcetransferstage.SupersededIdentity {
		t.Fatalf("rejected an agent with only superseded anchors: reason=%q err=%v", reason, err)
	}
	check := retainedCheck(t)
	check(os.WriteFile(filepath.Join(root, ".octogee-prelaunch-anchors", "held-zzzzzz", id+".sqlite"), []byte("not an anchor"), 0600))
	if reason, err := plan.VerifyRetainedAgentReason(t.Context(), root, landing, id); err == nil || reason != "held-invalid" {
		t.Fatalf("accepted a damaged anchor next to a superseded one: reason=%q err=%v", reason, err)
	}
	first := plan
	first.FirstActivation = true
	check(os.RemoveAll(filepath.Join(root, ".octogee-prelaunch-anchors", "held-zzzzzz")))
	if reason, err := first.VerifyRetainedAgentReason(t.Context(), root, landing, id); err == nil || reason != "held-mismatch" {
		t.Fatalf("a first activation accepted a superseded identity: reason=%q err=%v", reason, err)
	}
	if err := os.RemoveAll(filepath.Join(root, ".octogee-prelaunch-anchors")); err != nil {
		t.Fatal(err)
	}
	// Unrecognized directory names must not satisfy held-anchor verification.
	invalid := filepath.Join(root, ".octogee-prelaunch-anchors", "held-notnumeric1", id+".sqlite")
	if err := os.MkdirAll(filepath.Dir(invalid), 0700); err != nil {
		t.Fatal(err)
	}
	if err := plan.Ops.WriteAnchorTempFile(t.Context(), invalid, runtimerestore.PostgresAnchor{StoreID: plan.Anchors[0].StoreID, Schema: plan.Anchors[0].Schema}); err != nil {
		t.Fatal(err)
	}
	if err := plan.VerifyRetainedAgent(t.Context(), root, landing, id); err == nil {
		t.Fatal("accepted unrecognized held archive directory name")
	}
}

func retainedCheck(t *testing.T) func(error) {
	t.Helper()
	return func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func retainedBuilderTarget(t *testing.T, root string, gen int64, lease, migration string, anchors []fleetbroker.AgentAnchor) (*MigrationHTTPState, *atomic.Bool) {
	t.Helper()
	ctx := t.Context()
	check := retainedCheck(t)
	at := int64(1700000000000)
	var assigned atomic.Bool
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/agent-anchors/read":
			if anchors == nil {
				t.Error("unexpected anchor read")
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"anchors":    anchors,
				"assignment": map[string]any{"uid": "u1", "state": "quiescing", "epoch": 0},
				"migration":  map[string]any{"migrationId": migration, "sourceGatewayId": "shared-a", "sourceEpoch": 0, "claimStartedAt": 123},
			})
		case "/internal/fleet/builder-identity":
			fmt.Fprintf(w, `{"identity":{"gatewayId":"builder","state":"claimed","ownerUid":"u1","builderSlug":"alice","leaseId":%q,"generation":%d}}`, lease, gen)
		case "/internal/fleet/assignment-roster":
			if assigned.Load() {
				fmt.Fprint(w, `{"assignments":[{"uid":"other","epoch":0,"state":"serving"}]}`)
				return
			}
			fmt.Fprint(w, `{"assignments":[]}`)
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"shared-a","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"}}`)
		default:
			t.Error("unexpected broker call")
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(broker.Close)
	check(os.WriteFile(filepath.Join(root, "fixture"), []byte("test"), 0600))
	env := map[string]string{"POD_UID": "pod", "GATEWAY_RUNTIME_KIND": "gce-vm", "OCTOGEE_API_URL": broker.URL, "FLEET_BROKER_URL": broker.URL, "OCTOGEE_API_SA_TOKEN_PATH": filepath.Join(root, "fixture"), "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": filepath.Join(root, "fixture")}
	lookup := func(k string) string { return env[k] }

	m := &MigrationHTTPState{OpenClawDir: root, GatewayID: "builder", LookupEnv: lookup, Runtime: NewRuntimeTracker(), finalCandidate: &finalTransferCandidate{}, ProcessGate: surgeopenclaw.NewGate(root, nil), ReadinessGate: surgeopenclaw.NewReadinessGate(root, "pod")}
	m.Lifecycle = NewLifecycleService("builder", "isolated", root, true, "alice", NewProvisionerBroker("builder", "builder", lookup, broker.Client()), nil, m.Runtime, lookup, nil)
	check(m.ReadinessGate.Release("pod"))
	_, err := m.ProcessGate.Ensure("pod", true)
	check(err)
	_, err = m.ProcessGate.MarkRunning("pod", "")
	check(err)
	owner := identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "builder", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: at, OverlayAppliedAt: &at, Generation: &gen, LeaseID: &lease}
	_, err = identity.WriteUserClaim(root, owner)
	check(err)
	_, err = sysconfiglease.DisableSystemConfigWatch(ctx, root, "alice", sysconfiglease.WatchFenceOptions{RuntimeProjection: true})
	check(err)
	return m, &assigned
}

// VM init creates the project mountpoint even on the owner's first boot.
// Its parent counts as an existing checkout. Both signed finish requests
// must bind the exact operator move before the supervisor can replace it.
func TestFirstOperatorProjectStorageHandoff(t *testing.T) {
	testFirstProjectStorageHandoff(t, "operator-lease", "mig-first")
}

func TestFirstPaidProjectStorageHandoff(t *testing.T) {
	testFirstProjectStorageHandoff(t, "38d3db13-1506-47b0-9a17-d835ec89c79c", "mig-builder-activate-builder-g1")
}

func testFirstProjectStorageHandoff(t *testing.T, lease, migration string) {
	operator := strings.HasPrefix(lease, "operator-")
	ctx := t.Context()
	check := retainedCheck(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	root := filepath.Join(home, ".openclaw")
	check(projectstorage.PrepareUserProjectStorage(home, t.TempDir(), "alice", func(string, string) error { return nil }))
	projects := filepath.Join("customers", "alice", "projects")
	generated, err := os.Stat(filepath.Join(root, projects))
	check(err)
	plan, source, _ := anchorTransferFixture(t)
	m, assigned := retainedBuilderTarget(t, root, 1, lease, migration, plan.Anchors)
	var diag string
	m.Log = func(line string) { diag = line }
	scope := transferScope{migration, "alice", "pre"}
	pre, err := m.transferClaim(ctx, scope, false)
	check(err)
	s := &rsyncImportSession{transferScope: scope, stage: t.TempDir(), finalClaim: &pre}
	check(os.MkdirAll(filepath.Join(s.stage, "customers", "alice"), 0700))
	check(m.noteIncoming(ctx, s, "", nil, nil))
	req := transferRequest{transferScope: scope, attemptID: "pre", body: map[string]any{"preserveSource": true}}
	marker := filepath.Join(root, "project-storage", "alice.json")
	if operator {
		if err := m.installReceived(ctx, s); err == nil || diag != "[native-sync] precopy-claim failed" {
			t.Fatalf("first boot without operator proof: %v %q", err, diag)
		}
		req.body["operatorRebind"] = map[string]any{
			"uid": "u1", "leaseId": lease, "targetPodUid": "pod", "sourceGatewayId": "shared-a",
			"sourceEpoch": float64(0), "claimStartedAt": float64(123),
		}
		pre.operatorRebind, err = req.rebind()
		check(err)
	} else {
		refuse := func(reason string) {
			t.Helper()
			if err := m.installReceived(ctx, s); err == nil {
				t.Fatalf("first paid activation accepted %s", reason)
			}
		}
		owner, err := m.freshClaim("alice")
		check(err)
		in, err := m.incomingScope(scope, &pre)
		check(err)
		in.Migration = "mig-unrelated"
		if _, ok := m.retainedActivation(owner, in, pre.preSource, operatorRebind{}); ok {
			t.Fatal("accepted a different activation ID")
		}
		pre.operatorRebind = operatorRebind{LeaseID: "operator-other"}
		refuse("unexpected operator rebind")
		pre.operatorRebind = operatorRebind{}
		check(os.Rename(marker, marker+".saved"))
		refuse("missing project marker")
		check(writeReceipt(marker, "not-a-generation"))
		refuse("malformed project marker")
		check(os.Rename(marker+".saved", marker))
		for _, rel := range []string{"customers/alice/local", "customers/alice/projects/prior", "git-metadata/alice", "project-imports/alice", ".migration-publications/alice/retired.json"} {
			path := filepath.Join(root, rel)
			check(os.MkdirAll(path, 0700))
			refuse(rel)
			check(os.Remove(path))
		}
		assigned.Store(true)
		refuse("occupied VM")
		assigned.Store(false)
	}
	check(m.installReceived(ctx, s))
	scope.mode = "final"
	req.transferScope, req.attemptID = scope, "last"
	final, err := m.transferClaim(ctx, scope, false)
	check(err)
	current := m.stillCurrent(scope, false, final)
	m.finalCandidate.ops = plan.Ops
	landing, err := os.MkdirTemp(root, ".migration-landing-")
	check(err)
	check(os.MkdirAll(filepath.Join(landing, projects), 0700))
	check(os.Rename(filepath.Join(source, "agents"), filepath.Join(landing, "agents")))
	check(os.MkdirAll(filepath.Dir(runtimerestore.AgentStorePath(root, plan.Anchors[0].AgentID)), 0700))
	refuseFinal := func(reason string) {
		t.Helper()
		if _, err := m.newPublication(ctx, scope, final, landing, current); err == nil {
			t.Fatalf("final publication accepted %s", reason)
		}
	}
	if operator {
		refuseFinal("missing operator proof")
		final.operatorRebind, err = req.rebind()
		check(err)
	} else {
		assigned.Store(true)
		refuseFinal("occupied VM")
		assigned.Store(false)
		check(os.Rename(marker, marker+".saved"))
		check(writeReceipt(marker, "64601558-c8ba-4d93-8482-23e49ca45114"))
		refuseFinal("replaced project generation")
		check(os.Rename(marker+".saved", marker))
		agent := plan.Anchors[0]
		file := runtimerestore.AgentStorePath(root, agent.AgentID)
		check(plan.Ops.WriteAnchorTempFile(ctx, file, runtimerestore.PostgresAnchor{StoreID: agent.StoreID, Schema: agent.Schema}))
		refuseFinal("local agent database")
		check(os.Remove(file))
		sessions := filepath.Join(root, "agents", agent.AgentID, "sessions")
		check(os.Mkdir(sessions, 0700))
		history := filepath.Join(sessions, "history.jsonl")
		check(os.WriteFile(history, nil, 0600))
		refuseFinal("session history")
		check(os.Remove(history))
		check(os.WriteFile(filepath.Join(filepath.Dir(file), "models.json"), []byte("{}"), 0600))
	}
	local := filepath.Join(root, projects, "new-work")
	check(os.WriteFile(local, []byte("unsaved"), 0600))
	if _, err := m.newPublication(ctx, scope, final, landing, current); err == nil || diag != "[native-sync] publish-retained failed" {
		t.Fatalf("project changed after pre-copy: %v %q", err, diag)
	}
	if data, err := os.ReadFile(local); err != nil || string(data) != "unsaved" {
		t.Fatal("refused publication lost local changes")
	}
	check(os.Remove(local))
	tx, err := m.newPublication(ctx, scope, final, landing, current)
	check(err)
	check(tx.install(ctx))
	tx.Attempt = req.attemptID
	check(WriteMountedMarker(filepath.Join(root, "customers"), "alice"))
	check(tx.mark("mounted"))
	ack, err := m.builderReceipt(ctx, req, final, strings.Repeat("a", 40))
	check(err)
	file, err := m.ackPath()
	check(err)
	check(writeReceipt(file, ack))
	if _, err := m.replayBuilderHandoff(ctx, req); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ack before archive: %v", err)
	}
	check(tx.finishFiles(ctx))
	replayed, err := m.replayBuilderHandoff(ctx, req)
	check(err)
	if replayed.MigrationID != scope.migration || replayed.TargetPodUID != "pod" || replayed.UID != "u1" {
		t.Fatal("replayed another handoff")
	}
	backups, err := filepath.Glob(filepath.Join(filepath.Dir(tx.dir), "retained-*", "previous", projects))
	check(err)
	if len(backups) != 1 {
		t.Fatalf("expected one preserved project directory, got %d", len(backups))
	}
	original, err := os.Stat(backups[0])
	check(err)
	if !os.SameFile(original, generated) {
		t.Fatal("lost the original project directory")
	}
}

func testRetainedBuilderPreCopy(t *testing.T, withAnchor, held, superseded bool, operatorGeneration int64) {
	operator := operatorGeneration > 0
	ctx := t.Context()
	check := retainedCheck(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	write := func(base, rel, body string) {
		t.Helper()
		path := filepath.Join(base, rel)
		check(os.MkdirAll(filepath.Dir(path), 0700))
		check(os.WriteFile(path, []byte(body), 0600))
	}
	gen, lease := int64(18), "lease"
	migration := "mig-builder-activate-builder-g18"
	if operator {
		gen, lease, migration = operatorGeneration, "operator-lease", "mig-operation"
	}
	m, assigned := retainedBuilderTarget(t, root, gen, lease, migration, nil)
	var diag string
	m.Log = func(line string) { diag = line }
	scope := transferScope{migration, "alice", "pre"}
	claim, err := m.transferClaim(ctx, scope, false)
	check(err)
	s := &rsyncImportSession{transferScope: scope, stage: t.TempDir(), finalClaim: &claim}
	check(m.noteIncoming(ctx, s, "", nil, nil))
	const note = "customers/alice/local"
	const git = "git-metadata/alice/head"
	for _, path := range []string{note, git} {
		write(root, path, "original")
		write(s.stage, path, "incoming")
	}
	if operator {
		wire := map[string]any{"uid": "u1", "leaseId": lease, "targetPodUid": "pod", "sourceGatewayId": "shared-a", "sourceEpoch": float64(9), "claimStartedAt": float64(123)}
		req := transferRequest{transferScope: scope, attemptID: "pre", body: map[string]any{"preserveSource": true, "operatorRebind": wire}}
		refuse := func() {
			t.Helper()
			if err := m.installReceived(ctx, s); err == nil || diag != "[native-sync] precopy-claim failed" {
				t.Fatalf("operator checkout admitted without matching rebind %v: %v %q", claim.operatorRebind, err, diag)
			}
		}
		refuse()
		if gen > 1 {
			claim.operatorRebind, err = req.rebind()
			check(err)
			refuse()
			wire["generation"], wire["returnMigrationId"] = float64(gen), "mig-prior"
			claim.operatorRebind, err = req.rebind()
			check(err)
			refuse()
			path, e := publicationFile(root, "alice", "retired.json")
			check(e)
			previous := map[string]any{"gatewayId": "builder", "podUid": "pod", "migrationId": "mig-prior", "uid": "u1", "epoch": 8}
			for k, v := range map[string]any{"gatewayId": "other", "podUid": "other", "migrationId": "mig-other", "uid": "other", "epoch": 9} {
				old := previous[k]
				previous[k] = v
				check(writeReceipt(path, previous))
				refuse()
				previous[k] = old
			}
			check(writeReceipt(path, previous))
			claim.operatorRebind.Generation++
			refuse()
		}
		for k, v := range map[string]any{"uid": "u2", "leaseId": "operator-other", "sourceGatewayId": "shared-other", "targetPodUid": "old", "sourceEpoch": -1, "claimStartedAt": 0} {
			old := wire[k]
			wire[k] = v
			if claim.operatorRebind, err = req.rebind(); err == nil {
				refuse()
			}
			wire[k] = old
		}
		claim.operatorRebind, err = req.rebind()
		check(err)
	}
	assigned.Store(true)
	if err := m.installReceived(ctx, s); err == nil || diag != "[native-sync] precopy-owner failed" {
		t.Fatalf("occupied guest: %v %q", err, diag)
	}
	assigned.Store(false)
	check(m.installReceived(ctx, s))
	verify := func(base, body string) {
		t.Helper()
		for _, p := range []string{note, git} {
			data, err := os.ReadFile(filepath.Join(base, p))
			if err != nil || string(data) != body {
				t.Fatalf("unexpected %s: %q %v", p, data, err)
			}
		}
	}
	verify(root, "original")
	var receipt incomingReceipt
	file, err := publicationFile(root, "alice", "incoming.json")
	check(err)
	check(readReceipt(file, &receipt))
	if receipt.Retained == nil || len(receipt.Trees) != 0 {
		t.Fatal("cancellation owns retained files")
	}
	write(root, note, "changed")
	if err := m.installReceived(ctx, s); err == nil {
		t.Fatal("adopted changed checkout")
	}
	write(root, note, "original")
	scope.mode = "final"
	claim.roster.Anchors = []fleetbroker.AgentAnchor{{AgentID: "octogee-alice-coach"}}
	claim.roster.Migration = &fleetbroker.AgentAnchorMigration{MigrationID: scope.migration, SourceGatewayID: "shared-a", ClaimStartedAt: 123, SourceEpoch: 9}
	current := func(ctx context.Context) error { return ctx.Err() }
	const catalog = "agents/octogee-alice-coach/agent/models.json"
	const session = "agents/octogee-alice-coach/sessions/history.jsonl"
	leftovers := []string{"agents/octogee-alice-coach/agent/openclaw-agent.sqlite.leftover.lock", "agents/octogee-alice-coach/leftover.txt"}
	filePath := runtimerestore.AgentStorePath(root, claim.roster.Anchors[0].AgentID)
	var heldPath string
	var incoming []byte
	var former runtimerestore.PostgresAnchor
	if withAnchor {
		plan, orig, _ := anchorTransferFixture(t)
		claim.roster.Anchors = plan.Anchors
		m.finalCandidate.ops = plan.Ops
		write(root, catalog, `{"providers":{}}`)
		write(root, session, "old-session")
		anchor, err := os.ReadFile(runtimerestore.AgentStorePath(orig, plan.Anchors[0].AgentID))
		check(err)
		incoming = anchor
		former = runtimerestore.PostgresAnchor{StoreID: plan.Anchors[0].StoreID, Schema: plan.Anchors[0].Schema}
		check(os.WriteFile(filePath, anchor, 0600))
		if held {
			// prepareIsolatedPrelaunchConfig moves the standalone PG identity
			// out of the agent before the incoming transfer begins.
			heldPath = filepath.Join(root, ".octogee-prelaunch-anchors", "held-abc123", plan.Anchors[0].AgentID+".sqlite")
			check(os.MkdirAll(filepath.Dir(heldPath), 0700))
			check(os.Rename(filePath, heldPath))
			if superseded {
				former = runtimerestore.PostgresAnchor{StoreID: "22222222-2222-4222-8222-222222222222", Schema: "former_schema"}
				check(os.Remove(heldPath))
				check(plan.Ops.WriteAnchorTempFile(ctx, heldPath, former))
			}
			for _, path := range leftovers {
				write(root, path, "leftover")
			}
		}
	}
	verifyAgent := func(base string) {
		t.Helper()
		if !withAnchor {
			return
		}
		data, err := os.ReadFile(filepath.Join(base, session))
		check(err)
		if string(data) != "old-session" {
			t.Fatal("lost former agent history")
		}
		a := claim.roster.Anchors[0]
		store := runtimerestore.AgentStorePath(base, a.AgentID)
		if held {
			if _, err := os.Lstat(store); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("prelaunch archive was restored into the detached agent")
			}
			for _, path := range leftovers {
				if data, err := os.ReadFile(filepath.Join(base, path)); err != nil || string(data) != "leftover" {
					t.Fatalf("lost unrecognized agent file: %q %v", data, err)
				}
			}
			if base != root {
				if _, err := os.Lstat(heldPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("committed finishFiles left stale prelaunch anchor behind")
				}
				store = filepath.Join(filepath.Dir(base), "held", "held-abc123", a.AgentID+".sqlite")
			} else {
				store = heldPath
			}
		}
		old, err := m.finalCandidate.ops.ReadPostgresAgentAnchor(ctx, store)
		check(err)
		if old == nil || old.StoreID != former.StoreID || old.Schema != former.Schema {
			t.Fatal("original anchor changed")
		}
	}
	for _, rollback := range []bool{true, false} {
		landing, err := os.MkdirTemp(root, ".migration-landing-")
		check(err)
		write(landing, note, "final")
		write(landing, git, "final")
		write(landing, "agents/octogee-alice-coach/agent/incoming", "final")
		if operator {
			refuse := func() {
				t.Helper()
				if _, err := m.newPublication(ctx, scope, claim, landing, current); err == nil || diag != "[native-sync] publish-retained failed" {
					t.Fatalf("changed authority reached publication: %v %q", err, diag)
				}
			}
			assigned.Store(true)
			refuse()
			assigned.Store(false)
			saved := claim.operatorRebind
			claim.operatorRebind = operatorRebind{}
			refuse()
			claim.operatorRebind = saved
			claim.roster.Migration.SourceEpoch++
			refuse()
			claim.roster.Migration.SourceEpoch--
			claim.roster.Migration.ClaimStartedAt++
			refuse()
			claim.roster.Migration.ClaimStartedAt--
		}
		claim.roster.Migration.SourceGatewayID = "shared-other"
		if _, err := m.newPublication(ctx, scope, claim, landing, current); err == nil {
			t.Fatal("allowed changed source")
		}
		claim.roster.Migration.SourceGatewayID = "shared-a"
		if withAnchor {
			a := &claim.roster.Anchors[0]
			target := runtimerestore.AgentStorePath(landing, a.AgentID)
			reject := func(why string) {
				t.Helper()
				if _, err := m.newPublication(ctx, scope, claim, landing, current); err == nil {
					t.Fatalf("accepted %s", why)
				}
			}
			if rollback {
				reject("retained identity without incoming anchor")
			}
			if held && rollback {
				check(os.Symlink(heldPath, target))
				reject("linked incoming identity")
				check(os.Remove(target))
				check(os.Link(heldPath, target))
				reject("hard-linked incoming identity")
				check(os.Remove(target))
			}
			check(os.WriteFile(target, incoming, 0600))
			schema := a.Schema
			a.Schema = "different"
			if _, err := m.newPublication(ctx, scope, claim, landing, current); err == nil {
				t.Fatal("accepted mismatched agent")
			}
			a.Schema = schema
			check(os.WriteFile(filePath+"-wal", []byte("busy"), 0600))
			if _, err := m.newPublication(ctx, scope, claim, landing, current); err == nil {
				t.Fatal("accepted active writer")
			}
			check(os.Remove(filePath + "-wal"))
			if held && !superseded && rollback {
				saved := filepath.Join(root, "saved.sqlite")
				check(os.Rename(heldPath, saved))
				reject("session history without a held anchor")
				other := filepath.Join(filepath.Dir(heldPath), "octogee-alice-other.sqlite")
				check(os.Rename(saved, other))
				reject("archive for a different agent")
				check(os.Rename(other, saved))
				check(os.Symlink(saved, heldPath))
				reject("symlinked archive")
				check(os.Remove(heldPath))
				check(os.Link(saved, heldPath))
				reject("hard-linked archive")
				check(os.Remove(heldPath))
				check(m.finalCandidate.ops.WriteAnchorTempFile(ctx, heldPath, runtimerestore.PostgresAnchor{StoreID: a.StoreID, Schema: "different"}))
				stale := filepath.Join(root, ".octogee-prelaunch-anchors", "held-xyz789", a.AgentID+".sqlite")
				check(os.MkdirAll(filepath.Dir(stale), 0700))
				check(os.Rename(heldPath, stale))
				check(os.Rename(saved, heldPath))
				for _, suffix := range []string{"-wal", "-shm", "-journal"} {
					check(os.WriteFile(heldPath+suffix, nil, 0600))
					reject("held anchor with " + suffix)
					check(os.Remove(heldPath + suffix))
				}
				savedUID := claim.custody.UID
				claim.custody.UID = "other"
				reject("wrong owner")
				claim.custody.UID = savedUID
				for _, path := range []string{target + "-wal", target + "-shm", filePath + "-shm", filePath, filepath.Join(filepath.Dir(filePath), "other.sqlite")} {
					check(os.WriteFile(path, []byte("unexpected"), 0600))
					reject("conflicting database or sidecar")
					check(os.Remove(path))
				}
				link := filepath.Join(root, session+".link")
				check(os.Link(filepath.Join(root, session), link))
				reject("hard-linked session")
				check(os.Remove(link))
				check(os.Symlink(heldPath, link))
				reject("symlinked session")
				check(os.Remove(link))
				check(m.finalCandidate.ops.WriteAnchorTempFile(ctx, filePath, runtimerestore.PostgresAnchor{StoreID: a.StoreID, Schema: "different"}))
				reject("conflicting local identity despite valid incoming identity")
				check(os.Remove(filePath))
			}
			verifyAgent(root)
		}
		tx, err := m.newPublication(ctx, scope, claim, landing, current)
		if err != nil {
			t.Fatalf("publication failed %q: %v", diag, err)
		}
		check(tx.install(ctx))
		verify(root, "final")
		if rollback {
			check(tx.rollback(ctx))
			verify(root, "original")
			verifyAgent(root)
			continue
		}
		tx.Attempt = "last"
		check(tx.mark("mounted"))
		req := transferRequest{transferScope: scope, attemptID: "last"}
		// Simulate termination after writing the ACK but before archiving.
		if err := m.checkBuilderArchive(ctx, req, claim, current); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ACK replay before archive: %v", err)
		}
		stale := req
		stale.attemptID = "other"
		if err := m.checkBuilderArchive(ctx, stale, claim, current); !errors.Is(err, errRefuseStage) {
			t.Fatalf("unrelated attempt may retry: %v", err)
		}
		if withAnchor {
			previous := filepath.Join(tx.dir, "previous")
			write(previous, session, "changed")
			if _, err := m.pendingPublication(ctx, scope, claim, current); err == nil {
				t.Fatal("accepted drift in previous agent after restart")
			}
			write(previous, session, "old-session")
		}
		tx, err = m.pendingPublication(ctx, scope, claim, current)
		check(err)
		if held {
			anchors := filepath.Dir(filepath.Dir(heldPath))
			check(os.Rename(anchors, anchors+".saved"))
			check(os.WriteFile(anchors, nil, 0600))
			if err := tx.finishFiles(ctx); err == nil {
				t.Fatal("archived the journal without reading the held identities")
			}
			check(os.Remove(anchors))
			check(os.Rename(anchors+".saved", anchors))
			finished := *tx
			finished.dir = filepath.Join(filepath.Dir(tx.dir), "finished")
			if err := finished.journalHeldAnchors(); err == nil {
				t.Fatal("moved held identities into a journal that is already gone")
			}
			if _, err := os.Lstat(heldPath); err != nil {
				t.Fatalf("lost the held identity to an archived journal: %v", err)
			}
			// Stop after the held identity moves but before the journal is archived.
			check(tx.journalHeldAnchors())
			tx, err = m.pendingPublication(ctx, scope, claim, current)
			check(err)
		}
		check(tx.finishFiles(ctx))
		check(m.checkBuilderArchive(ctx, req, claim, current))
		verify(root, "final")
		if _, err := os.Lstat(tx.dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("pending import remained")
		}
		backups, err := filepath.Glob(filepath.Join(filepath.Dir(file), "retained-*"))
		check(err)
		if len(backups) != 1 {
			t.Fatalf("backups: %d", len(backups))
		}
		verify(filepath.Join(backups[0], "previous"), "original")
		verifyAgent(filepath.Join(backups[0], "previous"))
	}
}

func TestRetainedBuilderRolledClaimedAtAcrossVMUpgrade(t *testing.T) {
	ctx := t.Context()
	check := retainedCheck(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	write := func(base, rel, body string) {
		t.Helper()
		path := filepath.Join(base, rel)
		check(os.MkdirAll(filepath.Dir(path), 0700))
		check(os.WriteFile(path, []byte(body), 0600))
	}

	plan, source, _ := anchorTransferFixture(t)
	var brokerGen atomic.Int64
	brokerGen.Store(26)
	var brokerLease atomic.Value
	brokerLease.Store("lease-26")
	migration := "mig-builder-activate-builder-g26"

	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/agent-anchors/read":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"anchors":    plan.Anchors,
				"assignment": map[string]any{"uid": "u1", "state": "quiescing", "epoch": 0},
				"migration":  map[string]any{"migrationId": migration, "sourceGatewayId": "shared-a", "sourceEpoch": 0, "claimStartedAt": 123},
			})
		case "/internal/fleet/builder-identity":
			fmt.Fprintf(w, `{"identity":{"gatewayId":"builder","state":"claimed","ownerUid":"u1","builderSlug":"alice","leaseId":%q,"generation":%d}}`, brokerLease.Load().(string), brokerGen.Load())
		case "/internal/fleet/assignment-roster":
			fmt.Fprint(w, `{"assignments":[]}`)
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"shared-a","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"}}`)
		default:
			t.Errorf("unexpected broker call %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(broker.Close)

	check(os.WriteFile(filepath.Join(root, "fixture"), []byte("test"), 0600))
	env := map[string]string{
		"POD_UID":                               "pod",
		"GATEWAY_RUNTIME_KIND":                  "gce-vm",
		"OCTOGEE_API_URL":                       broker.URL,
		"FLEET_BROKER_URL":                      broker.URL,
		"OCTOGEE_API_SA_TOKEN_PATH":             filepath.Join(root, "fixture"),
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": filepath.Join(root, "fixture"),
	}
	lookup := func(k string) string { return env[k] }

	m := &MigrationHTTPState{
		OpenClawDir:    root,
		GatewayID:      "builder",
		LookupEnv:      lookup,
		Runtime:        NewRuntimeTracker(),
		finalCandidate: &finalTransferCandidate{ops: plan.Ops},
		ProcessGate:    surgeopenclaw.NewGate(root, nil),
		ReadinessGate:  surgeopenclaw.NewReadinessGate(root, "pod"),
	}
	m.Lifecycle = NewLifecycleService("builder", "isolated", root, true, "alice", NewProvisionerBroker("builder", "builder", lookup, broker.Client()), nil, m.Runtime, lookup, nil)
	check(m.ReadinessGate.Release("pod"))
	_, err = m.ProcessGate.Ensure("pod", true)
	check(err)
	_, err = m.ProcessGate.MarkRunning("pod", "")
	check(err)

	writeClaim := func(claimedAt int64, lease string, gen int64) {
		t.Helper()
		raw, e := json.Marshal(identity.UserClaimRecord{
			SchemaVersion:    1,
			GatewayID:        "builder",
			OwnerUID:         "u1",
			BuilderSlug:      "alice",
			ClaimedAt:        claimedAt,
			OverlayAppliedAt: &claimedAt,
			Generation:       &gen,
			LeaseID:          &lease,
		})
		check(e)
		check(os.WriteFile(identity.UserClaimPath(root), append(raw, '\n'), 0600))
	}
	writeClaim(1_000, "lease-26", 26)
	_, err = sysconfiglease.DisableSystemConfigWatch(ctx, root, "alice", sysconfiglease.WatchFenceOptions{RuntimeProjection: true})
	check(err)

	// 1. Keys copy writes incoming.json with ClaimedAt = 1000, then a VM rollout bumps
	// ClaimedAt to 1200 before keys finishes staging (exercising noteIncoming with non-empty paths),
	// and pre-copy records the retained checkout baseline at ClaimedAt = 1500.
	keysScope := transferScope{migration, "alice", "keys"}
	keysClaim, err := m.transferClaim(ctx, keysScope, false)
	check(err)
	keysSession := &rsyncImportSession{transferScope: keysScope, stage: t.TempDir(), finalClaim: &keysClaim}
	write(keysSession.stage, "customer-keys/alice/key", "k1")
	check(m.noteIncoming(ctx, keysSession, "", nil, nil))
	writeClaim(1_200, "lease-26", 26)
	keysClaimRolled, err := m.transferClaim(ctx, keysScope, false)
	check(err)
	keysSession.finalClaim = &keysClaimRolled
	check(m.installReceived(ctx, keysSession))

	writeClaim(1_500, "lease-26", 26)
	preScope := transferScope{migration, "alice", "pre"}
	preClaim, err := m.transferClaim(ctx, preScope, false)
	check(err)
	preSession := &rsyncImportSession{transferScope: preScope, stage: t.TempDir(), finalClaim: &preClaim}
	check(m.noteIncoming(ctx, preSession, "", nil, nil))
	const note = "customers/alice/local"
	const git = "git-metadata/alice/head"
	for _, rel := range []string{note, git} {
		write(root, rel, "original")
		write(preSession.stage, rel, "incoming")
	}
	check(m.installReceived(ctx, preSession))

	// 2. Simulate in-place VM rollout bumping builder-claim.json ClaimedAt from 1500 -> 2000.
	finalScope := transferScope{migration, "alice", "final"}
	prepareFinal := func() (*rsyncImportSession, transferClaim) {
		t.Helper()
		c, e := m.transferClaim(ctx, finalScope, false)
		check(e)
		return &rsyncImportSession{transferScope: finalScope, stage: t.TempDir(), finalClaim: &c}, c
	}

	// Non-monotonic ClaimedAt (< old.ClaimedAt) must fail closed.
	writeClaim(900, "lease-26", 26)
	s900, _ := prepareFinal()
	if err := m.noteIncoming(ctx, s900, "", nil, nil); err == nil {
		t.Fatal("expected ClaimedAt < old.ClaimedAt to be rejected")
	}

	// Operator lease must fail closed even with monotonic ClaimedAt.
	writeClaim(2_000, "operator-lease-26", 26)
	brokerLease.Store("operator-lease-26")
	sOp, _ := prepareFinal()
	if err := m.noteIncoming(ctx, sOp, "", nil, nil); err == nil {
		t.Fatal("expected operator lease ClaimedAt drift to be rejected")
	}
	brokerLease.Store("lease-26")

	// Non-gce-vm runtime must fail closed.
	writeClaim(2_000, "lease-26", 26)
	env["GATEWAY_RUNTIME_KIND"] = "cluster"
	sCluster, _ := prepareFinal()
	if err := m.noteIncoming(ctx, sCluster, "", nil, nil); err == nil {
		t.Fatal("expected cluster runtime ClaimedAt drift to be rejected")
	}
	env["GATEWAY_RUNTIME_KIND"] = "gce-vm"

	// Mismatched broker generation must fail closed.
	brokerGen.Store(27)
	sGen, cGen := prepareFinal()
	if err := m.noteIncoming(ctx, sGen, "", nil, nil); err == nil {
		t.Fatal("expected mismatched broker generation to be rejected in noteIncoming")
	}
	landing, err := os.MkdirTemp(root, ".migration-landing-")
	check(err)
	write(landing, note, "final")
	write(landing, git, "final")
	check(os.Rename(filepath.Join(source, "agents"), filepath.Join(landing, "agents")))
	if _, err := m.newPublication(ctx, finalScope, cGen, landing, m.stillCurrent(finalScope, false, cGen)); err == nil {
		t.Fatal("expected mismatched broker generation to be rejected in bindRetained")
	}
	brokerGen.Store(26)

	// Mismatched broker lease ID must fail closed.
	brokerLease.Store("other-lease")
	sLease, cLease := prepareFinal()
	if err := m.noteIncoming(ctx, sLease, "", nil, nil); err == nil {
		t.Fatal("expected mismatched broker leaseId to be rejected in noteIncoming")
	}
	if _, err := m.newPublication(ctx, finalScope, cLease, landing, m.stillCurrent(finalScope, false, cLease)); err == nil {
		t.Fatal("expected mismatched broker leaseId to be rejected in bindRetained")
	}
	brokerLease.Store("lease-26")

	// Once retained baseline is recorded, precopy tree installs via noteIncoming must still fail closed.
	sValid, cValid := prepareFinal()
	if err := m.noteIncoming(ctx, sValid, root, []string{"customer-keys/alice"}, nil); err == nil {
		t.Fatal("expected retained baseline noteIncoming with paths to be rejected")
	}

	// 3. Before publishing, verify rollbackIncoming refuses if publishing/ exists,
	// and verify finishFiles archives .octogee-prelaunch-anchors for mounted agents only.
	check(m.noteIncoming(ctx, sValid, "", nil, nil))
	slot, err := publicationFile(root, "alice", "publishing")
	check(err)
	check(os.MkdirAll(slot, 0700))
	if _, err := m.rollbackIncoming(ctx, "alice", migration); !errors.Is(err, errRefuseStage) {
		t.Fatalf("expected rollbackIncoming to refuse while publishing/ exists, got %v", err)
	}
	check(os.Remove(slot))

	staleHeldDir1 := filepath.Join(root, ".octogee-prelaunch-anchors", "held-abc123")
	staleHeldDir2 := filepath.Join(root, ".octogee-prelaunch-anchors", "held-987654")
	check(os.MkdirAll(staleHeldDir1, 0700))
	check(os.MkdirAll(staleHeldDir2, 0700))
	staleCoach := filepath.Join(staleHeldDir1, plan.Anchors[0].AgentID+".sqlite")
	unrelatedAnchor := filepath.Join(staleHeldDir2, "octogee-alice-other.sqlite")
	check(os.WriteFile(staleCoach, []byte("old-held"), 0600))
	check(os.WriteFile(unrelatedAnchor, []byte("keep"), 0600))

	tx, err := m.newPublication(ctx, finalScope, cValid, landing, m.stillCurrent(finalScope, false, cValid))
	check(err)
	check(tx.install(ctx))
	tx.Attempt = "attempt-final"
	check(WriteMountedMarker(filepath.Join(root, "customers"), "alice"))
	check(tx.mark("mounted"))
	check(tx.finishFiles(ctx))

	if _, err := os.Stat(staleCoach); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected mounted agent held anchor %s archived by finishFiles, err=%v", staleCoach, err)
	}
	if _, err := os.Stat(staleHeldDir1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected empty held dir %s removed by finishFiles, err=%v", staleHeldDir1, err)
	}
	if _, err := os.Stat(unrelatedAnchor); err != nil {
		t.Fatalf("expected non-mounted agent held anchor %s untouched, err=%v", unrelatedAnchor, err)
	}
}

func TestRetainedHeldBuilderRollbackFromUncommittedFinal(t *testing.T) {
	ctx := t.Context()
	check := retainedCheck(t)
	const migration = "mig-builder-activate-builder-g26"
	rawRoot, err := os.MkdirTemp("/tmp", "held-cancel-")
	check(err)
	defer os.RemoveAll(rawRoot)
	root, err := filepath.EvalSymlinks(rawRoot)
	check(err)
	write := func(base, rel, body string) {
		t.Helper()
		path := filepath.Join(base, rel)
		check(os.MkdirAll(filepath.Dir(path), 0700))
		check(os.WriteFile(path, []byte(body), 0600))
	}

	plan, _, _ := anchorTransferFixture(t)
	m, _ := retainedBuilderTarget(t, root, 26, "lease-26", migration, plan.Anchors)
	m.finalCandidate = &finalTransferCandidate{ops: plan.Ops}
	check(os.MkdirAll(filepath.Join(root, "agents"), 0700))
	write(root, "customers/alice/local", "retained-workspace")
	write(root, "git-metadata/alice/head", "retained-git")

	// Transition target to held pre-cutover migration target ("pod").
	check(m.ReadinessGate.Hold())
	_, err = m.ProcessGate.HoldPrelaunch("pod")
	check(err)
	_, err = m.ProcessGate.HydrateTarget("pod", surgeopenclaw.MigrationRequest{MigrationID: migration, Slug: "alice", TargetPodUID: "pod"})
	check(err)

	sock, err := net.Listen("unix", surgeopenclaw.SocketPath(root))
	check(err)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var action surgeopenclaw.SupervisorRequest
		if json.NewDecoder(r.Body).Decode(&action) != nil || action.Action != "unreserve" {
			w.WriteHeader(400)
			return
		}
		st, e := m.ProcessGate.UnreserveTarget("pod", surgeopenclaw.MigrationRequest{
			MigrationID: action.MigrationID, Slug: action.Slug, TargetPodUID: action.TargetPodUID,
		})
		if e != nil {
			w.WriteHeader(409)
			return
		}
		_ = json.NewEncoder(w).Encode(st)
	})}
	go server.Serve(sock)
	defer server.Close()

	// Stage keys + retained pre + final prepare (all before publishing/).
	keysScope := transferScope{migration, "alice", "keys"}
	keysClaim, err := m.transferClaim(ctx, keysScope, false)
	check(err)
	keysSession := &rsyncImportSession{transferScope: keysScope, stage: t.TempDir(), finalClaim: &keysClaim}
	write(keysSession.stage, "customer-keys/alice/key", "secret")
	check(m.noteIncoming(ctx, keysSession, "", nil, nil))
	check(m.installReceived(ctx, keysSession))

	preScope := transferScope{migration, "alice", "pre"}
	preClaim, err := m.transferClaim(ctx, preScope, false)
	check(err)
	preSession := &rsyncImportSession{transferScope: preScope, stage: t.TempDir(), finalClaim: &preClaim}
	write(preSession.stage, "customers/alice/local", "incoming")
	write(preSession.stage, "git-metadata/alice/head", "incoming")
	check(m.noteIncoming(ctx, preSession, "", nil, nil))
	check(m.installReceived(ctx, preSession))

	finalScope := transferScope{migration, "alice", "final"}
	finalClaim, err := m.transferClaim(ctx, finalScope, false)
	check(err)
	finalSession := &rsyncImportSession{transferScope: finalScope, stage: t.TempDir(), finalClaim: &finalClaim}
	check(m.noteIncoming(ctx, finalSession, "", nil, nil))

	// Rollback unreserves target/held/held -> normal/held/held, removes customer-keys/alice,
	// preserves retained customers/alice & git-metadata/alice, and writes cancelled.json.
	cancelled, err := m.rollbackIncoming(ctx, "alice", migration)
	check(err)
	if !cancelled {
		t.Fatal("expected rollbackIncoming=true")
	}
	st, err := m.ProcessGate.Read()
	check(err)
	if st == nil || st.Role != "normal" || st.Mode != "held" || st.Phase != "held" || st.TerminalTarget == nil || st.TerminalTarget.MigrationID != migration {
		t.Fatalf("expected unreserved normal/held/held gate with TerminalTarget, got %+v", st)
	}
	if _, err := os.Stat(filepath.Join(root, "customer-keys", "alice")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected staged customer-keys/alice removed on rollback, err=%v", err)
	}
	for _, rel := range []string{"customers/alice/local", "git-metadata/alice/head"} {
		if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
			t.Fatalf("expected retained baseline %s untouched on rollback, err=%v", rel, err)
		}
	}
	// Idempotent replay via cancelled.json returns (true, nil), unless publishing/ later exists.
	again, err := m.rollbackIncoming(ctx, "alice", migration)
	check(err)
	if !again {
		t.Fatal("expected idempotent rollbackIncoming replay=true")
	}
	slot, err := publicationFile(root, "alice", "publishing")
	check(err)
	check(os.MkdirAll(slot, 0700))
	if _, err := m.rollbackIncoming(ctx, "alice", migration); !errors.Is(err, errRefuseStage) {
		t.Fatalf("expected rollbackIncoming replay to refuse when publishing/ exists, got %v", err)
	}
}

func TestRetainedBuilderRollbackSourceReceipt(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const migration = "mig-builder-activate-builder-g27"
	rawRoot, err := os.MkdirTemp("/tmp", "held-src-")
	check(err)
	defer os.RemoveAll(rawRoot)
	root, err := filepath.EvalSymlinks(rawRoot)
	check(err)
	write := func(base, rel, body string) {
		t.Helper()
		path := filepath.Join(base, rel)
		check(os.MkdirAll(filepath.Dir(path), 0700))
		check(os.WriteFile(path, []byte(body), 0600))
	}

	plan, _, _ := anchorTransferFixture(t)
	m, _ := retainedBuilderTarget(t, root, 27, "lease-27", migration, plan.Anchors)
	m.finalCandidate = &finalTransferCandidate{ops: plan.Ops}
	check(os.MkdirAll(filepath.Join(root, "agents"), 0700))
	write(root, "customers/alice/local", "retained-workspace")
	write(root, "git-metadata/alice/head", "retained-git")

	check(m.ReadinessGate.Hold())
	_, err = m.ProcessGate.HoldPrelaunch("pod")
	check(err)
	_, err = m.ProcessGate.HydrateTarget("pod", surgeopenclaw.MigrationRequest{MigrationID: migration, Slug: "alice", TargetPodUID: "pod"})
	check(err)

	sock, err := net.Listen("unix", surgeopenclaw.SocketPath(root))
	check(err)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var action surgeopenclaw.SupervisorRequest
		if json.NewDecoder(r.Body).Decode(&action) != nil || action.Action != "unreserve" {
			w.WriteHeader(400)
			return
		}
		st, e := m.ProcessGate.UnreserveTarget("pod", surgeopenclaw.MigrationRequest{
			MigrationID: action.MigrationID, Slug: action.Slug, TargetPodUID: action.TargetPodUID,
		})
		if e != nil {
			w.WriteHeader(409)
			return
		}
		_ = json.NewEncoder(w).Encode(st)
	})}
	go server.Serve(sock)
	defer server.Close()

	preScope := transferScope{migration, "alice", "pre"}
	preClaim, err := m.transferClaim(ctx, preScope, false)
	check(err)
	preSession := &rsyncImportSession{transferScope: preScope, stage: t.TempDir(), finalClaim: &preClaim}
	write(preSession.stage, "customers/alice/local", "incoming")
	write(preSession.stage, "git-metadata/alice/head", "incoming")
	check(m.noteIncoming(ctx, preSession, "", nil, nil))
	check(m.installReceived(ctx, preSession))

	receiptFile := filepath.Join(root, ".octogee-migration-activation", "alice", "activation.json")
	writeSource := func(migID string) {
		t.Helper()
		epoch := int64(1)
		body, e := json.Marshal(map[string]any{
			"sourceWorkspaceIdentities": sourcetransferstage.IdentityCustody{
				MigrationID: migID,
				UID:         "u-alice",
				GatewayID:   "gw-alice",
				PodUID:      "pod",
				Epoch:       &epoch,
			},
		})
		check(e)
		check(os.MkdirAll(filepath.Dir(receiptFile), 0700))
		check(os.WriteFile(receiptFile, body, 0600))
		got, e := sourcetransferstage.SourceReceipt(root, "alice")
		check(e)
		if got.MigrationID != migID {
			t.Fatalf("expected written source receipt migration %q, got %q", migID, got.MigrationID)
		}
	}

	// Same-migration source receipt must still refuse rollback on an isolated retained target.
	writeSource(migration)
	if _, err := m.rollbackIncoming(ctx, "alice", migration); !errors.Is(err, errRefuseStage) {
		t.Fatalf("expected rollbackIncoming to refuse same-migration source receipt, got %v", err)
	}

	// Non-retained receipt must still refuse even when the source receipt is from a prior migration.
	writeSource("mig-builder-return-gw-alice-g25")
	file, err := publicationFile(root, "alice", "incoming.json")
	check(err)
	var rec incomingReceipt
	check(readReceipt(file, &rec))
	nonRetained := rec
	nonRetained.Retained = nil
	if _, err := m.incomingCurrent(ctx, nonRetained); !errors.Is(err, errRefuseStage) {
		t.Fatalf("expected incomingCurrent to refuse stale source receipt when Retained is nil, got %v", err)
	}

	// Malformed leftover source receipt is ignored for an isolated retained target.
	check(os.WriteFile(receiptFile, []byte("{corrupt"), 0600))
	if held, err := m.incomingCurrent(ctx, rec); err != nil || !held {
		t.Fatalf("expected incomingCurrent to ignore corrupt stale source receipt on isolated retained target, held=%v err=%v", held, err)
	}

	// Prior-migration source receipt is ignored and rollback succeeds cleanly.
	writeSource("mig-builder-return-gw-alice-g25")
	cancelled, err := m.rollbackIncoming(ctx, "alice", migration)
	check(err)
	if !cancelled {
		t.Fatal("expected rollbackIncoming=true with prior-migration source receipt")
	}
	st, err := m.ProcessGate.Read()
	check(err)
	if st == nil || st.Role != "normal" || st.Mode != "held" || st.Phase != "held" || st.TerminalTarget == nil || st.TerminalTarget.MigrationID != migration {
		t.Fatalf("expected unreserved normal/held/held gate after rollback, got %+v", st)
	}
}

func TestRetainedBuilderRollbackTargetCapture(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const migration = "mig-builder-activate-builder-g28"
	rawRoot, err := os.MkdirTemp("/tmp", "held-tgt-")
	check(err)
	defer os.RemoveAll(rawRoot)
	root, err := filepath.EvalSymlinks(rawRoot)
	check(err)
	write := func(base, rel, body string) {
		t.Helper()
		path := filepath.Join(base, rel)
		check(os.MkdirAll(filepath.Dir(path), 0700))
		check(os.WriteFile(path, []byte(body), 0600))
	}

	plan, _, _ := anchorTransferFixture(t)
	m, _ := retainedBuilderTarget(t, root, 28, "lease-28", migration, plan.Anchors)
	m.finalCandidate = &finalTransferCandidate{ops: plan.Ops}
	check(os.MkdirAll(filepath.Join(root, "agents"), 0700))
	write(root, "customers/alice/local", "retained-workspace")
	write(root, "git-metadata/alice/head", "retained-git")

	check(m.ReadinessGate.Hold())
	_, err = m.ProcessGate.HoldPrelaunch("pod")
	check(err)
	_, err = m.ProcessGate.HydrateTarget("pod", surgeopenclaw.MigrationRequest{MigrationID: migration, Slug: "alice", TargetPodUID: "pod"})
	check(err)

	sock, err := net.Listen("unix", surgeopenclaw.SocketPath(root))
	check(err)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var action surgeopenclaw.SupervisorRequest
		if json.NewDecoder(r.Body).Decode(&action) != nil || action.Action != "unreserve" {
			w.WriteHeader(400)
			return
		}
		st, e := m.ProcessGate.UnreserveTarget("pod", surgeopenclaw.MigrationRequest{
			MigrationID: action.MigrationID, Slug: action.Slug, TargetPodUID: action.TargetPodUID,
		})
		if e != nil {
			w.WriteHeader(409)
			return
		}
		_ = json.NewEncoder(w).Encode(st)
	})}
	go server.Serve(sock)
	defer server.Close()

	preScope := transferScope{migration, "alice", "pre"}
	preClaim, err := m.transferClaim(ctx, preScope, false)
	check(err)
	preSession := &rsyncImportSession{transferScope: preScope, stage: t.TempDir(), finalClaim: &preClaim}
	write(preSession.stage, "customers/alice/local", "incoming")
	write(preSession.stage, "git-metadata/alice/head", "incoming")
	check(m.noteIncoming(ctx, preSession, "", nil, nil))
	check(m.installReceived(ctx, preSession))

	receiptFile := filepath.Join(root, ".octogee-migration-activation", "alice", "activation.json")
	writeEnvelope := func(srcGW, srcPod, tgtGW, tgtPod, tgtUID string, includeTarget bool) {
		t.Helper()
		epoch := int64(2)
		doc := map[string]any{
			"sourceWorkspaceIdentities": sourcetransferstage.IdentityCustody{
				MigrationID: migration,
				UID:         "u-alice",
				GatewayID:   srcGW,
				PodUID:      srcPod,
				Epoch:       &epoch,
			},
		}
		if includeTarget {
			doc["targetWorkspaceIdentities"] = sourcetransferstage.IdentityCustody{
				MigrationID: migration,
				UID:         tgtUID,
				GatewayID:   tgtGW,
				PodUID:      tgtPod,
			}
		}
		body, e := json.Marshal(doc)
		check(e)
		check(os.MkdirAll(filepath.Dir(receiptFile), 0700))
		check(os.WriteFile(receiptFile, body, 0600))
	}

	// Source-only receipt (no targetWorkspaceIdentities) for the active migration must refuse.
	writeEnvelope("shared-1", "shared-pod", "", "", "", false)
	if _, err := m.rollbackIncoming(ctx, "alice", migration); !errors.Is(err, errRefuseStage) {
		t.Fatalf("expected rollbackIncoming to refuse source-only receipt without targetWorkspaceIdentities, got %v", err)
	}

	// Target-captured receipt pointing to a different target pod or owner UID must refuse.
	writeEnvelope("shared-1", "shared-pod", "builder", "other-pod", "u1", true)
	if _, err := m.rollbackIncoming(ctx, "alice", migration); !errors.Is(err, errRefuseStage) {
		t.Fatalf("expected rollbackIncoming to refuse mismatched target pod receipt, got %v", err)
	}
	writeEnvelope("shared-1", "shared-pod", "builder", "pod", "u-other", true)
	if _, err := m.rollbackIncoming(ctx, "alice", migration); !errors.Is(err, errRefuseStage) {
		t.Fatalf("expected rollbackIncoming to refuse mismatched target owner receipt, got %v", err)
	}

	// Target-captured receipt written by CaptureSharedTarget for this target pod allows rollback and is retired.
	writeEnvelope("shared-1", "shared-pod", "builder", "pod", "u1", true)
	cancelled, err := m.rollbackIncoming(ctx, "alice", migration)
	check(err)
	if !cancelled {
		t.Fatal("expected rollbackIncoming=true for uncommitted target-captured activation")
	}
	if _, err := os.Stat(receiptFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected target-captured activation.json to be retired on rollback, err=%v", err)
	}
	st, err := m.ProcessGate.Read()
	check(err)
	if st == nil || st.Role != "normal" || st.Mode != "held" || st.Phase != "held" || st.TerminalTarget == nil || st.TerminalTarget.MigrationID != migration {
		t.Fatalf("expected unreserved normal/held/held gate after rollback, got %+v", st)
	}
}
