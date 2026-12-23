package brokers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestPostgresWorkspaceAccess(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-workspace-access-test")
	must(err)
	defer pool.Close()
	schema := fmt.Sprintf("workspace_access_test_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	must(err)
	defer func() {
		pool.Close()
		admin, err := platformstate.NewPool(context.Background(), settings, "go-workspace-access-test")
		must(err)
		defer admin.Close()
		_, err = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		must(err)
	}()
	enc, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	must(err)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema, Encryptor: enc})

	mmID := func(c byte) string { return strings.Repeat(string(c), 26) }
	for uid, slug := range map[string]string{"u1": "alice", "u2": "bruno", "u3": "carla", "u4": "dana", "u5": "erin"} {
		must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(1)}))
		must(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: record{}, CreatedAt: int64(1), ProvisioningStartedAt: int64(2)}))
	}
	coach, projectCoach := mmID('c'), mmID('d')
	must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{SecretID: platformstate.DefaultAgentMattermostSecretID, PersonalToken: "coach", MattermostUserID: &coach}))
	must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{SecretID: platformstate.ProjectAgentSecretPrefix + "demo", PersonalToken: "project-coach", MattermostUserID: &projectCoach}))
	must(db.Workspaces.Put(ctx, record{"slug": "alice", "id": "ws1", "ownerUid": "u1", "ownerActive": true}))
	must(db.Workspaces.Put(ctx, record{"slug": "erin", "id": "ws2", "ownerUid": "u5", "ownerActive": true}))
	member := func(slug, uid, state string) {
		must(db.Workspaces.PutMember(ctx, record{"workspaceSlug": slug, "uid": uid, "role": "member", "mattermostUserId": mmID(uid[1]), "mattermostChannelId": mmID('g'), "canonicalSource": "mattermost-general", "canonicalState": state}))
	}
	member("alice", "u1", "active")
	member("alice", "u2", "active")
	member("alice", "u3", "revoking")
	member("alice", "u4", "active")
	member("erin", "u2", "active")
	ws := platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice"}
	channel := func(scope platformstate.WorkspaceChannelScope, id, kind string, mm byte, archived bool) {
		fields := record{"channelId": id, "kind": kind, "mattermostChannelId": mmID(mm)}
		if archived {
			fields["archivedAt"] = 5
		}
		must(db.Workspaces.PutChannel(ctx, scope, fields))
	}
	channel(ws, "general", "general", 'h', false)
	channel(ws, "coach-dm", "coach-dm", 'i', false)
	channel(ws, "admin", "admin", 'j', false)
	channel(ws, "task", "session", 'k', false)
	channel(ws, "done", "session", 'l', true)
	for _, pid := range []string{"demo", "old"} {
		project := record{"workspaceSlug": "alice", "projectSlug": pid, "ownerUid": "u1", "ownerActive": true, "giteaRepoName": pid, "visibility": "private", "provisioningState": "active", "agent": record{"enabled": true}}
		if pid == "old" {
			project["commercialLifecycleStatus"] = "archived"
		}
		must(db.Workspaces.PutProject(ctx, project))
	}
	demo, old := "demo", "old"
	channel(platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &demo}, "general", "general", 'm', false)
	channel(platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &demo}, "ptask", "session", 'n', false)
	channel(platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &old}, "general", "general", 'o', false)
	must(db.Workspaces.PutProjectMember(ctx, record{"workspaceSlug": "alice", "projectSlug": "demo", "uid": "u4", "role": "member"}))
	must(db.Workspaces.PutProjectMember(ctx, record{"workspaceSlug": "alice", "projectSlug": "old", "uid": "u2", "role": "member"}))

	gateway := func(id, owner, class, identity string) {
		root := record{"gatewayId": id, "createdAt": 1000, "createdBy": "op", "updatedAt": 1000, "updatedBy": "op", "latestRelease": 1, "liveRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": class, "imageProfile": "standard", "ownerUid": owner, "builderAccess": record{"controlUiEnabled": true, "controlIdentity": identity}}
		must(db.Gateways.CreateRoot(ctx, root))
		slug := map[string]string{"u1": "alice", "u5": "erin"}[owner]
		must(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
			if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{UID: owner, Slug: slug, GatewayID: id, State: "serving", Source: "onboarding", Epoch: 1, CreatedAt: 1000, UpdatedAt: 1000}); err != nil {
				return err
			}
			return tx.Users.SetGatewayMirror(ctx, owner, record{"gatewayId": id, "gatewayAssignedAt": 1000}, nil)
		}))
	}
	gateway("gw1", "u1", "isolated", "per-user")
	gateway("gw2", "u5", "isolated", "shared-operator")

	runtime := OpenClawRuntimeDeps{DB: db, Store: &RuntimeStore{DB: db}}
	handler := fleetbroker.NewHandler(fleetbroker.FleetDeps{Store: &fleetbroker.PlatformStateFleetStore{Store: db}, WorkspaceAccess: WorkspaceAccess{Runtime: runtime}})
	bound := func(gw string) middleware.BoundTenant {
		return middleware.BoundTenant{Kind: "gateway", GatewayID: gw, PodName: "octogee-gateway-" + gw + "-aa", PodUID: "pod-" + gw}
	}
	read := func(gw, body string, status int) record {
		t.Helper()
		req := httptest.NewRequestWithContext(middleware.WithBoundTenant(ctx, bound(gw)), http.MethodPost, "/workspace-access", strings.NewReader(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: got %d %s", gw, body, rec.Code, rec.Body)
		}
		var out record
		must(json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}
	sessions := func(out record) map[string][]string {
		got := map[string][]string{}
		for _, raw := range out["members"].([]any) {
			m := raw.(map[string]any)
			list := []string{}
			for _, s := range m["sessions"].([]any) {
				list = append(list, s.(string))
			}
			got[m["uid"].(string)] = list
		}
		return got
	}

	first := read("gw1", `{"gatewayId":"gw1"}`, 200)
	workspaceSessions := []string{"agent:octogee-alice-coach:mattermost:group:" + mmID('h'), "agent:octogee-alice-coach:mattermost:group:" + mmID('k')}
	want := map[string][]string{
		"u2": workspaceSessions,
		"u4": append(slices.Clone(workspaceSessions), "agent:octogee-alice-proj-demo-coach:mattermost:group:"+mmID('m')),
	}
	slices.Sort(want["u4"])
	if got := sessions(first); fmt.Sprint(got) != fmt.Sprint(want) || first["workspaceSlug"] != "alice" || first["ownerUid"] != "u1" {
		t.Fatalf("desired access %v, want %v", got, want)
	}
	if again := read("gw1", `{}`, 200); again["revision"] != first["revision"] {
		t.Fatal("revision changed without a change")
	}
	read("gw1", `{"workspaceSlug":"erin"}`, 403)
	read("gw1", `{"gatewayId":"gw2"}`, 403)
	read("gw2", `{}`, 403)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(middleware.WithBoundTenant(r.Context(), bound(r.URL.Query().Get("gw")))))
	}))
	defer server.Close()
	watchCtx, stopWatches := context.WithCancel(ctx)
	defer stopWatches()
	watch := func(gw, body string) (*http.Response, <-chan string) {
		t.Helper()
		req, err := http.NewRequestWithContext(watchCtx, http.MethodPost, server.URL+"/assignment-watch?gw="+gw, strings.NewReader(body))
		must(err)
		resp, err := http.DefaultClient.Do(req)
		must(err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		frames := make(chan string, 64)
		go func() {
			lines := bufio.NewReader(resp.Body)
			for {
				line, err := lines.ReadString('\n')
				if err != nil {
					close(frames)
					return
				}
				if strings.HasPrefix(line, "data: ") {
					frames <- strings.TrimSpace(line)
				}
			}
		}()
		return resp, frames
	}
	if resp, _ := watch("gw2", `{"revisionId":"gw2","workspaceAccess":true}`); resp.StatusCode != 403 {
		t.Fatalf("shared-operator gateway subscribed to workspace changes: %d", resp.StatusCode)
	}
	resp, frames := watch("gw1", `{"revisionId":"gw1","workspaceAccess":true}`)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	workspaceFrames := func(window time.Duration) (count int) {
		t.Helper()
		idle := time.NewTimer(window)
		defer idle.Stop()
		for {
			select {
			case f, ok := <-frames:
				if !ok {
					t.Fatal("watch ended")
				}
				if f == "data: workspace" {
					count++
				} else if f != "data: changed" {
					t.Fatalf("unexpected frame %q", f)
				}
				idle.Reset(window)
			case <-idle.C:
				return count
			}
		}
	}
	// A watch reports a change once every older transaction on the server has
	// ended, including those of other test packages.
	reportable := func() {
		t.Helper()
		var after string
		must(pool.QueryRow(ctx, "SELECT pg_current_xact_id()::text").Scan(&after))
		for passed := false; !passed; {
			must(pool.QueryRow(ctx, "SELECT pg_snapshot_xmin(pg_current_snapshot()) > $1::text::xid8", after).Scan(&passed))
			if !passed {
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	awaitWorkspaceFrame := func(cause string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case f, ok := <-frames:
				if !ok {
					t.Fatal("watch ended")
				}
				if f == "data: workspace" {
					workspaceFrames(500 * time.Millisecond)
					return
				}
			case <-deadline:
				t.Fatalf("%s sent no workspace frame", cause)
			}
		}
	}
	awaitWorkspaceFrame("watch open")
	member("erin", "u3", "active")
	reportable()
	if n := workspaceFrames(3 * time.Second); n != 0 {
		t.Fatalf("another workspace's change sent %d frames", n)
	}
	must(db.Workspaces.DeleteMember(ctx, "alice", "u2"))
	reportable()
	awaitWorkspaceFrame("member deletion")
	after := read("gw1", `{}`, 200)
	if _, kept := sessions(after)["u2"]; kept || after["revision"] == first["revision"] {
		t.Fatal("erased member is still granted")
	}
	must(db.Workspaces.DeleteProjectMember(ctx, "alice", "demo", "u4"))
	reportable()
	awaitWorkspaceFrame("project membership removal")
	if got := sessions(read("gw1", `{}`, 200))["u4"]; fmt.Sprint(got) != fmt.Sprint(workspaceSessions) {
		t.Fatalf("removed project member keeps %v", got)
	}
}
