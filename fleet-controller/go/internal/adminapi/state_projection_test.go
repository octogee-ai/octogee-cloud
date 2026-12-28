package adminapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPostgresProjectorFeed(t *testing.T) {
	db := postgresAdminFixture(t)
	ctx := t.Context()
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Pool().Exec(ctx, strings.ReplaceAll(sql, "$schema", db.Schema())); err != nil {
			t.Fatal(err)
		}
	}
	exec(`
INSERT INTO $schema.workspaces(slug,id,owner_uid,owner_active,git_owner,channel_host_team_id) VALUES ('acme','id1','u1',true,'org','team'),('other','id2','u1',false,null,null);
INSERT INTO $schema.workspace_members(workspace_slug,uid,role,channel_host_user_id) VALUES ('acme','u1','owner','human'),('other','u1','member',null);
INSERT INTO $schema.workspace_projects(workspace_slug,project_slug,owner_uid,git_repo) VALUES ('acme','proj','u1','repo'),('other','proj','u1',null);
INSERT INTO $schema.workspace_project_members(workspace_slug,project_slug,uid,role,joined_at) VALUES ('acme','proj','u1','owner',12);
INSERT INTO $schema.workspace_channels(workspace_slug,project_slug,channel_id,kind,channel_host_channel_id) VALUES ('acme','','general','public','one'),('acme','proj','general','public','two');
INSERT INTO $schema.user_agent_identities(uid) VALUES ('u1');
INSERT INTO $schema.channel_identities(channel_provider,channel_installation,external_user_id,owner_kind,owner_id) VALUES ('managed','default','agent','agent','u1'),('managed','external','other','agent','u1');
`)
	feed := NewStateChangeFeed(db, func(s string) { t.Log(s) }, StateChangeFeedOptions{})
	defer feed.Close()
	read := func(after string) StateChangesResponse {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/state-changes?aggregates="+strings.Join(stateChangeAggregates, ",")+"&after="+url.QueryEscape(after), nil)
		handleStateChanges(feed)(w, r)
		if w.Code != 200 {
			t.Fatalf("state-changes status %d", w.Code)
		}
		var resp StateChangesResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	page := read("")
	rows := map[string]map[string]any{}
	for _, item := range page.Items {
		rows[item.Aggregate+"/"+item.Key], _ = item.Value.(map[string]any)
	}
	check := func(key, field string, want any) {
		t.Helper()
		if rows[key][field] != want {
			t.Errorf("%s.%s got %v, want %v", key, field, rows[key][field], want)
		}
	}
	check("workspaces/acme", "ownerActive", true)
	check("workspaces/other", "ownerActive", false)
	check("workspaces/acme", "ownerUid", "u1")
	check("workspaces/acme", "mattermostTeamId", "team")
	check("workspaces/acme", "giteaOrgName", "org")
	check("workspaceMembers/acme/u1", "mattermostUserId", "human")
	check("workspaceMembers/other/u1", "workspaceSlug", "other")
	check("workspaceProjects/acme/proj", "giteaRepoName", "repo")
	check("workspaceProjects/other/proj", "projectSlug", "proj")
	check("workspaceProjectMembers/acme/proj/u1", "joinedAt", float64(12))
	check("workspaceChannels/acme/general", "mattermostChannelId", "one")
	check("workspaceChannels/acme/proj/general", "mattermostChannelId", "two")
	check("agentIdentities/u1", "mattermostUserId", "agent")
	builder := rows["builders/u1"]
	p, _ := builder["provisioning"].(map[string]any)
	if p["startedAt"] != float64(1000) || builder["provisioning_started_at"] != nil {
		t.Error("builder provisioning wire shape")
	}
	if t.Failed() {
		return
	}
	exec(`UPDATE $schema.workspaces SET owner_active=false WHERE slug='acme';DELETE FROM $schema.workspace_members WHERE workspace_slug='other';UPDATE $schema.users SET provisioning_started_at=2000 WHERE uid='u1';`)
	var owner, removed, updated bool
	// Other tests share this server, and the feed waits for their open transactions.
	for until := time.Now().Add(time.Minute); time.Now().Before(until); time.Sleep(25 * time.Millisecond) {
		page = read(*page.NextCursor)
		for _, item := range page.Items {
			m, _ := item.Value.(map[string]any)
			switch item.Aggregate + "/" + item.Key {
			case "workspaces/acme":
				owner = m["ownerActive"] == false
			case "workspaceMembers/other/u1":
				removed = item.Deleted
			case "builders/u1":
				p, _ := m["provisioning"].(map[string]any)
				updated = p["startedAt"] == float64(2000)
			}
		}
		if owner && removed && updated {
			return
		}
	}
	t.Errorf("change feed owner=%v removal=%v builder=%v", owner, removed, updated)
}
