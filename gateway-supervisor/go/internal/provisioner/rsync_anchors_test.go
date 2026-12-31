package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

func anchorTransferFixture(t *testing.T) (sourcetransferstage.PostgresHandoff, string, []sourcetransferstage.TransferSource) {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("requires sqlite3 CLI")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := fleetbroker.AgentAnchor{AgentID: "octogee-alice-coach", StoreID: "f0556906-dcae-4809-9f22-9ee01d658378", Schema: "alice_coach"}
	ops := runtimerestore.NodeAnchorOps{}
	file := runtimerestore.AgentStorePath(root, a.AgentID)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := ops.WriteAnchorTempFile(t.Context(), file, runtimerestore.PostgresAnchor{StoreID: a.StoreID, Schema: a.Schema}); err != nil {
		t.Fatal(err)
	}
	plan := sourcetransferstage.PostgresHandoff{Slug: "alice", Anchors: []fleetbroker.AgentAnchor{a}, Current: func(ctx context.Context) error { return ctx.Err() }, Ops: ops}
	return plan, root, []sourcetransferstage.TransferSource{{Cwd: root, Path: filepath.Join("agents", a.AgentID)}}
}

func TestNativeRsyncAnchorHandoff(t *testing.T) {
	plan, root, sources := anchorTransferFixture(t)
	ctx := t.Context()
	a := plan.Anchors[0]
	stage := t.TempDir()
	calls := 0
	detach := func(_ context.Context, ids []string) error {
		calls++
		if !slices.Equal(ids, []string{a.AgentID}) {
			t.Fatal(ids)
		}
		return nil
	}
	out, err := plan.Export(ctx, root, stage, sources, detach)
	if err != nil || len(out) != 1 || calls != 1 {
		t.Fatal(out, err, calls)
	}
	landing := t.TempDir()
	if err := plan.Prepare(ctx, stage, landing); err != nil {
		t.Fatal(err)
	}
	check := func(dir string) {
		t.Helper()
		got, err := plan.Ops.ReadPostgresAgentAnchor(ctx, runtimerestore.AgentStorePath(dir, a.AgentID))
		if err != nil || got == nil || got.StoreID != a.StoreID || got.Schema != a.Schema {
			t.Fatal(got, err)
		}
	}
	check(landing)
	check(root)
	if err := plan.Prepare(ctx, stage, landing); err == nil {
		t.Fatal("overwrote an installed identity")
	}
	extra := filepath.Join(stage, "agents", a.AgentID, "agent", "unexpected.sqlite")
	if err := os.WriteFile(extra, []byte("unexpected"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := plan.Prepare(ctx, stage, t.TempDir()); err == nil {
		t.Fatal("accepted an unlisted database")
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	corrupt := filepath.Join(stage, out[0].Path, "postgres-anchor", "database.sqlite")
	f, err := os.OpenFile(corrupt, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("changed"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := plan.Prepare(ctx, stage, t.TempDir()); err == nil {
		t.Fatal("accepted artifact drift")
	}
	drift := errors.New("claim changed")
	plan.Current = func(context.Context) error {
		if calls == 2 {
			return drift
		}
		return nil
	}
	if _, err := plan.Export(ctx, root, t.TempDir(), sources, detach); !errors.Is(err, drift) {
		t.Fatal("lost claim after detach", err)
	}
	plan.Current = func(context.Context) error { return nil }
	sidecar := runtimerestore.AgentStorePath(root, a.AgentID) + "-journal"
	if _, err := plan.Export(ctx, root, t.TempDir(), sources, func(context.Context, []string) error { return os.WriteFile(sidecar, []byte("active"), 0600) }); err == nil {
		t.Fatal("accepted unclosed anchor")
	}
}

func TestNativeRsyncTypeScriptAnchors(t *testing.T) {
	peer := os.Getenv("OCTOGEE_RSYNC_TS_PEER")
	if peer == "" {
		t.Skip("requires isolated TypeScript peer")
	}
	plan, root, sources := anchorTransferFixture(t)
	ctx := t.Context()
	a := plan.Anchors[0]
	home := filepath.Join("agents", a.AgentID, "agent", "codex-home")
	if err := os.MkdirAll(filepath.Join(root, home), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(runtimerestore.AgentStorePath(root, a.AgentID))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, home, "state.sqlite"), data, 0600); err != nil {
		t.Fatal(err)
	}
	checkCodex := func(t *testing.T, landing string) {
		t.Helper()
		got, err := plan.Ops.ReadPostgresAgentAnchor(ctx, filepath.Join(landing, home, "state.sqlite"))
		if err != nil || got == nil || got.StoreID != a.StoreID || got.Schema != a.Schema {
			t.Fatalf("lost portable SQLite data: %v %v", got, err)
		}
	}
	call := func(op, stage, dir string) {
		t.Helper()
		if raw, err := exec.CommandContext(ctx, "node", peer, op, stage, dir).CombinedOutput(); err != nil {
			t.Fatalf("TS %s: %v %s", op, err, raw)
		}
	}
	check := func(dir string) {
		t.Helper()
		got, err := plan.Ops.ReadPostgresAgentAnchor(ctx, runtimerestore.AgentStorePath(dir, a.AgentID))
		if err != nil || got == nil || got.StoreID != a.StoreID || got.Schema != a.Schema {
			t.Fatal(got, err)
		}
	}
	t.Run("TS-to-Go", func(t *testing.T) {
		stage, landing := t.TempDir(), t.TempDir()
		call("export-anchor", stage, root)
		if err := plan.Prepare(ctx, stage, landing); err != nil {
			t.Fatal(err)
		}
		check(landing)
		if err := plan.PreparePortableCodex(ctx, stage, landing, func(s string) { t.Log(s) }); err != nil {
			t.Fatal(err)
		}
		checkCodex(t, landing)
	})
	t.Run("Go-to-TS", func(t *testing.T) {
		stage, landing := t.TempDir(), t.TempDir()
		if _, err := plan.Export(ctx, root, stage, sources, func(context.Context, []string) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if err := sourcetransferstage.ExportPortableCodex(ctx, sources, stage, func(s string) { t.Log(s) }); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(landing, home), 0700); err != nil {
			t.Fatal(err)
		}
		call("prepare-anchor", stage, landing)
		checkCodex(t, landing)
		check(filepath.Join(landing, ".octogee-import", "mig-test"))
	})
}
func TestNativeRsyncTypeScriptIdentity(t *testing.T) {
	peer := os.Getenv("OCTOGEE_RSYNC_TS_PEER")
	if peer == "" {
		t.Skip("requires isolated TypeScript peer")
	}
	ctx := t.Context()
	root, tmp := t.TempDir(), t.TempDir()
	call := func(action string) {
		t.Helper()
		if raw, err := exec.CommandContext(ctx, "node", peer, action, tmp, root).CombinedOutput(); err != nil {
			t.Fatalf("TS %s: %v %s", action, err, raw)
		}
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, "customers/alice")
	private := filepath.Join(dir, ".system/project-coaches/app1")
	check(os.MkdirAll(private, 0700))
	workspace := filepath.Join(dir, "IDENTITY.md")
	project := filepath.Join(private, "IDENTITY.md")
	raw := []byte("original 🪶\n")
	check(os.WriteFile(workspace, raw, 0600))
	ids := []string{"octogee-alice-coach", "octogee-alice-proj-app1-coach"}
	plan := sourcetransferstage.WorkspacePlan{
		Root: root, Slug: "alice", Agents: ids, Private: map[string]bool{ids[1]: true},
		Custody: sourcetransferstage.IdentityCustody{MigrationID: "mig-test", UID: "u1", GatewayID: "shared-a", PodUID: "pod1"},
		Current: func(ctx context.Context) error { return ctx.Err() },
	}
	file := filepath.Join(tmp, "witness.json")
	native, err := plan.Capture(ctx)
	check(err)
	call("capture-identity")
	encoded, err := os.ReadFile(file)
	check(err)
	var other sourcetransferstage.WorkspaceIdentities
	check(json.Unmarshal(encoded, &other))
	replace := func() {
		check(os.WriteFile(workspace, []byte("updated"), 0600))
		check(os.WriteFile(project, []byte("added"), 0600))
	}
	verify := func() {
		data, err := os.ReadFile(workspace)
		check(err)
		if !slices.Equal(raw, data) {
			t.Fatal("lost workspace identity")
		}
		if _, err := os.Lstat(project); !os.IsNotExist(err) {
			t.Fatal("added project identity survived")
		}
	}
	replace()
	check(plan.Restore(ctx, other))
	verify()
	encoded, err = json.Marshal(native)
	check(err)
	check(os.WriteFile(file, encoded, 0600))
	replace()
	call("restore-identity")
	verify()
}

func TestNativeRsyncCodexPreservesExistingAndOmitsCorrupt(t *testing.T) {
	plan, root, sources := anchorTransferFixture(t)
	ctx := t.Context()
	home := filepath.Join("agents", plan.Anchors[0].AgentID, "agent", "codex-home")
	src := runtimerestore.AgentStorePath(root, plan.Anchors[0].AgentID)
	write := func(file string, b []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"a.sqlite", "b.sqlite", "c.sqlite", "d.sqlite"}
	for _, name := range names {
		write(filepath.Join(root, home, name), data)
	}
	// The source worker emits genuine SQLite backups and artifact receipts.
	stage, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := sourcetransferstage.ExportPortableCodex(ctx, sources, stage, func(s string) { t.Log(s) }); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(stage, home, ".octogee-codex-snapshots")
	write(filepath.Join(snapshot, "a.sqlite.backup.json"), []byte("{}"))
	write(filepath.Join(snapshot, "b.sqlite.backup"), []byte("bad"))
	landing, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(landing, home, "c.sqlite-wal")
	write(journal, []byte("original"))
	if err := plan.PreparePortableCodex(ctx, stage, landing, func(s string) { t.Log(s) }); err != nil {
		t.Fatal(err)
	}
	for _, name := range names[:3] {
		if _, err := os.Lstat(filepath.Join(landing, home, name)); !os.IsNotExist(err) {
			t.Fatal("published", name, err)
		}
	}
	if file, err := os.ReadFile(journal); err != nil || string(file) != "original" {
		t.Fatal(err)
	}
	if file, err := os.Stat(filepath.Join(landing, home, "d.sqlite")); err != nil || file.Size() == 0 || file.Mode().Perm() != 0600 {
		t.Fatal("verified sibling lost", file, err)
	}
	want := plan.Anchors[0]
	if got, err := plan.Ops.ReadPostgresAgentAnchor(ctx, filepath.Join(landing, home, "d.sqlite")); err != nil || got == nil || got.StoreID != want.StoreID || got.Schema != want.Schema {
		t.Fatal("verified sibling landed without its rows", got, err)
	}
}

func TestRsyncActiveRoster(t *testing.T) {
	const coach = "octogee-alice-coach"
	const project = "octogee-alice-proj-harbor-coach"
	for _, tt := range []struct {
		name     string
		archived bool
		dirs     map[string]string
		ok       bool
	}{
		{"active", false, map[string]string{coach: "home", project: "project"}, true},
		{"active omitted", false, map[string]string{coach: "home"}, false},
		{"archived retained", true, map[string]string{coach: "home"}, true},
		{"archived resurrected", true, map[string]string{coach: "home", project: "project"}, false},
		{"different project", false, map[string]string{coach: "home", "octogee-alice-proj-tide-coach": "project"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var claim transferClaim
			claim.roster.Anchors = []fleetbroker.AgentAnchor{{AgentID: coach}, {AgentID: project}}
			before := rosterDigest(claim)
			if tt.archived {
				claim.roster.ArchivedAgentIDs = []string{project}
			}
			if tt.archived && rosterDigest(claim) == before {
				t.Fatal("archive transition did not invalidate retry")
			}
			anchors, err := claim.activeRoster(tt.dirs)
			if (err == nil) != tt.ok || err == nil && len(anchors) != len(tt.dirs) {
				t.Fatalf("active=%v, err=%v", anchors, err)
			}
		})
	}
}

func TestTransferUnservedProjectKeepsStoreOnly(t *testing.T) {
	const coach = "octogee-alice-coach"
	const project = "octogee-alice-proj-app1-coach"
	for _, reason := range []string{"missing-token", "failed"} {
		t.Run(reason, func(t *testing.T) {
			agent := BrokerProjectAgent{ProjectID: "app1", Enabled: true}
			if reason == "failed" {
				status, token := "error", "fixture"
				agent.Status, agent.Token = &status, &token
			}
			s := transferCustody{snapshot: &BrokerUserSnapshot{Slug: "alice", ProjectAgents: []BrokerProjectAgent{agent}}}
			c := transferClaim{}
			c.roster.Anchors = []fleetbroker.AgentAnchor{{AgentID: coach}, {AgentID: project}}
			before := rosterDigest(c)
			s.retainUnmounted(&c.roster)
			active, err := c.activeRoster(map[string]string{coach: "home"})
			if err != nil || len(active) != 1 || active[0].AgentID != coach || len(c.roster.Anchors) != 2 || rosterDigest(c) == before {
				t.Fatal("inactive store lost or required at activation", err)
			}
			if _, err := c.activeRoster(map[string]string{coach: "home", project: "stale"}); err == nil {
				t.Fatal("reactivated unserved project")
			}
		})
	}
}
