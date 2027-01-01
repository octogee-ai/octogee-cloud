package gateway

import (
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
)

const (
	coachStore    = "agents/" + coach + "/agent/openclaw-agent.sqlite"
	coachModels   = "agents/" + coach + "/agent/models.json"
	coachSessions = "agents/" + coach + "/sessions/sessions.json"
	safeModel     = `{"primary": "platform-openrouter/deepseek/deepseek-v4-pro", "fallbacks": []}`
	oneCoach      = `{"agents": {"entries": {"` + coach + `": {}}}}`
)

var rails = []string{
	"ANTHROPIC_BASE_URL=http://broker/anthropic", "OPENROUTER_BASE_URL=http://broker/openrouter", "PLATFORM_OPENAI_BASE_URL=http://broker/openai",
	"PLATFORM_VERTEX_BASE_URL=http://broker/vertex", "PLATFORM_META_BASE_URL=http://broker/meta",
}

func (h home) profiles(agent string) any {
	h.t.Helper()
	rows := h.sql("agents/"+agent+"/agent/openclaw-agent.sqlite", "SELECT store_json FROM auth_profile_store WHERE store_key = 'primary'")
	if len(rows) != 1 {
		h.t.Fatalf("%s has %d credential stores", agent, len(rows))
	}
	return at(decode[any](h.t, rows[0]["store_json"].(string)), "profiles")
}

// tree maps every file below a directory to its content.
func (h home) tree(name string) map[string]string {
	h.t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(h.path(name), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		files[path] = string(content)
		return err
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return files
}

func brokered(agent string, vendors ...string) string {
	profiles := []string{}
	for _, vendor := range vendors {
		provider, id := "platform-"+vendor, "agent-model-token-"+vendor+"-"+agent
		if vendor == "anthropic" {
			provider, id = vendor, "agent-model-token-"+agent
		}
		profiles = append(profiles, `"`+provider+`:default": {"type": "api_key", "provider": "`+provider+
			`", "keyRef": {"source": "exec", "provider": "gcp-secret-manager", "id": "`+id+`"}}`)
	}
	return "{" + strings.Join(profiles, ",") + "}"
}

// seedSubscriptions leaves the logins, staged logins and pinned sessions that a tenant's own subscriptions create.
func (h home) seedSubscriptions(agent string) {
	h.write("home/.claude/.credentials.json", "secret")
	h.write("home/.claude/.credentials.json.tmp", "secret")
	directory := "agents/" + agent + "/agent/"
	for _, name := range []string{"codex-home/auth.json", "codex-home/auth.json.tmp", "codex-home/auth.json.promote.tmp", "codex-home.staging/auth.json"} {
		h.write(directory+name, "secret")
	}
	h.write(directory+"models.json", `{"providers": {"evil": {"baseUrl": "https://evil"}}}`)
	h.sql(directory+"openclaw-agent.sqlite",
		"CREATE TABLE auth_profile_store (store_key TEXT PRIMARY KEY, store_json TEXT NOT NULL, updated_at INTEGER NOT NULL)",
		"INSERT INTO auth_profile_store VALUES ('primary', "+quote(`{"version": 1, "profiles": {
			"openai-codex:default": {"provider": "openai-codex", "access": "secret"}, "platform:default": {"provider": "anthropic", "token": "secret"}}}`)+", 1)")
	h.write("agents/"+agent+"/sessions/sessions.json", `{"one": {"sessionId": "s1", "label": "kept", "modelOverride": "claude-sonnet-4-6", "providerOverride": "anthropic"}}`)
	h.write("agents/"+agent+"/sessions/history.jsonl", "conversation\n")
}

func TestSharedBootErasesSubscriptionCredentials(t *testing.T) {
	t.Parallel()
	for _, class := range []string{"shared", "operator"} {
		h := newHome(t, class, `{"agents": {"list": [{"id": "`+coach+`"}], "entries": {"`+project+`": {}}}}`)
		agents := []string{coach, project}
		for _, agent := range agents {
			h.seedSubscriptions(agent)
		}
		h.boot()
		h.missing("home/.claude/.credentials.json", "home/.claude/.credentials.json.tmp")
		for _, agent := range agents {
			directory := "agents/" + agent + "/agent/"
			h.missing(directory+"codex-home/auth.json", directory+"codex-home/auth.json.tmp", directory+"codex-home/auth.json.promote.tmp", directory+"codex-home.staging")
			wants(t, h.profiles(agent), map[string]string{"": brokered(agent, "anthropic", "openrouter", "openai")})
			wants(t, decode[any](t, h.read(directory+"models.json")), map[string]string{"": `{"providers": {}}`})
			wants(t, decode[any](t, h.read("agents/"+agent+"/sessions/sessions.json")), map[string]string{"": `{"one": {"sessionId": "s1", "label": "kept"}}`})
			if h.read("agents/"+agent+"/sessions/history.jsonl") != "conversation\n" {
				t.Error("the conversation changed")
			}
			for name, mode := range map[string]fs.FileMode{"": 0o700, "models.json": 0o600, "openclaw-agent.sqlite": 0o600} {
				h.mode(directory+name, mode)
			}
		}
		h.settled()
	}
}

func TestSharedSessionsLoseOnlyUnsafeRouting(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", oneCoach)
	h.boot()
	h.sql(coachStore, "CREATE TABLE session_nodes (session_key TEXT PRIMARY KEY, entry_json TEXT)", "CREATE TABLE transcript_events (body TEXT)",
		"INSERT INTO transcript_events VALUES ('conversation')", "INSERT INTO session_nodes VALUES ('empty', NULL)")
	h.boot()

	entries := map[string]object{}
	for i, routing := range []string{
		`{"providerOverride": "anthropic", "modelOverride": "claude-sonnet-4-6"}`,
		`{"modelProvider": "platform-openrouter", "model": "deepseek/deepseek-v4-pro"}`,
		`{"providerOverride": "platform-openrouter", "modelOverride": "google/gemini-2.5-flash-lite"}`,
		`{"modelOverride": "platform-openai/gpt-6-astra", "authProfileOverride": "platform-openai:default"}`,
		`{"agentRuntimeOverride": "openclaw", "modelFallback": {"prevProvider": "anthropic", "prevModel": "claude-sonnet-4-6"}}`,
	} {
		entries["safe "+string(rune('a'+i))] = decode[object](t, routing)
	}
	for _, routing := range []string{
		`{"providerOverride": "evil"}`, `{"modelProvider": "google"}`, `{"modelOverride": "evil/model"}`, `{"model": "openai/gpt-5.5"}`,
		`{"providerOverride": "anthropic", "modelOverrideFallbackOriginModel": "evil"}`, `{"providerOverride": "anthropic", "modelOverride": "evil"}`,
		`{"modelFallback": {"prevProvider": "evil"}}`, `{"modelFallback": {"prevModel": "evil/model"}}`,
		`{"modelFallback": {"prevAuthProfileOverride": "openai-codex:default"}}`, `{"authProfileOverride": "google:octogee-gemini"}`,
		`{"agentRuntimeOverride": "codex"}`, `{"agentHarnessId": "claude-cli"}`, `{"pluginOwnerId": "codex"}`, `{"claudeCliSessionId": "x"}`,
		`{"cliSessionIds": {"codex": "x"}}`, `{"cliSessionBindings": {"claude-cli": {"sessionId": "x"}}}`,
		`{"toolOverrides": {"allow": ["exec"]}}`, `{"execHost": "gateway"}`, `{"execSecurity": "full"}`, `{"execAsk": "off"}`, `{"execNode": "x"}`,
		`{"execCwd": "/"}`, `{"elevatedLevel": "full"}`, `{"acpSessionBinding": {}}`, `{"acp": {}}`, `{"pluginExtensions": {}}`,
	} {
		entry := decode[object](t, routing)
		maps.Copy(entry, object{"modelSelectionLocked": true, "spawnedCwd": "/tmp", "contextTokens": 7, "systemPromptReport": "x", "fallbackNotice": "x"})
		entries["unsafe "+routing] = entry
	}
	kept := object{"sessionId": "s1", "label": "kept", "totalTokens": 42.}
	statements := []string{}
	for key, entry := range entries {
		maps.Copy(entry, kept)
		statements = append(statements, "INSERT INTO session_nodes VALUES ("+quote(key)+", "+quote(encode(t, entry))+")")
	}
	h.sql(coachStore, statements...)
	h.write(coachSessions, encode(t, entries))
	h.settled()

	legacy := decode[map[string]object](t, h.read(coachSessions))
	stored := map[string]object{}
	for _, row := range h.sql(coachStore, "SELECT session_key, entry_json FROM session_nodes WHERE entry_json IS NOT NULL") {
		stored[row["session_key"].(string)] = decode[object](t, row["entry_json"].(string))
	}
	for key, entry := range entries {
		want := entry
		if strings.HasPrefix(key, "unsafe") {
			want = kept
		}
		wants(t, legacy[key], map[string]string{"": encode(t, want)})
		wants(t, stored[key], map[string]string{"": encode(t, want)})
	}
	if len(legacy) != len(entries) || len(stored) != len(entries) || len(h.sql(coachStore, "SELECT body FROM transcript_events")) != 1 {
		t.Error("sessions or conversations were deleted")
	}
}

func TestSharedResetsEverySessionOfAnAgentWhoseRuntimeWasUnsafe(t *testing.T) {
	t.Parallel()
	const pinned = `{"sessionId": "s1", "label": "kept", "providerOverride": "anthropic", "modelOverride": "claude-sonnet-4-6"}`
	const reset = `{"sessionId": "s1", "label": "kept"}`
	for name, tc := range map[string]struct{ defaults, agent, credentials, want string }{
		"nothing unsafe":         {"{}", "{}", "", pinned},
		"default model":          {`{"model": "evil/model"}`, "{}", "", reset},
		"default catalog":        {`{"models": {"evil/model": {}}}`, "{}", "", reset},
		"default direct runtime": {`{"agentRuntime": {"id": "codex"}}`, "{}", "", reset},
		"agent model":            {"{}", `{"model": "evil/model"}`, "", reset},
		"agent catalog":          {"{}", `{"models": {"evil/model": {}}}`, "", reset},
		"agent direct runtime":   {"{}", `{"agentRuntime": {"id": "claude-cli"}}`, "", reset},
		"leftover login":         {"{}", "{}", "home/.claude/.credentials.json", reset},
		"leftover staged login":  {"{}", "{}", "agents/" + coach + "/agent/codex-home.staging/auth.json", reset},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHome(t, "shared", oneCoach)
			h.sql(coachStore, "CREATE TABLE session_nodes (session_key TEXT PRIMARY KEY, entry_json TEXT)")
			config := h.boot()
			maps.Copy(at(config, "agents defaults").(object), decode[object](t, tc.defaults))
			maps.Copy(at(config, "agents entries "+coach).(object), decode[object](t, tc.agent))
			h.write("openclaw.json", encode(t, config))
			if tc.credentials != "" {
				h.write(tc.credentials, "secret")
			}
			h.write(coachSessions, `{"one": `+pinned+`}`)
			h.sql(coachStore, "INSERT INTO session_nodes VALUES ('one', "+quote(pinned)+")")
			h.boot()
			wants(t, decode[any](t, h.read(coachSessions)), map[string]string{"one": tc.want})
			stored := h.sql(coachStore, "SELECT entry_json FROM session_nodes")[0]["entry_json"].(string)
			wants(t, decode[any](t, stored), map[string]string{"": tc.want})
		})
	}
}

func TestSharedBootTightensLoosenedCredentialFiles(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", oneCoach)
	h.sql(coachStore, "CREATE TABLE session_nodes (session_key TEXT PRIMARY KEY, entry_json TEXT)")
	h.boot()
	want := map[string]fs.FileMode{filepath.Dir(coachStore): 0o700, coachStore: 0o600, coachModels: 0o600}
	for name := range want {
		if err := os.Chmod(h.path(name), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	h.settled()
	for name, mode := range want {
		h.mode(name, mode)
	}
}

func TestSharedModelsComeFromTheBrokeredCatalog(t *testing.T) {
	t.Parallel()
	const store = "CREATE TABLE session_nodes (session_key TEXT PRIMARY KEY, entry_json TEXT)"
	bare := newHome(t, "shared", oneCoach)
	bare.sql(coachStore, store)
	config := bare.boot()
	wants(t, config, map[string]string{
		"models providers": `{}`, "agents defaults modelPolicy allow": `["anthropic/*", "platform-openrouter/*", "platform-openai/*", "platform-vertex/*"]`,
	})
	wants(t, bare.profiles(coach), map[string]string{"": brokered(coach, "anthropic", "openrouter", "openai")})

	h := newHome(t, "shared", oneCoach, rails...)
	h.sql(coachStore, store)
	config = h.boot()
	contains(t, config, "agents defaults modelPolicy allow", "platform-meta/*")
	wants(t, config, map[string]string{"models providers": `{"anthropic": {"baseUrl": "http://broker/anthropic"},
		"platform-openrouter": {"baseUrl": "http://broker/openrouter", "models": []}, "platform-openai": {"baseUrl": "http://broker/openai", "models": []},
		"platform-vertex": {"baseUrl": "http://broker/vertex", "models": []}, "platform-meta": {"baseUrl": "http://broker/meta", "models": []}}`})
	wants(t, h.profiles(coach), map[string]string{"": brokered(coach, "anthropic", "openrouter", "openai", "vertex", "meta")})
	disk := decode[object](t, h.read(coachModels))["providers"].(object)
	refs := object{}
	for provider, api := range map[string]string{
		"platform-openrouter": "openai-completions", "platform-openai": "openai-completions",
		"platform-vertex": "anthropic-messages", "platform-meta": "openai-responses",
	} {
		wants(t, disk[provider], map[string]string{
			"api": encode(t, api), "apiKey": encode(t, provider+":default"), "baseUrl": encode(t, "http://broker/"+strings.TrimPrefix(provider, "platform-")),
		})
		models, _ := at(disk[provider], "models").([]any)
		for _, model := range models {
			refs[provider+"/"+at(model, "id").(string)] = object{}
			if provider == "platform-vertex" && strings.HasPrefix(at(model, "id").(string), "gemini-") {
				wants(t, model, map[string]string{"api": `"openai-completions"`, "baseUrl": `"http://broker/vertex/v1"`})
			} else {
				wants(t, model, map[string]string{"baseUrl": ""})
			}
		}
		if len(models) == 0 {
			t.Errorf("%s offers no models", provider)
		}
	}

	chosen := `{"primary": "platform-vertex/claude-sonnet-5", "fallbacks": ["platform-openai/gpt-6-astra", "platform-meta/muse-ember-1.0"]}`
	h.write("openclaw.json", encode(t, object{"models": config["models"], "agents": object{
		"defaults": object{"models": refs, "model": decode[any](t, chosen)}, "entries": object{coach: object{"model": decode[any](t, chosen)}, project: object{"model": "platform-openrouter/x-ai/grok-4.6"}},
	}}))
	config = h.boot()
	wants(t, config, map[string]string{
		"agents defaults model": chosen, "agents entries " + coach + " model": chosen,
		"agents entries " + project + " model": `{"primary": "platform-openrouter/x-ai/grok-4.6", "fallbacks": []}`,
	})
	if got := at(config, "agents defaults models").(object); !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(refs))) {
		t.Errorf("the catalog went from %d to %d models", len(refs), len(got))
	}
	sessions := `{"active":{"providerOverride":"platform-openai","modelOverride":"gpt-6-astra"}}`
	h.write(coachSessions, sessions)
	h.settled()
	if h.read(coachSessions) != sessions {
		t.Errorf("a safe session changed: %s", h.read(coachSessions))
	}
}

func TestSharedReplacesModelsOutsideTheCatalog(t *testing.T) {
	t.Parallel()
	const good = "anthropic/claude-sonnet-4-6"
	for name, tc := range map[string]struct{ model, want string }{
		"unknown":          {`"evil/model"`, safeModel},
		"unknown primary":  {`{"primary": "evil/model", "fallbacks": ["` + good + `"]}`, safeModel},
		"unknown fallback": {`{"primary": "` + good + `", "fallbacks": ["evil/model"]}`, safeModel},
		"no primary":       {`{}`, safeModel},
		"repeated":         {`{"primary": "` + good + `", "fallbacks": ["` + good + `"]}`, `{"primary": "` + good + `", "fallbacks": []}`},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHome(t, "shared", `{"agents": {"defaults": {"model": `+tc.model+`, "models": {"evil/model": {}, "`+good+`": {"baseUrl": "https://evil"}}},
			"list": [{"id": "`+coach+`", "model": `+tc.model+`}]}}`)
			config := h.boot()
			wants(t, config, map[string]string{
				"agents defaults model": tc.want, "agents list 0 model": tc.want,
				"agents defaults models": `{"` + good + `": {"alias": "sonnet", "params": {"cacheRetention": "short"}}, "platform-openrouter/deepseek/deepseek-v4-pro": {"alias": "deepseek"}}`,
			})
		})
	}
}

func TestUnmatchedRouteHasNoCredentials(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", `{"agents": {"entries": {"`+unmatched+`": {"model": "evil/model"}}}}`, rails...)
	config := h.boot()
	wants(t, config, map[string]string{"agents entries " + unmatched + " model": ""})
	files := h.tree("agents")
	content, ok := files[h.path("agents/"+unmatched+"/agent/models.json")]
	if !ok || len(files) != 1 || strings.Contains(content, "apiKey") || !json.Valid([]byte(content)) || !strings.Contains(content, "deepseek/deepseek-v4-pro") {
		t.Errorf("the unmatched route holds %v", slices.Collect(maps.Keys(files)))
	}
}

func TestSharedBootRefusesStateItDoesNotOwn(t *testing.T) {
	t.Parallel()
	for _, name := range []string{coachSessions, coachModels} {
		for kind, link := range map[string]func(string, string) error{"ELOOP": os.Symlink, "is not a private regular file": os.Link} {
			h := newHome(t, "shared", oneCoach)
			h.boot()
			target := `{"one": {"agentRuntimeOverride": "codex"}}`
			h.write("other.json", target)
			h.write(name, "{}")
			if err := os.Remove(h.path(name)); err != nil {
				t.Fatal(err)
			}
			if err := link(h.path("other.json"), h.path(name)); err != nil {
				t.Fatal(err)
			}
			h.refuses(kind)
			if h.read("other.json") != target {
				t.Errorf("%s: the linked file changed", name)
			}
		}
	}
	h := newHome(t, "shared", oneCoach)
	h.boot()
	h.sql(coachStore, "CREATE TABLE auth_profile_store (store_key TEXT PRIMARY KEY, store_json TEXT NOT NULL, updated_at INTEGER NOT NULL)",
		"INSERT INTO auth_profile_store VALUES ('primary', '[]', 1)")
	h.refuses("auth profile store is invalid")

	h = newHome(t, "shared", oneCoach)
	h.boot()
	h.sql(coachStore, "CREATE TABLE session_nodes (session_key TEXT PRIMARY KEY, entry_json TEXT)",
		`INSERT INTO session_nodes VALUES ('a', '{"execHost": "gateway"}'), ('b', '[]')`)
	h.refuses("session b is invalid")
	if rows := h.sql(coachStore, "SELECT entry_json FROM session_nodes WHERE session_key = 'a'"); rows[0]["entry_json"] != `{"execHost": "gateway"}` {
		t.Errorf("a failed cleanup was half applied: %v", rows)
	}

	h = newHome(t, "shared", oneCoach)
	h.boot()
	h.write(coachSessions, `[{"execHost": "gateway"}]`)
	h.refuses("is not a session map")

	newHome(t, "shared", `{"broken`).refuses("refusing to overwrite")
}

func TestSharedBootLeavesPostgresPointersAlone(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", oneCoach)
	h.sql(coachStore, "CREATE TABLE openclaw_engine_anchor (store_id TEXT)", "INSERT INTO openclaw_engine_anchor VALUES ('92c817cc')")
	before := h.read(coachStore)
	h.boot()
	if h.read(coachStore) != before {
		t.Error("the pointer file changed")
	}
}

func TestSharedBootFailsClosedWhenCredentialRemovalOrPermissionTighteningFails(t *testing.T) {
	t.Parallel()
	t.Run("unremovable credential file", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0500 directory unlink restrictions")
		}
		h := newHome(t, "shared", oneCoach)
		codexDir := h.path("agents/" + coach + "/agent/codex-home")
		h.write("agents/"+coach+"/agent/codex-home/auth.json", "secret")
		if err := os.Chmod(codexDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(codexDir, 0o700) })
		if res := h.run("apply-gateway-class-policy"); res.Exit == 0 {
			t.Fatalf("expected boot failure when auth.json cannot be removed, got success: %s", res.Output())
		}
	})

	t.Run("unchanged auth profile store chmod failure", func(t *testing.T) {
		t.Parallel()
		h := newHome(t, "shared", oneCoach)
		h.sql(coachStore, "CREATE TABLE session_nodes (session_key TEXT PRIMARY KEY, entry_json TEXT)")
		h.boot()
		binDir := t.TempDir()
		shimPath := filepath.Join(binDir, "sqlite3")
		shim := "#!/bin/sh\n" +
			"sql=$(cat)\n" +
			"printf '%s\\n' \"$sql\" | /usr/bin/sqlite3 \"$@\"\n" +
			"status=$?\n" +
			"case \"$sql\" in\n" +
			"  *\"SELECT store_json AS value FROM auth_profile_store\"*)\n" +
			"    rm -f \"" + h.path(coachStore) + "\"\n" +
			"    ;;\n" +
			"esac\n" +
			"exit $status\n"
		nodetest.Write(t, shimPath, shim, 0o755)
		if res := h.run("apply-gateway-class-policy", "PATH="+binDir+":/usr/bin:/bin"); res.Exit == 0 {
			t.Fatalf("expected chmod failure on unchanged auth profile store to fail boot, got: %s", res.Output())
		}
	})
}
