package internalroutes

import (
	"context"
	"net/http"
	"os"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresRawProjectMemberDeletionRevokesTrackedAccess(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-project-member-removal-test")
	must(err)
	defer pool.Close()
	schema := randomPlatformID("member_removal_test_")
	defer func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "go-ci-target"})
	must(err)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "u1", "ownerActive": true, "mattermostTeamId": "team1", "giteaOrgName": "alice"}))
	_, err = pool.Exec(ctx, "UPDATE "+schema+".workspaces SET channel_host_team_id='team1' WHERE slug='alice'")
	must(err)
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "ownerUid": "u1", "ownerActive": true, "giteaRepoName": "app", "visibility": "private", "provisioningState": "active"}))
	for _, uid := range []string{"u2", "u3"} {
		must(db.Workspaces.PutProjectMember(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "uid": uid, "role": "member", "joinedAt": 500}))
	}
	_, err = pool.Exec(ctx, "INSERT INTO "+schema+".project_membership_teams(team_id,chat_user_id,manage_team) VALUES('team1','user1',true)")
	must(err)
	_, err = pool.Exec(ctx, "INSERT INTO "+schema+".project_membership_grants(workspace_slug,project_slug,uid,id,chat_user_id,team_id,channel_id,repo,repo_id,git_username,manage_chat,manage_git) VALUES('alice','app','u2','grant','user1','team1','channel1','app','8','ws-bob',true,true)")
	must(err)

	var mu sync.Mutex
	access := map[string]bool{"git": true, "channel": true, "team": true}
	var calls []string
	failChannelRemoval := true
	transport := rtFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		call := r.Method + " " + r.URL.Path
		calls = append(calls, call)
		present := func(key string, body string) (*http.Response, error) {
			if !access[key] {
				return projectResponse(404, "{}"), nil
			}
			return projectResponse(200, body), nil
		}
		switch call {
		case "GET /api/v1/repos/alice/app":
			return projectResponse(200, `{"name":"app","id":8,"owner":{"login":"alice"},"full_name":"alice/app"}`), nil
		case "GET /api/v1/repos/alice/app/collaborators/ws-bob":
			if !access["git"] {
				return projectResponse(404, "{}"), nil
			}
			return projectResponse(204, ""), nil
		case "GET /api/v1/repos/alice/app/collaborators/ws-bob/permission":
			return present("git", `{"permission":"write"}`)
		case "DELETE /api/v1/repos/alice/app/collaborators/ws-bob":
			access["git"] = false
		case "GET /api/v4/channels/channel1":
			return projectResponse(200, `{"id":"channel1","name":"alice-proj-app-general","team_id":"team1","type":"P","delete_at":0}`), nil
		case "GET /api/v4/channels/channel1/members/user1":
			return present("channel", `{"channel_id":"channel1","user_id":"user1"}`)
		case "DELETE /api/v4/channels/channel1/members/user1":
			if failChannelRemoval {
				failChannelRemoval = false
				return projectResponse(500, "{}"), nil
			}
			access["channel"] = false
		case "GET /api/v4/teams/team1/members/user1":
			return present("team", `{"team_id":"team1","user_id":"user1","roles":"team_user","delete_at":0}`)
		case "GET /api/v4/users/user1/teams/team1/channels":
			return projectResponse(200, `[]`), nil
		case "DELETE /api/v4/teams/team1/members/user1":
			if access["channel"] {
				t.Error("team membership removed before the project channel")
			}
			access["team"] = false
		default:
			t.Errorf("unexpected host request %s", call)
			return projectResponse(502, "{}"), nil
		}
		return projectResponse(200, "{}"), nil
	})
	client := &http.Client{Transport: transport}
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: "https://gitea.test/api/v1", HTTPClient: client, Token: func() string { return "fixture" }})
	must(err)
	chat := hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: "https://chat.test", AdminToken: "fixture", HTTPClient: client})
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, GitHost: git, ChatHost: chat})
	withoutGit := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: &FullPlatformStateAdapter{Store: db}, ChatHost: chat})
	member := func(uid string) bool {
		t.Helper()
		members, err := db.Workspaces.ListProjectMembers(ctx, "alice", "app", "")
		must(err)
		for _, m := range members {
			if m.UID == uid {
				return true
			}
		}
		return false
	}
	count := func(table string) int {
		t.Helper()
		var n int
		must(pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+"."+table).Scan(&n))
		return n
	}

	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app/members/u3", ""); r.Code != 204 {
		t.Fatalf("untracked member delete returned %d %s", r.Code, r.Body)
	}
	if member("u3") || len(calls) != 0 {
		t.Fatalf("untracked member left behind or host touched: member=%t calls=%v", member("u3"), calls)
	}

	if r := productCall(withoutGit, "DELETE", "/workspaces/alice/projects/app/members/u2", ""); r.Code != 502 || len(calls) != 0 {
		t.Fatalf("revoke without a git host returned %d %s calls=%v", r.Code, r.Body, calls)
	}
	if !member("u2") || count("project_membership_grants") != 1 {
		t.Fatalf("records dropped without a git host: member=%t grants=%d", member("u2"), count("project_membership_grants"))
	}

	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app/members/u2", ""); r.Code != 502 {
		t.Fatalf("failed channel revoke returned %d %s", r.Code, r.Body)
	}
	if !access["channel"] || !access["team"] || !member("u2") || count("project_membership_grants") != 1 || count("project_membership_teams") != 1 {
		t.Fatalf("partial revoke dropped records: access=%v member=%t grants=%d teams=%d", access, member("u2"), count("project_membership_grants"), count("project_membership_teams"))
	}

	if r := productCall(h, "DELETE", "/workspaces/alice/projects/app/members/u2", ""); r.Code != 204 {
		t.Fatalf("tracked member delete retry returned %d %s", r.Code, r.Body)
	}
	if access["git"] || access["channel"] || access["team"] {
		t.Fatalf("tracked access survived the member deletion: %v after %v", access, calls)
	}
	if member("u2") || count("project_membership_grants") != 0 || count("project_membership_teams") != 0 {
		t.Fatalf("records left: member=%t grants=%d teams=%d", member("u2"), count("project_membership_grants"), count("project_membership_teams"))
	}
}
