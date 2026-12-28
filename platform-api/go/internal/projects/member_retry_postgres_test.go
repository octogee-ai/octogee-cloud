package projects

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	grantRepository = "PUT /api/v1/repos/alice/demo/collaborators/ws-bob"
	leaveChannel    = "DELETE /api/v4/channels/room/members/mm-bob"
	leaveTeam       = "DELETE /api/v4/teams/team/members/mm-bob"
)

func retryFixture(t *testing.T) *teamMembershipFixture {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	t.Setenv("PROJECT_HOME_ENABLED", "true")
	return newTeamMembershipFixture(t)
}

// reportAgent changes the project the way a gateway does when its agent starts.
func (f *teamMembershipFixture) reportAgent(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := f.db.Transaction(ctx, platformstate.TransactionOptions{Label: "agent-report"}, func(tx *platformstate.Store) error {
		p, err := tx.Workspaces.GetProject(ctx, "alice", "demo")
		if err != nil {
			return err
		}
		return tx.Workspaces.PatchProject(ctx, "alice", "demo", map[string]any{"agent": map[string]any{"status": "ready"}}, p.Revision)
	}); err != nil {
		t.Error(err)
	}
}

func (f *teamMembershipFixture) during(act func(request string)) {
	f.host.mu.Lock()
	defer f.host.mu.Unlock()
	f.host.during = act
}

func (f *teamMembershipFixture) once(request string, act func()) {
	f.during(func(got string) {
		if got == request {
			f.during(nil)
			act()
		}
	})
}

func (f *teamMembershipFixture) requireAccess(t *testing.T, want bool) {
	t.Helper()
	ctx := context.Background()
	p, err := f.db.Workspaces.GetProject(ctx, "alice", "demo")
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.db.Pool().QueryRow(ctx, "SELECT member_count FROM "+f.schema+".workspace_projects WHERE project_slug='demo'").Scan(&count); err != nil {
		t.Fatal(err)
	}
	rows := 0
	if want {
		rows = 1
	}
	members, grants, teams := f.rows(t, "workspace_project_members"), f.rows(t, "project_membership_grants"), f.rows(t, "project_membership_teams")
	if f.host.team != want || f.host.chat != want || f.host.git != want || members != rows || grants != rows || teams != rows || count != rows+1 {
		t.Fatalf("want access %t: team=%t chat=%t git=%t members=%d grants=%d teams=%d count=%d", want, f.host.team, f.host.chat, f.host.git, members, grants, teams, count)
	}
	if p.Agent["status"] != "ready" {
		t.Fatalf("the agent report was lost: %v", p.Agent)
	}
}

func (f *teamMembershipFixture) waitForLocks(t *testing.T, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	for waiting := 0; waiting < want; time.Sleep(5 * time.Millisecond) {
		if err := f.db.Pool().QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%'||$1||'%'", f.schema).Scan(&waiting); err != nil {
			t.Errorf("%d transactions did not wait for a lock: %v", want, err)
			return
		}
	}
}

func (f *teamMembershipFixture) exec(t *testing.T, sql ...string) {
	t.Helper()
	for _, statement := range sql {
		if _, err := f.db.Pool().Exec(context.Background(), strings.ReplaceAll(statement, "$schema", f.schema)); err != nil {
			t.Error(err)
		}
	}
}

const joinUntracked = "INSERT INTO $schema.workspace_project_members(workspace_slug,project_slug,uid,role,joined_at) VALUES('alice','demo','guest','member',1)"

func TestPostgresAddSurvivesAnAgentReport(t *testing.T) {
	f := retryFixture(t)
	f.once(grantRepository, func() { f.reportAgent(t) })
	if got := f.send("owner", "POST", "members", `{"slug":"bob"}`); got.Code != 200 {
		t.Fatalf("add returned %d %s", got.Code, got.Body)
	}
	f.requireAccess(t, true)
	if want := []string{"POST /api/v4/teams/team/members", "POST /api/v4/channels/room/members", grantRepository}; !slices.Equal(f.host.writes, want) {
		t.Fatalf("host writes %v", f.host.writes)
	}
}

func TestPostgresRemovalSurvivesAnAgentReport(t *testing.T) {
	f := retryFixture(t)
	if got := f.call(t, "owner", "POST", "members"); got != 200 {
		t.Fatalf("add returned %d", got)
	}
	f.once(leaveTeam, func() { f.reportAgent(t) })
	if got := f.send("owner", "DELETE", "members/guest", ""); got.Code != 200 || strings.Contains(got.Body.String(), "notAMember") {
		t.Fatalf("remove returned %d %s", got.Code, got.Body)
	}
	f.requireAccess(t, false)
}

func TestPostgresAddDoesNotRestoreATeammateRemovedMeanwhile(t *testing.T) {
	f := retryFixture(t)
	ctx := context.Background()
	removed, locked := make(chan *httptest.ResponseRecorder, 1), make(chan error, 1)
	release := make(chan struct{})
	f.once(grantRepository, func() {
		f.reportAgent(t)
		// Only an add reads the channel, so the removal goes before the next attempt.
		go func() {
			tx, err := f.db.Pool().Begin(ctx)
			if err == nil {
				defer func() { _ = tx.Rollback(ctx) }()
				_, err = tx.Exec(ctx, "LOCK TABLE "+f.schema+".workspace_channels IN ACCESS EXCLUSIVE MODE")
				<-release
			}
			locked <- err
		}()
		f.waitForLocks(t, 1)
		go func() {
			removed <- f.send("owner", "DELETE", "members/guest", "")
			close(release)
		}()
		f.waitForLocks(t, 2)
	})
	added := f.send("owner", "POST", "members", `{"slug":"bob"}`)
	if !slices.Contains(f.host.writes, grantRepository) {
		t.Fatalf("add returned %d %s before the repository write", added.Code, added.Body)
	}
	if got := <-removed; got.Code != 200 {
		t.Fatalf("remove returned %d %s", got.Code, got.Body)
	}
	if err := <-locked; err != nil {
		t.Fatal(err)
	}
	if added.Code != 409 {
		t.Fatalf("add returned %d %s", added.Code, added.Body)
	}
	f.requireAccess(t, false)
	if last := f.host.writes[len(f.host.writes)-1]; last != leaveTeam {
		t.Fatalf("access changed after the removal: %v", f.host.writes)
	}
}

// The teammate joins while the first attempt waits, so only the second finds them.
func TestPostgresRemovalOfATeammateWhoJustJoinedIsNotReportedAsAbsent(t *testing.T) {
	f := retryFixture(t)
	ctx := context.Background()
	f.host.chat, f.host.git = true, true
	joining, err := f.db.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = joining.Rollback(ctx) }()
	for _, sql := range []string{joinUntracked, "UPDATE $schema.workspace_projects SET member_count=2 WHERE project_slug='demo'"} {
		if _, err := joining.Exec(ctx, strings.ReplaceAll(sql, "$schema", f.schema)); err != nil {
			t.Fatal(err)
		}
	}
	removed := make(chan *httptest.ResponseRecorder, 1)
	go func() { removed <- f.send("owner", "DELETE", "members/guest", "") }()
	f.waitForLocks(t, 1)
	if err := joining.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-removed; got.Code != 200 || strings.Contains(got.Body.String(), "notAMember") {
		t.Fatalf("remove returned %d %s", got.Code, got.Body)
	}
	if members := f.rows(t, "workspace_project_members"); f.host.chat || f.host.git || members != 0 {
		t.Fatalf("chat=%t git=%t members=%d", f.host.chat, f.host.git, members)
	}
}

// The first attempt finds a membership without a grant, the second a grant that
// says the repository access is not the project's.
func TestPostgresRemovalKeepsRepositoryAccessItDoesNotOwn(t *testing.T) {
	f := retryFixture(t)
	f.host.team, f.host.chat, f.host.git = true, true, true
	f.exec(t, joinUntracked)
	f.once(leaveChannel, func() {
		f.exec(t,
			"INSERT INTO $schema.project_membership_teams(team_id,chat_user_id,manage_team) VALUES('team','mm-bob',true)",
			`INSERT INTO $schema.project_membership_grants(workspace_slug,project_slug,uid,id,chat_user_id,team_id,channel_id,repo,repo_id,git_username,manage_chat,manage_git)
			 VALUES('alice','demo','guest','00000000000000000000000000000001','mm-bob','team','room','demo','8','ws-bob',true,false)`)
		f.reportAgent(t)
	})
	if got := f.send("owner", "DELETE", "members/guest", ""); got.Code != 200 {
		t.Fatalf("remove returned %d %s", got.Code, got.Body)
	}
	members, grants := f.rows(t, "workspace_project_members"), f.rows(t, "project_membership_grants")
	if f.host.team || f.host.chat || !f.host.git || members != 0 || grants != 0 {
		t.Fatalf("team=%t chat=%t git=%t members=%d grants=%d", f.host.team, f.host.chat, f.host.git, members, grants)
	}
}

func TestPostgresFailedProjectAccessChangeIsLogged(t *testing.T) {
	for _, tc := range []struct{ action, method, path string }{
		{"add", "POST", "members"},
		{"remove", "DELETE", "members/guest"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			f := retryFixture(t)
			if tc.action == "remove" {
				if got := f.call(t, "owner", "POST", "members"); got != 200 {
					t.Fatalf("add returned %d", got)
				}
			}
			prepared := tc.action == "remove"
			f.during(func(request string) {
				if request == "POST /api/v4/teams/team/members" {
					prepared = true
				}
				if prepared && request == "GET /api/v1/repos/alice/demo" || request == "POST /api/v4/teams/team/members" {
					f.reportAgent(t)
				}
			})
			if got := f.send("owner", tc.method, tc.path, `{"slug":"bob"}`); got.Code != 500 || strings.Contains(got.Body.String(), "SQLSTATE") {
				t.Fatalf("%s returned %d %s", tc.action, got.Code, got.Body)
			}
			var line map[string]any
			if err := json.Unmarshal(f.log.Bytes(), &line); err != nil {
				t.Fatalf("log %q: %v", f.log, err)
			}
			cause, _ := line["cause"].(string)
			if line["severity"] != "ERROR" || line["action"] != tc.action || line["workspaceSlug"] != "alice" || line["projectSlug"] != "demo" || line["error"] == nil || !strings.Contains(cause, "SQLSTATE 40001") {
				t.Fatalf("log %v", line)
			}
		})
	}
}
