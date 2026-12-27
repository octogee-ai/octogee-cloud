package internalroutes

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestOwnerGitCredential(t *testing.T) {
	fake := newFakeGitTokenHost(t)
	git, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{
		APIBaseURL: fake.server.URL + "/api/v1",
		Token:      func() string { return "fixture" },
		AdminBasicAuth: func() *hosts.GiteaAdminBasicAuth {
			return &hosts.GiteaAdminBasicAuth{Username: "fixture", Password: "fixture"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	store, d := projectFixture(t, nil)
	store.ws = map[string]*platformstate.WorkspaceRecord{"team": {Slug: "team", OwnerUID: "u1"}}
	now := time.UnixMilli(1_700_000_000_000)
	d.GitHost, d.Now = git, func() time.Time { return now }
	h := NewPlatformStateAPIHandler(d)
	call := func(body string, code int, expected string) map[string]any {
		t.Helper()
		r := productCall(h, "POST", "/workspaces/team/projects/app/git-credential", body)
		if r.Code != code || !strings.Contains(r.Body.String(), expected) {
			t.Fatalf("%s: got %d %s", body, r.Code, r.Body)
		}
		var out map[string]any
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		return out
	}

	for _, body := range []string{`{}`, `{"actorUid":"u1"}`, `{"actorUid":"u1","access":"admin"}`, `{"access":"write"}`} {
		call(body, 400, "invalid_git_credential_request")
	}
	call(`{"actorUid":"u2","access":"read"}`, 403, "project_owner_required")
	store.projs["team/app"].OwnerUID = "u2"
	for _, access := range []string{"read", "write"} {
		// The credential also opens the workspace's other repositories.
		call(`{"actorUid":"u2","access":"`+access+`"}`, 403, "project_owner_required")
	}
	store.projs["team/app"].OwnerUID = "u1"
	if fake.mintCount() != 0 {
		t.Fatal("a refused request reached the Git host")
	}

	read := call(`{"actorUid":"u1","access":"read"}`, 200, "")
	if read["remoteUrl"] != fake.server.URL+"/team/custom.git" || read["expiresAt"] != float64(now.UnixMilli()+fiveMinutesMs) {
		t.Fatalf("credential names the wrong repository or lifetime: %v %v", read["remoteUrl"], read["expiresAt"])
	}
	header, _ := read["authorizationHeader"].(string)
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(header, "Basic "))
	if err != nil || string(raw) != "gw-team:minted-1" {
		t.Fatalf("credential is not the workspace's own Git identity: %q", raw)
	}
	write := call(`{"actorUid":"u1","access":"write"}`, 200, "")
	if write["authorizationHeader"] == header {
		t.Fatal("a clone and a push share one credential")
	}
	call(`{"actorUid":"u1","access":"read"}`, 200, "")
	fake.mu.Lock()
	minted := append([]mintedGitToken(nil), fake.minted...)
	fake.mu.Unlock()
	if len(minted) != 2 || minted[0].Scopes[0] != "read:repository" || minted[1].Scopes[0] != "write:repository" || minted[0].Username != "gw-team" {
		t.Fatalf("expected one read and one write credential for the workspace: %+v", minted)
	}

	p := store.projs["team/app"]
	archived := true
	p.Archived = &archived
	call(`{"actorUid":"u1","access":"read"}`, 403, "project_owner_required")
	p.Archived = nil
	inactive := false
	p.OwnerActive = &inactive
	call(`{"actorUid":"u1","access":"write"}`, 403, "project_owner_required")
	active := true
	p.OwnerActive = &active
	p.PendingDeletion = &archived
	call(`{"actorUid":"u1","access":"read"}`, 403, "project_owner_required")
	p.PendingDeletion = nil
	suspended := "suspended"
	p.CommercialLifecycleStatus = &suspended
	call(`{"actorUid":"u1","access":"read"}`, 403, "project_owner_required")
	p.CommercialLifecycleStatus = nil
	p.RepoSource = map[string]any{"provider": "github", "owner": "acme", "repo": "demo"}
	call(`{"actorUid":"u1","access":"read"}`, 409, "external_repo_not_supported")
	p.RepoSource = nil

	now = now.Add(10 * time.Minute)
	fake.mu.Lock()
	fake.refuse = 1
	fake.mu.Unlock()
	failed := productCall(h, "POST", "/workspaces/team/projects/app/git-credential", `{"actorUid":"u1","access":"read"}`)
	if failed.Code != 502 || !strings.Contains(failed.Body.String(), "git_credential_failed") || strings.Contains(failed.Body.String(), "minted") || strings.Contains(failed.Body.String(), "fixture") {
		t.Fatalf("a Git host failure must not leak details: %d %s", failed.Code, failed.Body)
	}
	d.GitHost = nil
	if r := productCall(NewPlatformStateAPIHandler(d), "POST", "/workspaces/team/projects/app/git-credential", `{"actorUid":"u1","access":"read"}`); r.Code != 503 {
		t.Fatalf("got %d %s", r.Code, r.Body)
	}
}
