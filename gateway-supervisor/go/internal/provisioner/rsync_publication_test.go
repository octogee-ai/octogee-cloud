package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/agentruntimedirs"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func TestIsolatedPublicationAfterPrelaunch(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	lookup := func(k string) string {
		return map[string]string{
			"GATEWAY_CLASS": "isolated", "POD_UID": "pod", "OPENCLAW_DIR": root,
			"OPENROUTER_BASE_URL": "http://broker.invalid/v1", "PLATFORM_OPENAI_BASE_URL": "http://broker.invalid/v1",
		}[k]
	}
	// Initial system_config creates the user's roster. The prelaunch overlay
	// then removes that coach from the runtime but leaves its empty agent dir.
	cfg := map[string]any{"agents": map[string]any{"entries": map[string]any{}}}
	sysconfig.EnsureUserRosterLeadsWithDefaultAgent(cfg, "alice", lookup)
	raw, err := json.Marshal(cfg)
	check(err)
	file := filepath.Join(root, "openclaw.json")
	check(os.WriteFile(file, raw, 0600))
	_, err = agentruntimedirs.EnsureConfiguredAgentRuntimeDirs(agentruntimedirs.Options{StateDir: root, AgentsDir: filepath.Join(root, "agents"), ConfigPath: file})
	check(err)
	rel := "agents/octogee-alice-coach/agent"
	dir := filepath.Join(root, rel)
	before, err := os.Lstat(dir)
	check(err)
	// The auxiliary provisioner can start before the held supervisor has
	// projected the safe default. A refused RPC is already too late to stop
	// a catalog write to the temporary coach roster.
	ready := make(chan struct{})
	sweep := NewBrokerProfileSweeper(root, nil, lookup, func(context.Context) ([]string, error) { return []string{"alice"}, nil }, nil, nil)
	sweep.retry(ctx, true, ready)
	if _, err := os.Lstat(filepath.Join(dir, "models.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("isolated background sweep wrote a catalog before the safe default projection")
	}
	check(os.WriteFile(file, []byte(`{"agents":{"entries":{"octogee-unmatched-route":{}}}}`), 0600))
	if !sweep.SweepOnce(ctx).Settled {
		t.Fatal("initial readiness sweep blocked on the safe default")
	}
	close(ready)
	landing, err := os.MkdirTemp(root, ".migration-landing-")
	check(err)
	check(os.MkdirAll(filepath.Join(landing, "customers/alice"), 0700))
	check(os.MkdirAll(filepath.Join(landing, rel), 0700))
	check(os.WriteFile(filepath.Join(landing, rel, "incoming"), []byte("fixture"), 0600))
	scope := transferScope{"mig", "alice", "final"}
	claim := transferClaim{builderClaimedAt: 42, custody: sourcetransferstage.IdentityCustody{MigrationID: "mig", GatewayID: "dst", UID: "u", PodUID: "pod"}}
	claim.roster.Anchors = []fleetbroker.AgentAnchor{{AgentID: "octogee-alice-coach"}}
	claim.roster.Migration = &fleetbroker.AgentAnchorMigration{MigrationID: "mig", SourceGatewayID: "src", ClaimStartedAt: 123}
	m := &MigrationHTTPState{OpenClawDir: root, GatewayID: "dst", LookupEnv: lookup, Lifecycle: &LifecycleService{Isolated: true, BuilderSlug: "alice"}, finalCandidate: &finalTransferCandidate{}}
	current := func(ctx context.Context) error { return ctx.Err() }
	refuse := func(reason string) {
		t.Helper()
		var log string
		m.Log = func(line string) { log += line }
		if _, err := m.newPublication(ctx, scope, claim, landing, current); err == nil {
			t.Fatal("unexpected permission to replace an agent directory")
		}
		if log != "[native-sync] publish-agent-"+reason+" failed" {
			t.Fatalf("expected only bounded %q conflict, got %q", reason, log)
		}
	}
	m.Lifecycle.Isolated = false
	refuse("claim")
	m.Lifecycle.Isolated = true
	claim.builderClaimedAt = 0
	refuse("claim")
	claim.builderClaimedAt = 42
	check(os.Rename(dir, dir+"-original"))
	check(os.Symlink(dir+"-original", dir))
	refuse("layout")
	check(os.Remove(dir))
	check(os.Rename(dir+"-original", dir))
	for name, reason := range map[string]string{"openclaw-agent.sqlite": "anchor", "models.json": "catalog", "unknown": "layout"} {
		work := filepath.Join(dir, name)
		check(os.WriteFile(work, []byte("preserve"), 0600))
		refuse(reason)
		if data, err := os.ReadFile(work); err != nil || string(data) != "preserve" {
			t.Fatal("modified existing state")
		}
		check(os.Remove(work))
	}
	tx, err := m.newPublication(ctx, scope, claim, landing, current)
	check(err)
	check(tx.install(ctx))
	_, err = os.Stat(filepath.Join(dir, "incoming"))
	check(err)
	check(tx.mark("restoring"))
	recovered, err := m.pendingPublication(ctx, scope, claim, current)
	check(err)
	check(os.WriteFile(filepath.Join(tx.dir, "previous", rel, "late"), []byte("keep"), 0600))
	if _, err := m.pendingPublication(ctx, scope, claim, current); err == nil {
		t.Fatal("ignored a late writer in the previous directory")
	}
	check(recovered.mark("files"))
	check(recovered.rollback(ctx))
	after, err := os.Lstat(dir)
	check(err)
	if !os.SameFile(before, after) {
		t.Fatal("lost original prelaunch directory on rollback")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "late")); err != nil || string(data) != "keep" {
		t.Fatal("lost late write on rollback")
	}
	check(os.WriteFile(file, raw, 0600))
	sweep.retry(ctx, true, ready)
	_, err = os.Lstat(filepath.Join(dir, "models.json"))
	check(err)
}

func TestSharedPublicationRecovery(t *testing.T) {
	for _, scenario := range []string{"fresh", "pre-copy", "return", "drift", "interruption", "replacement", "claimed", "uncertain"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			root, err := filepath.EvalSymlinks(t.TempDir())
			check(err)
			landing, err := os.MkdirTemp(root, ".migration-landing-")
			check(err)
			scope := transferScope{"mig", "alice", "final"}
			claim := transferClaim{custody: sourcetransferstage.IdentityCustody{MigrationID: "mig", GatewayID: "dst", UID: "u", PodUID: "p"}}
			claim.roster.Anchors = []fleetbroker.AgentAnchor{{AgentID: "octogee-alice-coach"}}
			m := &MigrationHTTPState{OpenClawDir: root, GatewayID: "dst", LookupEnv: func(string) string { return "p" }}
			const work = "customers/alice/data"
			const metadata = "git-metadata/alice/HEAD"
			const store = "agents/octogee-alice-coach/agent/data"
			write := func(dir, rel, v string) {
				t.Helper()
				file := filepath.Join(dir, rel)
				check(os.MkdirAll(filepath.Dir(file), 0700))
				check(os.WriteFile(file, []byte(v), 0600))
			}
			assert := func(rel, want string) {
				t.Helper()
				raw, err := os.ReadFile(filepath.Join(root, rel))
				if want == "" && errors.Is(err, os.ErrNotExist) {
					return
				}
				if err != nil || string(raw) != want {
					t.Fatalf("%s expected %s got %s (%v)", rel, want, raw, err)
				}
			}
			before := ""
			if scenario != "fresh" {
				before = "before"
				write(root, work, before)
				write(root, metadata, before)
				proof, err := m.preCopyReceipt(ctx, root, scope)
				check(err)
				file, err := publicationFile(root, scope.slug, "pre.json")
				check(err)
				check(writeReceipt(file, proof))
			}
			write(root, "customers/bob/data", "preserved")
			for _, rel := range []string{work, store, metadata} {
				write(landing, rel, "after")
			}
			if scenario == "drift" {
				write(root, work, "edited")
			}
			revoke := false
			current := func(ctx context.Context) error {
				if revoke {
					return staleSource
				}
				return ctx.Err()
			}
			priorStore := ""
			if scenario == "return" {
				priorStore = "retired"
				write(root, store, priorStore)
				id := "octogee-alice-coach"
				dir := filepath.Join(root, "agents", id)
				key, err := dirKey(root, dir)
				check(err)
				sum, err := treeDigest(ctx, root, dir)
				check(err)
				file, err := publicationFile(root, scope.slug, "retired.json")
				check(err)
				epoch := int64(2)
				prior := retirement{IdentityCustody: sourcetransferstage.IdentityCustody{MigrationID: "outbound", GatewayID: "dst", UID: "u", PodUID: "p", Epoch: &epoch}, Agents: map[string]retiredAgent{id: {Key: key, Digest: sum, Store: "store", Schema: "schema"}}}
				claim.roster.Anchors[0].StoreID = "store"
				claim.roster.Anchors[0].Schema = "schema"
				claim.roster.BuilderToShared = true
				claim.roster.Migration = &fleetbroker.AgentAnchorMigration{MigrationID: "mig", SourceGatewayID: "builder", SourceEpoch: 3, ClaimStartedAt: 10}
				refuse := func() {
					t.Helper()
					if _, err := m.newPublication(ctx, scope, claim, landing, current); err == nil {
						t.Fatal("accepted unproven retired agent")
					}
				}
				refuse()
				for _, change := range []func(*retirement){
					func(r *retirement) { r.UID = "other" },
					func(r *retirement) { r.PodUID = "old" },
					func(r *retirement) { r.GatewayID = "other" },
					func(r *retirement) { n := int64(3); r.Epoch = &n },
					func(r *retirement) { r.MigrationID = "mig" },
				} {
					wrong := prior
					change(&wrong)
					check(writeReceipt(file, wrong))
					refuse()
				}
				check(writeReceipt(file, prior))
				claim.roster.Anchors[0].StoreID = "other"
				refuse()
				claim.roster.Anchors[0].StoreID = "store"
				write(root, store, "edited")
				refuse()
				write(root, store, priorStore)
			}
			tx, err := m.newPublication(ctx, scope, claim, landing, current)
			if scenario == "drift" {
				if err == nil {
					t.Fatal("replaced edited pre-copy")
				}
				assert(work, "edited")
				return
			}
			check(err)
			if scenario == "interruption" {
				calls := 0
				tx.current = func(context.Context) error {
					calls++
					if calls == 2 {
						return context.Canceled
					}
					return nil
				}
				if err := tx.install(ctx); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				assert(metadata, "after")
				assert(work, before)
			} else {
				check(tx.install(ctx))
				assert(work, "after")
				assert(store, "after")
			}
			if scenario == "replacement" {
				wrong := claim
				wrong.roster.Migration = &fleetbroker.AgentAnchorMigration{ClaimStartedAt: 10}
				if _, err := m.pendingPublication(ctx, scope, wrong, current); err == nil {
					t.Fatal("resumed after migration reclaim")
				}
				wrong = claim
				wrong.custody.PodUID = "replacement"
				if _, err := m.pendingPublication(ctx, scope, wrong, current); err == nil {
					t.Fatal("adopted foreign publication")
				}
				check(os.Rename(filepath.Join(root, "customers/alice"), filepath.Join(root, "moved")))
				write(root, work, "foreign")
				if err := tx.rollback(ctx); err == nil {
					t.Fatal("rolled over foreign workspace")
				}
				assert(work, "foreign")
				return
			}
			if scenario == "uncertain" {
				check(tx.mark("patching"))
			}
			resumed, err := m.pendingPublication(ctx, scope, claim, current)
			check(err)
			if scenario == "claimed" || scenario == "uncertain" {
				revoke = scenario == "claimed"
				if err := resumed.rollback(ctx); err == nil {
					t.Fatal("rolled back without current custody")
				}
				assert(work, "after")
				return
			}
			check(resumed.rollback(ctx))
			assert(work, before)
			assert(metadata, before)
			assert(store, priorStore)
			assert("customers/bob/data", "preserved")
			if pending, err := m.pendingPublication(ctx, scope, claim, current); err != nil || pending != nil {
				t.Fatal(pending, err)
			}
		})
	}
}

func TestPublicationDeduplicatesTreeDigestAndDetectsTampering(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(base, rel, body string) {
		t.Helper()
		file := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const work = "customers/alice/data"
	const git = "git-metadata/alice/HEAD"
	const agentRel = "agents/octogee-alice-coach"
	write(root, work, "retained-workspace")
	write(root, git, "retained-git")
	write(root, agentRel+"/agent/data", "retired-agent")

	retained, err := checkoutTrees(ctx, root, root, "alice")
	if err != nil {
		t.Fatal(err)
	}
	agentKey, err := dirKey(root, filepath.Join(root, agentRel))
	if err != nil {
		t.Fatal(err)
	}
	agentDigest, err := treeDigest(ctx, root, filepath.Join(root, agentRel))
	if err != nil {
		t.Fatal(err)
	}
	landing, err := os.MkdirTemp(root, ".migration-landing-")
	if err != nil {
		t.Fatal(err)
	}
	write(landing, work, "final-workspace")
	write(landing, git, "final-git")
	write(landing, agentRel+"/agent/data", "final-agent")

	slot, err := publicationFile(root, "alice", "publishing")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(slot), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(slot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(landing, filepath.Join(slot, "incoming")); err != nil {
		t.Fatal(err)
	}
	afterGit, _ := dirKey(root, filepath.Join(slot, "incoming", "git-metadata/alice"))
	afterWork, _ := dirKey(root, filepath.Join(slot, "incoming", "customers/alice"))
	afterAgent, _ := dirKey(root, filepath.Join(slot, "incoming", agentRel))

	tx := &publication{
		stageReceipt: stageReceipt{
			Retained: &retained,
			Custody:  sourcetransferstage.IdentityCustody{MigrationID: "mig-cache", GatewayID: "builder", UID: "u1", PodUID: "pod"},
			Slug:     "alice",
			Phase:    "files",
			Moves: []publishMove{
				{Relative: "git-metadata/alice", Before: retained.Git.Key, After: afterGit},
				{Relative: "customers/alice", Before: retained.Workspace.Key, After: afterWork},
				{Relative: agentRel, Before: agentKey, After: afterAgent, RetainedDigest: agentDigest},
			},
		},
		root:      root,
		dir:       slot,
		current:   func(ctx context.Context) error { return ctx.Err() },
		prelaunch: true,
	}

	var digestCalls atomic.Int64
	prevHook := treeDigestCountHook
	treeDigestCountHook = func(string) { digestCalls.Add(1) }
	t.Cleanup(func() { treeDigestCountHook = prevHook })

	if err := tx.checkRetained(ctx, tx.root); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.treeDigest(ctx, filepath.Join(tx.root, agentRel)); err != nil {
		t.Fatal(err)
	}
	if got := digestCalls.Load(); got != 3 {
		t.Fatalf("initial verification expected 3 treeDigest passes, got %d", got)
	}
	if err := tx.install(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.checkPreviousAgents(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.checkPreviousAgents(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.mark("mounted"); err != nil {
		t.Fatal(err)
	}
	if got := digestCalls.Load(); got != 3 {
		t.Fatalf("unchanged previous trees should reuse cached digests across install and checks, got %d full passes", got)
	}

	write(filepath.Join(tx.dir, "previous"), work, "tampered-workspace")
	if err := tx.checkPreviousAgents(ctx); err == nil {
		t.Fatal("cached digest missed tampered file in previous workspace")
	}
	if err := tx.finishFiles(ctx); err == nil {
		t.Fatal("finishFiles missed tampered file in previous workspace")
	}
	if digestCalls.Load() <= 3 {
		t.Fatal("expected tampering to invalidate cache and re-hash")
	}
}
