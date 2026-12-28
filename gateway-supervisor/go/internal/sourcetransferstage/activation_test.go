package sourcetransferstage

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestActivationManifestRetention(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := func() string { d, err := filepath.EvalSymlinks(t.TempDir()); check(err); return d }
	source, target := dir(), dir()
	write := func(root, rel string, data []byte) {
		file := filepath.Join(root, rel)
		check(os.MkdirAll(filepath.Dir(file), 0700))
		check(os.WriteFile(file, data, 0600))
	}
	const id = "octogee-alice-coach"
	const identityPath = "customers/alice/IDENTITY.md"
	write(source, identityPath, []byte("before"))
	write(source, "applied-fingerprints.json", []byte(`{"alice":"abcdefabcdef0123"}`))
	write(source, "secrets/mattermost-accounts.json", []byte(`{"alice-coach":"fixture"}`))
	path, _ := json.Marshal(filepath.Join(source, "customers/alice"))
	write(source, "openclaw.json", []byte(`{"agents":{"entries":{"octogee-alice-coach":{"workspace":`+string(path)+`}}},"channels":{"mattermost":{"accounts":{"alice-coach":{}}}},"bindings":[{"agentId":"octogee-alice-coach","match":{"channel":"mattermost","accountId":"alice-coach"}}]}`))
	epoch := int64(1)
	src := WorkspacePlan{Root: source, Slug: "alice", Agents: []string{id}, Current: func(ctx context.Context) error { return ctx.Err() },
		Custody: IdentityCustody{UID: "u1", GatewayID: "shared-a", PodUID: "p1", MigrationID: "mig-test", Epoch: &epoch}}
	incoming := dir()
	configPath := filepath.Join(source, "openclaw.json")
	if err := validateSourceConfigFiles(source, filepath.Join(target, "openclaw.json")); err == nil {
		t.Fatal("accepted outside config")
	}
	check(os.Mkdir(filepath.Join(source, "system_config"), 0700))
	alias := filepath.Join(source, "system_config", "openclaw.json")
	check(os.Symlink(configPath, alias))
	if err := validateSourceConfigFiles(source, alias); err == nil {
		t.Fatal("accepted linked config")
	}
	retained, err := CaptureSharedSource(ctx, src, incoming, configPath)
	check(err)
	write(source, identityPath, []byte("changed"))
	retry := dir()
	replay, err := CaptureSharedSource(ctx, src, retry, configPath)
	check(err)
	check(replay.Restore(ctx))
	check(retained.Current(ctx))
	assert := func(root string, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(root, identityPath))
		if err != nil || string(got) != want {
			t.Fatal("unexpected identity", string(got), err)
		}
	}
	assert(source, "before")
	write(incoming, identityPath, []byte("staged"))
	dst := WorkspacePlan{Root: incoming, Slug: "alice", Agents: []string{id}, Current: src.Current,
		Custody: IdentityCustody{UID: "u1", GatewayID: "shared-b", PodUID: "p2", MigrationID: "mig-test"}}
	activated, err := CaptureSharedTarget(ctx, dst, target, src.Custody)
	check(err)
	write(target, identityPath, []byte("overwritten"))
	check(activated.Restore(ctx))
	assert(target, "staged")
	dst.Root = retry
	write(retry, identityPath, []byte("later"))
	dst.Custody.PodUID = "p3"
	if _, err := CaptureSharedTarget(ctx, dst, target, src.Custody); err == nil {
		t.Fatal("accepted replacement target")
	}
	dst.Custody.PodUID = "p2"
	replay, err = CaptureSharedTarget(ctx, dst, target, src.Custody)
	check(err)
	write(target, identityPath, []byte("changed again"))
	check(replay.Restore(ctx))
	assert(target, "staged")
	write(target, filepath.Join(activationDir, "alice", activationFile), []byte("{}"))
	if err := replay.Restore(ctx); err == nil {
		t.Fatal("accepted manifest drift")
	}

	const projectID = "octogee-alice-proj-app-coach"
	project := func(workspace, account string) func(map[string]any) {
		return func(m map[string]any) {
			witness := m["sourceWorkspaceIdentities"].(map[string]any)
			witness["files"] = append(witness["files"].([]any), map[string]any{"agentId": projectID, "content": nil, "sha256": nil})
			m["projectAgents"] = []any{map[string]any{
				"agentId": projectID, "accountId": "alice-proj-app",
				"agent":             map[string]any{"id": projectID, "workspace": workspace},
				"mattermostAccount": map[string]any{"botToken": "fixture"},
				"bindings":          []any{map[string]any{"agentId": projectID, "match": map[string]any{"channel": "mattermost", "accountId": account}}},
			}}
		}
	}
	home := filepath.Join(source, "customers/alice")
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
		accept bool
	}{
		{"unchanged", func(map[string]any) {}, true},
		{"project in its own checkout", project(filepath.Join(home, "projects/app"), "alice-proj-app"), true},
		{"earlier manifest version", func(m map[string]any) { m["version"] = 1 }, false},
		{"binding of another user's account", project(filepath.Join(home, "projects/app"), "bob-coach"), false},
		{"project workspace of another user", project(filepath.Join(source, "customers/bob/projects/app"), "alice-proj-app"), false},
		{"coach workspace of another user", func(m map[string]any) {
			m["agent"].(map[string]any)["workspace"] = filepath.Join(source, "customers/bob")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage := dir()
			_, err := CaptureSharedSource(ctx, src, stage, configPath)
			check(err)
			manifest, err := loadActivation(stage, "alice")
			check(err)
			tc.change(manifest)
			_, err = writeActivationManifest(stage, "alice", manifest)
			check(err)
			plan := dst
			plan.Root = stage
			plan.Agents = []string{id, projectID}
			if _, err := CaptureSharedTarget(ctx, plan, dir(), src.Custody); (err == nil) != tc.accept {
				t.Fatalf("accepted=%t, want %t: %v", err == nil, tc.accept, err)
			}
		})
	}
}

func TestManifestWithOnlyPeerBindingsGainsTheAccountRoute(t *testing.T) {
	const id, account = "octogee-alice-coach", "alice-coach"
	binding := func(peer map[string]any) map[string]any {
		match := map[string]any{"channel": "mattermost", "accountId": account}
		if peer != nil {
			match["peer"] = peer
		}
		return map[string]any{"agentId": id, "match": match}
	}
	route := func() map[string]any { return binding(nil) }
	room := func() map[string]any { return binding(map[string]any{"kind": "channel", "id": "room"}) }
	for name, bindings := range map[string][]any{"peer only": {room()}, "already routed": {route(), room()}} {
		got, err := validateManifestAgent(map[string]any{"id": id}, map[string]any{"botToken": "fixture"}, bindings, "alice", id, account)
		if err != nil || !reflect.DeepEqual(got["bindings"], []any{route(), room()}) {
			t.Fatalf("%s: bindings %v, %v", name, got["bindings"], err)
		}
	}
}
