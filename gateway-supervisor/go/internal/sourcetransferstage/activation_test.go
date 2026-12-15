package sourcetransferstage

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
}

func TestAQuiescedSourceExportsTheAccountsAsTheUserLeftThem(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(rel, data string) {
		file := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("customers/alice/IDENTITY.md", "identity")
	write("customers/alice/projects/web/AGENTS.md", "web")
	write("customers/alice/projects/api/AGENTS.md", "api")
	write("applied-fingerprints.json", `{"alice":"abcdefabcdef0123"}`)
	write("secrets/mattermost-accounts.json", `{"alice-coach":"fixture","alice-proj-web":"fixture","alice-proj-api":"fixture"}`)
	workspace, _ := json.Marshal(filepath.Join(root, "customers/alice"))
	project := func(name string) string {
		dir, _ := json.Marshal(filepath.Join(root, "customers/alice/projects", name))
		return `"octogee-alice-proj-` + name + `-coach":{"workspace":` + string(dir) + `}`
	}
	binding := func(agent, account string) string {
		return `{"agentId":"` + agent + `","match":{"channel":"mattermost","accountId":"` + account + `"}}`
	}
	write("openclaw.json", `{"agents":{"entries":{"octogee-alice-coach":{"workspace":`+string(workspace)+`},`+project("web")+`,`+project("api")+`}},`+
		`"channels":{"mattermost":{"accounts":{"alice-coach":{"enabled":false},"alice-proj-web":{"enabled":false},"alice-proj-api":{"enabled":false}}}},`+
		`"bindings":[`+binding("octogee-alice-coach", "alice-coach")+`,`+binding("octogee-alice-proj-web-coach", "alice-proj-web")+`,`+binding("octogee-alice-proj-api-coach", "alice-proj-api")+`]}`)
	epoch := int64(1)
	plan := WorkspacePlan{Root: root, Slug: "alice", Agents: []string{"octogee-alice-coach", "octogee-alice-proj-web-coach", "octogee-alice-proj-api-coach"},
		ClosedAccounts: map[string]any{"alice-coach": nil, "alice-proj-web": true},
		Current:        func(ctx context.Context) error { return ctx.Err() },
		Custody:        IdentityCustody{UID: "u1", GatewayID: "shared-a", PodUID: "p1", MigrationID: "mig-test", Epoch: &epoch}}
	activation, err := CaptureSharedSource(t.Context(), plan, t.TempDir(), filepath.Join(root, "openclaw.json"))
	if err != nil {
		t.Fatal(err)
	}
	exported := map[string]any{}
	sections, _ := activation.manifest["projectAgents"].([]any)
	for _, raw := range append(sections, any(activation.manifest)) {
		section, _ := raw.(map[string]any)
		id, _ := section["accountId"].(string)
		exported[id] = section["mattermostAccount"]
	}
	for id, want := range map[string]any{"alice-coach": "unset", "alice-proj-web": true, "alice-proj-api": false} {
		got, set := exported[id].(map[string]any)["enabled"]
		if !set {
			got = "unset"
		}
		if got != want {
			t.Errorf("%s exported enabled=%v, want %v", id, got, want)
		}
	}
}
