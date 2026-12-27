package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5/pgconn"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestInvocation(t *testing.T) {
	for _, args := range [][]string{{"--slug=alice"}, {"--slug=../alice", "--env=test"}, {"--slug=a", "--env=test", "--force"}, {"--slug=a", "--env=qa"}} {
		if _, err := parse(args); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	got, err := parse([]string{"--slug=alice", "--env=test"})
	if err != nil || got.apply || got.slug != "alice" {
		t.Fatal(got, err)
	}
}
func TestWorkspaceURL(t *testing.T) {
	for _, prefix := range []string{"git@host:", "https://host:3000/", "ssh://git@host/octogee/alice-workspace/"} {
		got, err := repointURL(prefix+"octogee/alice-workspace.git", "alice-workspace", "alice")
		if err != nil || got != prefix+"alice/workspace.git" {
			t.Error(got, err)
		}
	}
	if _, err := repointURL("git@host:octogee/alice-workspace-other.git", "alice-workspace", "alice"); err == nil {
		t.Fatal("changed unrelated repo")
	}
}
func TestPostgresResume(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OCTOGEE_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "reconcile-test")
	must(err)
	defer pool.Close()
	schema := "reconcile_" + strings.ToLower(rand.Text())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	must(err)
	defer pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "owner", CreatedAt: 1}))
	must(db.Users.Patch(ctx, "owner", map[string]any{"provisioning": map[string]any{"gitRepoUrl": "git@host:octogee/alice-workspace.git"}}, nil))
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "w", "ownerUid": "owner", "ownerActive": true, "giteaOrgName": "octogee", "giteaRepoName": "alice-workspace"}))
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "demo", "ownerUid": "owner", "ownerActive": true, "giteaRepoName": "alice-demo", "visibility": "private", "provisioningState": "active"}))

	var mu sync.Mutex
	exists := map[string]bool{"/repos/octogee/alice-workspace": true}
	writes := 0
	locked := false
	interrupt := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "token fixture" {
			t.Error("wrong authorization")
		}
		p := r.URL.Path
		if r.Method == "GET" {
			if !exists[p] {
				w.WriteHeader(404)
			}
			return
		}
		writes++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		switch {
		case r.Method == "POST" && p == "/orgs" && body["username"] == "alice" && body["visibility"] == "private":
			exists["/orgs/alice"] = true
		case r.Method == "POST" && p == "/orgs/alice/repos" && body["name"] == "system_config" && body["private"] == true:
			exists["/repos/alice/system_config"] = true
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			defer tx.Rollback(ctx)
			_, err = tx.Exec(ctx, "SELECT project_slug FROM "+schema+".workspace_projects WHERE workspace_slug='alice' FOR UPDATE NOWAIT")
			var pgerr *pgconn.PgError
			locked = errors.As(err, &pgerr) && pgerr.Code == "55P03"
		case r.Method == "POST" && strings.HasSuffix(p, "/transfer") && body["new_owner"] == "alice":
			src := strings.TrimSuffix(p, "/transfer")
			if !exists[src] {
				t.Error("repeated transfer")
			}
			delete(exists, src)
			exists[strings.Replace(src, "/octogee/", "/alice/", 1)] = true
		case r.Method == "PATCH" && exists[p]:
			if interrupt {
				interrupt = false
				w.WriteHeader(503)
				return
			}
			delete(exists, p)
			exists["/repos/alice/"+body["name"].(string)] = true
		default:
			t.Errorf("unexpected write %s %s", r.Method, p)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	api := client{base: server.URL, token: "fixture"}
	run := func(apply bool) error { return reconcile(ctx, db, api, "alice", apply, io.Discard) }
	count := func() int { mu.Lock(); defer mu.Unlock(); return writes }
	if run(true) == nil || count() != 0 {
		t.Fatal("incomplete inventory allowed writes")
	}
	mu.Lock()
	exists["/repos/octogee/alice-demo"] = true
	mu.Unlock()
	must(run(false))
	if count() != 0 {
		t.Fatal("preview wrote changes")
	}
	if run(true) == nil {
		t.Fatal("ignored interrupted rename")
	}
	ws, err := db.Workspaces.Get(ctx, "alice")
	must(err)
	if *ws.GiteaOrgName != "octogee" {
		t.Fatal("published partial transfer")
	}
	must(run(true))
	owner, err := db.Users.Get(ctx, "owner")
	must(err)
	project, err := db.Workspaces.GetProject(ctx, "alice", "demo")
	must(err)
	ws, err = db.Workspaces.Get(ctx, "alice")
	must(err)
	if owner.Provisioning.GitRepoURL != "git@host:alice/workspace.git" || *project.GiteaRepoName != "demo" || *ws.GiteaOrgName != "alice" {
		t.Fatal("store did not converge")
	}
	after := count()
	must(run(true))
	if count() != after {
		t.Fatal("retry wrote to Gitea")
	}

	mu.Lock()
	protected := locked
	exists["/repos/octogee/bob-demo"] = true
	mu.Unlock()
	if !protected {
		t.Error("project selection was mutable during apply")
	}
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "bob-demo", "ownerUid": "owner", "ownerActive": true, "giteaRepoName": "bob-demo", "visibility": "private", "provisioningState": "active"}))
	if run(true) == nil || count() != after {
		t.Fatal("adopted another workspace's repository")
	}
}
