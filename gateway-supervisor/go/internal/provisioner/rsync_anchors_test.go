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
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires Node 24 SQLite helper")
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
	})
	t.Run("Go-to-TS", func(t *testing.T) {
		stage, landing := t.TempDir(), t.TempDir()
		if _, err := plan.Export(ctx, root, stage, sources, func(context.Context, []string) error { return nil }); err != nil {
			t.Fatal(err)
		}
		call("prepare-anchor", stage, landing)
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
