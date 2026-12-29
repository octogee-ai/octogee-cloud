package usersnapshot

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

func TestPostgresLoadProjectsOneUsersRuntime(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	type rec = map[string]any
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-user-snapshot-test")
	check(err)
	defer pool.Close()
	const schema = "go_user_snapshot"
	_, err = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	check(err)
	defer func() { _, _ = pool.Exec(t.Context(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE") }()
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema})
	check(err)
	encryptor, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	check(err)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema, Encryptor: encryptor})

	const gateway = "shared-a"
	check(db.Gateways.CreateRoot(ctx, rec{
		"gatewayId": gateway, "createdAt": 1, "createdBy": "ci", "updatedAt": 1, "updatedBy": "ci", "latestRelease": 0, "desiredRelease": 0,
		"desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
	}))
	for _, uid := range []string{"alice", "bob"} {
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	}
	if _, err := Load(ctx, db, "alice", gateway); err == nil {
		t.Error("built a snapshot for a user without a slug")
	}
	check(db.Users.Admit(ctx, "alice", platformstate.AdmitUserInput{Slug: "alice", CreatedAt: 1, ProvisioningStartedAt: 1}))
	check(db.Workspaces.Put(ctx, rec{"slug": "alice", "id": "ws", "ownerUid": "alice"}))

	const copyID, commit = "0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef01234567"
	for slug, fields := range map[string]rec{
		"live":    {"agent": rec{"status": "ready", "activationId": "a1", "kickoff": rec{"status": "pending"}}, "giteaRepoName": "live", "giteaRepoId": 7},
		"shelved": {"agent": rec{"status": "ready"}, "status": "archived"},
		"paused":  {"agent": rec{"status": "ready"}, "commercialLifecycleStatus": "archived"},
		"settled": {"agent": rec{"status": "ready"}, "status": "archived"},
		"plain":   {},
		"guest":   {"ownerUid": "bob", "agent": rec{"status": "ready"}, "status": "archived"},
		"github": {"giteaRepoName": "github", "giteaRepoId": 9, "repoSource": rec{"provider": "github", "owner": "o", "repo": "r",
			"workingCopy": rec{"id": copyID, "ready": true, "repositoryId": 5, "baseBranch": "main", "baseCommit": commit}}},
	} {
		project := rec{"workspaceSlug": "alice", "projectSlug": slug, "ownerUid": "alice"}
		for key, value := range fields {
			project[key] = value
		}
		check(db.Workspaces.PutProject(ctx, project))
	}
	bot := "bot"
	for _, project := range []string{"live", "shelved", "paused", "gone"} {
		check(db.Secrets.Put(ctx, "alice", platformstate.UserSecret{SecretID: platformstate.ProjectAgentSecretPrefix + project, PersonalToken: "token-" + project, MattermostUserID: &bot}))
	}
	check(db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice"}, rec{"channelId": "general", "kind": "general", "mattermostChannelId": "room"}))
	live := "live"
	check(db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &live}, rec{"channelId": "general", "kind": "default", "mattermostChannelId": "live-room"}))
	check(db.Secrets.PutModelCredential(ctx, platformstate.ModelCredentialRecord{UID: "alice", Provider: "openai", Mode: "api_key", Status: "active", ReasonCode: "ok", SecretName: "key", AddedAt: 1}))
	check(db.Users.PinSubscriptionModel(ctx, "alice", []string{"coach"}, "openai/gpt", false, 1))

	load := func() rec {
		t.Helper()
		snapshot, err := Load(ctx, db, "alice", gateway)
		check(err)
		raw, err := json.Marshal(snapshot)
		check(err)
		if strings.Contains(string(raw), "bob") {
			t.Error("the snapshot names another user")
		}
		var out rec
		check(json.Unmarshal(raw, &out))
		return out
	}
	by := func(rows any, key string) map[string]rec {
		out := map[string]rec{}
		list, _ := rows.([]any)
		for _, row := range list {
			id, _ := row.(rec)[key].(string)
			out[id] = row.(rec)
		}
		return out
	}
	want := func(name string, got, expected any) {
		t.Helper()
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("%s = %#v, want %#v", name, got, expected)
		}
	}

	snapshot := load()
	agents := by(snapshot["projectAgents"], "projectId")
	want("agents", len(agents), 4)
	want("the running agent", []any{agents["live"]["enabled"], agents["live"]["token"], agents["live"]["activationId"], agents["live"]["deliveryPending"]}, []any{true, "token-live", "a1", true})
	for _, project := range []string{"shelved", "paused", "gone"} {
		want("retiring "+project, []any{agents[project]["enabled"], agents[project]["token"]}, []any{false, "token-" + project})
	}
	want("archived projects", snapshot["archivedProjectIds"], []any{"paused", "settled", "shelved"})
	want("channels", by(snapshot["channels"], "channelId"), map[string]rec{
		"room":      {"channelId": "room", "scope": "workspace", "kind": "general"},
		"live-room": {"channelId": "live-room", "scope": "project", "kind": "default", "projectId": "live"},
	})
	checkouts := by(snapshot["projects"], "projectSlug")
	want("the bound checkout", []any{checkouts["live"]["giteaRepoName"], checkouts["live"]["giteaRepoId"]}, []any{"live", 7.0})
	want("the checkpoint checkout", []any{checkouts["github"]["giteaRepoName"], checkouts["github"]["giteaRepoId"]}, []any{"github_checkpoint_" + copyID, nil})
	want("the owner name", snapshot["ownerName"], "alice")
	picks := rec{"coach": rec{"primary": "openai/gpt", "fallbacks": []any{}}}
	want("an inactive credential", []any{snapshot["byotActive"], snapshot["systemConfig"]}, []any{false, rec{"agentModels": picks}})

	url := "https://models.example"
	check(db.Secrets.PutModelCredential(ctx, platformstate.ModelCredentialRecord{UID: "alice", Active: true, Provider: "openai", BaseURL: &url, Mode: "api_key", Status: "active", ReasonCode: "ok", SecretName: "key", AddedAt: 1}))
	snapshot = load()
	want("an active credential", []any{snapshot["byotActive"], snapshot["systemConfig"]}, []any{true, rec{"agentModels": picks, "byot": rec{"provider": "openai", "baseUrl": url}}})
}
