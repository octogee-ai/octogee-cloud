package sysconfig

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
)

const liftedMetadata = `{"schemaVersion":5,"lastMigration":"lift-builder-agent-shared-host-code-fence"}`

func decodeJSON(t *testing.T, raw string) any {
	t.Helper()
	var out any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return out
}

func jsonAt(value any, path string) (any, bool) {
	if path == "" {
		return value, true
	}
	for _, key := range strings.Split(path, ".") {
		obj, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		if value, ok = obj[key]; !ok {
			return nil, false
		}
	}
	return value, true
}

func TestSystemConfigSchemaMigrationLiftsOnlyPlatformFencesAndKeepsUserEdits(t *testing.T) {
	t.Parallel()
	sharedAllow, _ := json.Marshal(sharedCoachAllowedTools())
	userDeny, _ := json.Marshal(UserCodeDeniedTools())
	for _, tc := range []struct {
		name     string
		meta     string
		config   string
		want     map[string]string
		absent   []string
		metadata string
	}{
		{
			name: "v1 lockdown lifted, user edits kept",
			meta: `{"schemaVersion":1,"lastMigration":"remove-mac-and-externalize-mattermost-tokens"}`,
			config: `{
				"gateway":{"terminal":{"enabled":false}},
				"commands":{"native":"auto","bash":false,"config":false,"mcp":false,"plugins":false,"debug":false},
				"cron":{"triggers":{"enabled":false}},
				"skills":{"load":{},"workshop":{"autonomous":{"mode":"off"},"approvalPolicy":"pending","allowSymlinkTargetWrites":false}},
				"tools":{"profile":"coding","elevated":{"enabled":false},"fs":{"workspaceOnly":true},
					"deny":["exec","process","subagents","sessions_spawn","terminal","browser","isolated-tool"],
					"alsoAllow":["octogee_project_create"],"exec":{"mode":"deny"},"sessions":{"visibility":"self"},
					"subagents":{"tools":{"deny":["exec","process","user-subagent-deny"]}}},
				"plugins":{"allow":["mattermost"],"entries":{"codex":{"enabled":false,"config":{"appServer":{"sandbox":"workspace-write","approvalPolicy":"never"}}}}},
				"agents":{"list":[
					{"id":"octogee-acme-coach","default":true,"tools":{"profile":"coding","alsoAllow":["octogee_project_create"],"deny":["exec","process","terminal","browser"],"fs":{"workspaceOnly":true},"toolsBySender":{}}},
					{"id":"octogee-acme-proj-garden-coach","tools":{"profile":"minimal","deny":["exec","process"],"exec":{"mode":"deny","host":"node"}}}]}}`,
			want: map[string]string{
				"gateway.terminal": `{"enabled":true}`,
				"commands":         `{"native":"auto"}`,
				"tools":            `{"profile":"coding","deny":["isolated-tool"],"alsoAllow":["octogee_project_create","browser"],"subagents":{"tools":{"deny":["user-subagent-deny"]}}}`,
				"plugins":          `{"allow":["mattermost","codex","browser"],"entries":{"codex":{"enabled":true},"browser":{"enabled":true}}}`,
				"agents.list":      `[{"id":"octogee-acme-coach","default":true},{"id":"octogee-acme-proj-garden-coach"}]`,
			},
			absent: []string{"cron", "skills"},
		},
		{
			name:     "v0 legacy operator agent removed",
			meta:     `{"schemaVersion":0}`,
			config:   `{"agents":{"entries":{"octogee-ops-gw-alice":{"workspace":"/home/node/.openclaw/workspace/ops","identity":{"name":"Mac"}},"octogee-acme-coach":{"default":true}}}}`,
			metadata: `{"schemaVersion":5,"lastMigration":"lift-builder-agent-shared-host-code-fence","pendingStateCleanup":"legacy-mac"}`,
			want:     map[string]string{"agents.entries.octogee-acme-coach": `{"default":true}`},
			absent:   []string{"agents.entries.octogee-ops-gw-alice"},
		},
		{
			name:   "keyed roster fence dropped",
			meta:   `{"schemaVersion":1}`,
			config: `{"skills":{"workshop":{"approvalPolicy":"pending","allowSymlinkTargetWrites":false,"autonomous":{"mode":"off"}}},"agents":{"entries":{"octogee-acme-coach":{"default":true,"tools":{"profile":"coding","deny":["exec","process","terminal","browser"],"fs":{"workspaceOnly":true}}}}}}`,
			want:   map[string]string{"agents.entries.octogee-acme-coach": `{"default":true}`},
			absent: []string{"skills"},
		},
		{
			name:   "user-authored codex and exec policy kept",
			meta:   `{"schemaVersion":1}`,
			config: `{"tools":{"exec":{"mode":"deny","host":"sandbox"},"deny":["user-only"]},"plugins":{"allow":["mattermost","codex"],"entries":{"codex":{"enabled":true,"config":{"appServer":{"sandbox":"danger-full-access","approvalPolicy":"never"}}}}},"agents":{"list":[{"id":"octogee-acme-coach"}]}}`,
			want: map[string]string{
				"tools":                 `{"exec":{"mode":"deny","host":"sandbox"},"deny":["user-only"],"alsoAllow":["browser"]}`,
				"plugins.entries.codex": `{"enabled":true,"config":{"appServer":{"sandbox":"danger-full-access","approvalPolicy":"never"}}}`,
				"plugins.allow":         `["mattermost","codex","browser"]`,
			},
		},
		{
			name:   "v2 browser defaults added beside user settings",
			meta:   `{"schemaVersion":2,"lastMigration":"lift-platform-host-code-lockdown"}`,
			config: `{"tools":{"profile":"coding","alsoAllow":["isolated-tool"]},"plugins":{"allow":["mattermost"],"entries":{}},"agents":{"list":[{"id":"octogee-acme-coach","default":true}]}}`,
			want: map[string]string{
				"tools":   `{"profile":"coding","alsoAllow":["isolated-tool","browser"]}`,
				"plugins": `{"allow":["mattermost","browser"],"entries":{"browser":{"enabled":true}}}`,
				"browser": `{"enabled":true,"defaultProfile":"openclaw","headless":true,"noSandbox":true,"evaluateEnabled":true,"executablePath":"/usr/bin/chromium"}`,
			},
		},
		{
			name:   "shared platform tools.allow lifted",
			meta:   `{"schemaVersion":1,"lastMigration":"initial"}`,
			config: `{"tools":{"allow":` + string(sharedAllow) + `,"deny":` + string(userDeny) + `,"exec":{"mode":"deny"},"fs":{"workspaceOnly":true}},"plugins":{"allow":["mattermost"],"entries":{}},"agents":{"entries":{"octogee-acme-coach":{"tools":{"allow":` + string(sharedAllow) + `,"deny":` + string(userDeny) + `,"fs":{"workspaceOnly":true}}}}}}`,
			want:   map[string]string{"tools": `{"alsoAllow":["browser"]}`},
			absent: []string{"agents.entries.octogee-acme-coach.tools"},
		},
		{
			name:   "custom tools.allow keeps its list and gains browser",
			meta:   `{"schemaVersion":2,"lastMigration":"lift-platform-host-code-lockdown"}`,
			config: `{"tools":{"allow":["read","write"]},"plugins":{"allow":["mattermost"],"entries":{}},"agents":{"entries":{"octogee-acme-coach":{}}}}`,
			want:   map[string]string{"tools": `{"allow":["read","write","browser"]}`},
		},
		{
			name: "v4 drifted fences lifted from the owner's agents only",
			meta: `{"schemaVersion":4,"lastMigration":"lift-user-project-agent-host-code-lockdown"}`,
			config: `{"agents":{"entries":{
				"octogee-acme-coach":{"tools":{"profile":"full","alsoAllow":["browser","computer","message"],"deny":["exec","process","subagents","terminal","automations"],"toolsBySender":{},"fs":{"workspaceOnly":true}}},
				"octogee-acme-proj-garden-coach":{"tools":{"deny":["exec","process","terminal","computer","nodes","file-transfer","ollama"],"profile":"minimal","exec":{"mode":"deny","host":"node"}}},
				"octogee-acme-proj-custom-coach":{"tools":{"profile":"full","deny":["browser"]}},
				"octogee-other-coach":{"tools":{"deny":["exec","process"],"fs":{"workspaceOnly":true}}}}}}`,
			want: map[string]string{
				"agents.entries.octogee-acme-proj-custom-coach.tools": `{"profile":"full","deny":["browser"]}`,
				"agents.entries.octogee-other-coach.tools":            `{"deny":["exec","process"],"fs":{"workspaceOnly":true}}`,
			},
			absent: []string{"agents.entries.octogee-acme-coach.tools", "agents.entries.octogee-acme-proj-garden-coach.tools"},
		},
		{
			name:   "pre-v2 drifted shared fence dropped whole",
			meta:   `{"schemaVersion":1,"lastMigration":"remove-mac-and-externalize-mattermost-tokens"}`,
			config: `{"agents":{"entries":{"octogee-acme-coach":{"tools":{"profile":"full","alsoAllow":["browser","computer","message"],"deny":["exec","process","subagents","terminal","automations"],"toolsBySender":{},"fs":{"workspaceOnly":true}}}}}}`,
			absent: []string{"agents.entries.octogee-acme-coach.tools"},
		},
		{
			name:   "explicit browser opt-out kept",
			meta:   `{"schemaVersion":2,"lastMigration":"lift-platform-host-code-lockdown"}`,
			config: `{"browser":{"enabled":false,"headless":false},"tools":{"profile":"coding","deny":["browser"],"alsoAllow":["isolated-tool"]},"plugins":{"allow":["mattermost"],"entries":{"browser":{"enabled":false}}}}`,
			want:   map[string]string{"": `{"browser":{"enabled":false,"headless":false},"tools":{"profile":"coding","deny":["browser"],"alsoAllow":["isolated-tool"]},"plugins":{"allow":["mattermost"],"entries":{"browser":{"enabled":false}}}}`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			openclawDir := filepath.Join(t.TempDir(), ".openclaw")
			lookup := writeValidIsolatedEnv(t, mkdirAll(t, openclawDir), "acme")
			repoDir := SystemConfigDir(openclawDir)
			configPath := filepath.Join(repoDir, OpenClawConfigFilename)
			writeJSONFile(t, configPath, decodeJSON(t, tc.config))
			writeJSONFile(t, filepath.Join(repoDir, SystemConfigMetadataFilename), decodeJSON(t, tc.meta))
			changed, err := ReconcileTrackedOpenClawConfig(configPath, openclawDir, lookup)
			if err != nil || !changed {
				t.Fatalf("changed=%v err=%v", changed, err)
			}
			migrated := any(readJSONFile(t, configPath))
			for path, raw := range tc.want {
				if got, ok := jsonAt(migrated, path); !ok || !JSONEqual(got, decodeJSON(t, raw)) {
					got, _ := json.Marshal(got)
					t.Errorf("%s = %s, want %s", path, got, raw)
				}
			}
			for _, path := range tc.absent {
				if _, ok := jsonAt(migrated, path); ok {
					t.Errorf("%s kept", path)
				}
			}
			if meta := readJSONFile(t, filepath.Join(repoDir, SystemConfigMetadataFilename)); !JSONEqual(map[string]any(meta), decodeJSON(t, cmp.Or(tc.metadata, liftedMetadata))) {
				t.Errorf("metadata=%v", meta)
			}
			if again, err := ReconcileTrackedOpenClawConfig(configPath, openclawDir, lookup); err != nil || again {
				t.Errorf("second pass changed=%v err=%v", again, err)
			}
		})
	}
}

func mkdirAll(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSystemConfigSchemaMigrationExternalizesLegacyTokensOnlyOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		meta    string
		adopted map[string]string
		pending string
	}{
		{name: "legacy config adopts the token into the file provider", adopted: map[string]string{"acme-coach": "legacy-coach-pat"}, pending: "legacy-mac"},
		{name: "after the one-time migration a plaintext token is dropped", meta: `{"schemaVersion":1,"lastMigration":"remove-mac-and-externalize-mattermost-tokens"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gitea := newFakeGitea(t)
			openclawDir := filepath.Join(t.TempDir(), ".openclaw")
			files := map[string]string{
				OpenClawConfigFilename:        `{"agents":{"list":[{"id":"octogee-acme-coach"}]},"channels":{"mattermost":{"accounts":{"acme-coach":{"botToken":"legacy-coach-pat","groupPolicy":"open"}}}}}` + "\n",
				SystemConfigGitignoreFilename: SystemConfigGitignore,
			}
			if tc.meta != "" {
				files[SystemConfigMetadataFilename] = tc.meta + "\n"
			}
			gitea.publish("acme", files, "legacy")
			repoDir := gitea.checkout(openclawDir, "acme")
			configPath := filepath.Join(repoDir, OpenClawConfigFilename)
			if result, err := RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, LookupEnv: gitea.env(openclawDir, nil)}); err != nil || !result.Restored {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			tracked, _ := os.ReadFile(configPath)
			if strings.Contains(string(tracked), "legacy-coach-pat") {
				t.Fatal("plaintext token kept in the tracked config")
			}
			ref, _ := jsonAt(any(readJSONFile(t, configPath)), "channels.mattermost.accounts.acme-coach.botToken")
			if !JSONEqual(ref, decodeJSON(t, `{"source":"file","provider":"octogee-mattermost","id":"/acme-coach"}`)) {
				t.Fatalf("botToken=%v", ref)
			}
			secrets, err := mmsecrets.ReadSecrets(openclawDir)
			if err != nil || len(secrets) != len(tc.adopted) || secrets["acme-coach"] != tc.adopted["acme-coach"] {
				t.Fatalf("secrets=%v err=%v", secrets, err)
			}
			meta := readJSONFile(t, filepath.Join(repoDir, SystemConfigMetadataFilename))
			if meta["schemaVersion"] != float64(5) || meta["lastMigration"] != "lift-builder-agent-shared-host-code-fence" || (meta["pendingStateCleanup"] != nil) != (tc.pending != "") {
				t.Fatalf("metadata=%v", meta)
			}
		})
	}
}

func TestSystemConfigSchemaMigrationWaitsForRepairedJSONBeforeRecordingItself(t *testing.T) {
	t.Parallel()
	openclawDir := filepath.Join(t.TempDir(), ".openclaw")
	lookup := writeValidIsolatedEnv(t, mkdirAll(t, openclawDir), "fixture")
	repoDir := SystemConfigDir(openclawDir)
	configPath := filepath.Join(repoDir, OpenClawConfigFilename)
	metaPath := filepath.Join(repoDir, SystemConfigMetadataFilename)
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, _ := ReconcileTrackedOpenClawConfig(configPath, openclawDir, lookup); changed {
		t.Fatal("invalid JSON reported as migrated")
	}
	if _, err := os.Stat(metaPath); !os.IsNotExist(err) {
		t.Fatal("migration recorded before the config was readable")
	}
	writeJSONFile(t, configPath, decodeJSON(t, `{"agents":{"list":[
		{"id":"octogee-ops-gw-alice","workspace":"/home/node/.openclaw/workspace/ops","identity":{"name":"Mac"}},
		{"id":"octogee-fixture-coach"}]},
		"channels":{"mattermost":{"accounts":{"fixture-coach":{"botToken":"user-pat"}}}}}`))
	changed, err := ReconcileTrackedOpenClawConfig(configPath, openclawDir, lookup)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	migrated := any(readJSONFile(t, configPath))
	if got, _ := jsonAt(migrated, "agents.list"); !JSONEqual(got, decodeJSON(t, `[{"id":"octogee-fixture-coach","default":true}]`)) {
		t.Fatalf("agents.list=%v", got)
	}
	if got, _ := jsonAt(migrated, "channels.mattermost.accounts.fixture-coach.botToken"); !JSONEqual(got, decodeJSON(t, `{"source":"file","provider":"octogee-mattermost","id":"/fixture-coach"}`)) {
		t.Fatalf("botToken=%v", got)
	}
	if meta := readJSONFile(t, metaPath); meta["schemaVersion"] != float64(CurrentSystemConfigSchemaVersion) {
		t.Fatalf("metadata=%v", meta)
	}
	if secrets, err := mmsecrets.ReadSecrets(openclawDir); err != nil || secrets["fixture-coach"] != "user-pat" || len(secrets) != 1 {
		t.Fatalf("secrets=%v err=%v", secrets, err)
	}
}
