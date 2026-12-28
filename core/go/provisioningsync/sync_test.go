package provisioningsync

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEndpointScope(t *testing.T) {
	env := map[string]string{"PROVISIONING_SERVICE_TOKEN_PATH": "/fixture", "K8S_NAMESPACE": "fixture"}
	for _, endpoint := range []string{"https://example.com", "http://provisioning-service.other.svc.cluster.local:8080", "http://provisioning-service:8080/elsewhere"} {
		env["PROVISIONING_SERVICE_URL"] = endpoint
		if _, err := New(nil, env); err == nil {
			t.Fatal(endpoint)
		}
	}
}
func projectionStore(t *testing.T) *platformstate.Store {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "projection-fixture")
	check(err)
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("projection_test_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	enc, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	check(err)
	return platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema, Encryptor: enc})
}

func TestPostgresUserProjection(t *testing.T) {
	db := projectionStore(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	account := platformstate.UserAccountRecord{UID: "u1", Name: "alice", Email: "alice@example.test", CreatedAt: 1000}
	check(db.Users.Admit(ctx, "u1", platformstate.AdmitUserInput{Slug: "alice", CreatedAt: int64(1000), ProvisioningStartedAt: int64(1000)}))
	check(db.UserAccounts.Create(ctx, account))
	token := t.TempDir() + "/token"
	check(os.WriteFile(token, []byte("test"), 0600))
	s, err := New(db, map[string]string{"PROVISIONING_SERVICE_URL": "http://provisioning-service.fixture.svc.cluster.local:8080", "PROVISIONING_SERVICE_TOKEN_PATH": token, "K8S_NAMESPACE": "fixture", "OPENCLAW_DIR": "/state"})
	check(err)
	const gitTransition = "2026-12-17T21:14:43.456Z"
	gitTransitionTime, err := time.Parse(time.RFC3339Nano, gitTransition)
	check(err)
	const workspaceURL = "http://octogee-gitea-http.fixture.svc.cluster.local:3000/alice/workspace.git"
	ready := object{"uid": "u1", "generation": 1, "sourceRevision": "1", "resourceVersion": "2", "spec": desired(&account, "", nil), "status": object{"observedGeneration": 1, "conditions": []object{{"type": "ChatReady", "status": "True"}, {"type": "GitReady", "status": "True", "lastTransitionTime": gitTransition}, {"type": "CredentialsIssued", "status": "True"}}, "outputs": object{"chat": object{"userId": "caller", "teamId": "team", "agentBotUserId": "coach", "channels": object{"general": "general", "agent": "agent"}}, "git": object{"owner": "alice", "repositories": object{"workspace": object{"cloneUrl": workspaceURL, "sshUrl": "ssh://git@example.test/alice/workspace.git"}}}}}}
	var resourceReady resource
	raw, err := json.Marshal(ready)
	check(err)
	check(json.Unmarshal(raw, &resourceReady))
	var writes, reads atomic.Int32
	put := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			w.WriteHeader(403)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/provisionings":
			if !r.URL.Query().Has("watch") {
				fmt.Fprint(w, `{"resourceVersion":"0","items":[]}`)
				return
			}
			if r.URL.Query().Get("resourceVersion") == "0" {
				select {
				case <-r.Context().Done():
					return
				case <-put:
				}
				json.NewEncoder(w).Encode(object{"resourceVersion": "2", "items": []any{ready}})
				return
			}
			<-r.Context().Done()
		case "PUT /v1/users/u1/provisioning":
			var doc object
			if json.NewDecoder(r.Body).Decode(&doc) != nil || doc["sourceRevision"] == nil || doc["spec"].(object)["email"] != account.Email {
				t.Error("bad provisioning request")
				w.WriteHeader(400)
				return
			}
			writes.Add(1)
			select {
			case put <- struct{}{}:
			default:
			}
			json.NewEncoder(w).Encode(object{"uid": "u1", "resourceVersion": "1", "spec": doc["spec"], "generation": 1})
		case "GET /v1/users/u1/credentials/user-chat-token", "GET /v1/users/u1/credentials/agent-chat-token",
			"GET /v1/users/u2/credentials/user-chat-token", "GET /v1/users/u2/credentials/agent-chat-token":
			reads.Add(1)
			_, name, _ := strings.Cut(r.URL.Path, "/credentials/")
			json.NewEncoder(w).Encode(object{"name": name, "value": "fixture-" + name, "version": 1})
		default:
			t.Error(r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	s.base = srv.URL
	run, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(run) }()
	for {
		u, err := db.Users.Get(ctx, "u1")
		check(err)
		if u.OpenClaw.ProvisionedAt != nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("sync exited %v, writes=%d reads=%d failures=%v", err, writes.Load(), reads.Load(), s.failures)
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	check(<-done)
	u, err := db.Users.Get(ctx, "u1")
	check(err)
	if str(u.WorkspaceID) != "alice" || u.OpenClaw.CustomerDir != "/state/customers/alice" || str(u.Role) != "user" || str(u.MattermostUserID) != "caller" || len(u.Agents.AgentIDs) != 1 || u.Agents.AgentIDs[0] != "octogee-alice-coach" || u.Provisioning.GitRepoURL != workspaceURL || u.Provisioning.GitCreatedAt == nil || *u.Provisioning.GitCreatedAt != gitTransitionTime.UnixMilli() {
		t.Fatalf("incomplete mirror: repo=%q gitCreatedAt=%v", u.Provisioning.GitRepoURL, u.Provisioning.GitCreatedAt)
	}
	member, id, err := db.Workspaces.MirrorIdentity(ctx, "u1", "alice")
	check(err)
	if !member || id != "coach" {
		t.Fatal(member, id)
	}
	for key, want := range map[string]string{"coach-dm": "agent", "general": "general"} {
		row, err := db.Workspaces.GetChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice"}, key)
		check(err)
		if row == nil || str(row.MattermostChannelID) != want {
			t.Fatal(key)
		}
	}
	for _, id := range []string{"mattermost", "coachMattermost"} {
		sec, err := db.Secrets.Get(ctx, "u1", id)
		check(err)
		if sec == nil || !strings.HasPrefix(sec.PersonalToken, "fixture-") {
			t.Fatal("missing chat identity")
		}
	}
	check(db.Gateways.CreateRoot(ctx, object{"gatewayId": "shared-a", "createdAt": int64(1000), "createdBy": "op", "updatedAt": int64(1000), "updatedBy": "op", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "check-fleet-snapshot"}, func(tx *platformstate.Store) error {
		snapshot, err := usersnapshot.Load(ctx, tx, "u1", "shared-a")
		if err != nil {
			return err
		}
		data, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		var guest struct {
			Slug, RepoURL, CustomerMmUserID, CoachMmUserID, CoachToken, OwnerName string
			Channels                                                              []object
			AgentIDs                                                              []string
		}
		if err := json.Unmarshal(data, &guest); err != nil {
			return err
		}
		if guest.Slug != "alice" || guest.RepoURL != workspaceURL || guest.OwnerName != "alice" || guest.CustomerMmUserID != "caller" || guest.CoachMmUserID != "coach" || guest.CoachToken != "fixture-agent-chat-token" || len(guest.Channels) != 2 || len(guest.AgentIDs) != 1 {
			return fmt.Errorf("incomplete recovery snapshot, repo=%q channels=%d agents=%d", guest.RepoURL, len(guest.Channels), len(guest.AgentIDs))
		}
		return nil
	}))
	check(s.reconcile(ctx, "u1", &resourceReady))
	unchanged, err := db.Users.Get(ctx, "u1")
	check(err)
	if unchanged.Revision != u.Revision || writes.Load() != 1 || reads.Load() != 2 {
		t.Fatalf("repeated writes or reads, puts %d reads %d", writes.Load(), reads.Load())
	}
	// Fleet user add reserves the workspace before provisioning returns a team.
	account2 := platformstate.UserAccountRecord{UID: "u2", Name: "lin", Email: "lin@example.test", CreatedAt: 1000}
	check(db.Workspaces.Put(ctx, object{
		"slug": "lin", "id": "lin", "ownerUid": "u2", "ownerActive": true,
		"mattermostTeamId": "", "giteaOrgName": "lin", "giteaRepoName": "workspace",
		"createdAt": 1000, "updatedAt": 1000,
	}))
	check(db.Users.Admit(ctx, "u2", platformstate.AdmitUserInput{Slug: "lin", CreatedAt: 1000, ProvisioningStartedAt: 1000}))
	check(db.UserAccounts.Create(ctx, account2))
	second := resourceReady
	second.UID = "u2"
	second.Spec = desired(&account2, "", nil)
	second.Status.Outputs.Git = gitOutputs{
		Owner:        "lin",
		Repositories: map[string]gitRepo{"workspace": {CloneURL: "http://octogee-gitea-http.fixture.svc.cluster.local:3000/lin/workspace.git"}},
	}
	c := &second.Status.Outputs.Chat
	c.UserID, c.AgentBotUserID, c.TeamID = "caller2", "coach2", "team2"
	c.Channels.General, c.Channels.Agent = "general2", "agent2"
	check(db.Workspaces.Patch(ctx, "lin", object{"ownerUid": "u1"}, ""))
	if err := s.reconcile(ctx, "u2", &second); err != errConflict {
		t.Fatal("claimed another owner's reserved workspace", err)
	}
	check(db.Workspaces.Patch(ctx, "lin", object{"ownerUid": "u2"}, ""))
	check(s.reconcile(ctx, "u2", &second))
	projected, err := db.Workspaces.Get(ctx, "lin")
	check(err)
	admitted, err := db.Users.Get(ctx, "u2")
	check(err)
	if projected == nil || projected.OwnerUID != "u2" || str(projected.MattermostTeamID) != "team2" ||
		admitted == nil || str(admitted.MattermostUserID) != "caller2" ||
		admitted.Provisioning.GitRepoURL != "http://octogee-gitea-http.fixture.svc.cluster.local:3000/lin/workspace.git" ||
		admitted.Provisioning.GitCreatedAt == nil ||
		len(admitted.Agents.AgentIDs) != 1 || admitted.Agents.AgentIDs[0] != "octogee-lin-coach" {
		t.Fatal("reserved workspace was not mirrored")
	}
	// Existing users already mirrored for Chat still get NULL git fields backfilled on reconcile.
	check(db.Users.Patch(ctx, "u2", object{"provisioning": object{"gitRepoUrl": nil, "gitCreatedAt": nil}}, nil))
	readsBeforeBackfill := reads.Load()
	check(s.reconcile(ctx, "u2", &second))
	backfilled, err := db.Users.Get(ctx, "u2")
	check(err)
	if backfilled.Provisioning.GitRepoURL != "http://octogee-gitea-http.fixture.svc.cluster.local:3000/lin/workspace.git" ||
		backfilled.Provisioning.GitCreatedAt == nil || *backfilled.Provisioning.GitCreatedAt != gitTransitionTime.UnixMilli() ||
		reads.Load() != readsBeforeBackfill {
		t.Fatalf("git backfill failed: repo=%q at=%v reads=%d", backfilled.Provisioning.GitRepoURL, backfilled.Provisioning.GitCreatedAt, reads.Load()-readsBeforeBackfill)
	}
	c.TeamID = "foreign-team"
	if err := s.reconcile(ctx, "u2", &second); err != errConflict {
		t.Fatal("replaced assigned team", err)
	}
	resourceReady.Status.Outputs.Chat.AgentBotUserID = "other"
	if err := s.reconcile(ctx, "u1", &resourceReady); err != errConflict {
		t.Fatal("foreign identity accepted", err)
	}
	resourceReady.Spec["slug"] = "bob"
	if err := s.reconcile(ctx, "u1", &resourceReady); err != errSlug {
		t.Fatal("foreign slug accepted", err)
	}
}

func TestInitializeSharedSystemConfig(t *testing.T) {
	token := t.TempDir() + "/token"
	if err := os.WriteFile(token, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		reply, want string
		ok          bool
	}{
		{`{"commit":"` + sha + `"}`, sha, true}, {`{"commit":null}`, "", true}, {`{}`, "", false}, {`{"commit":"invalid"}`, "", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body object
			if r.Method != "POST" || r.URL.Path != "/v1/users/user1/provisioning/initial-shared-system-config" || r.Header.Get("Authorization") != "Bearer fixture" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 3 || body["slug"] != "alice" || body["startedAt"] != float64(10) || body["gitCreatedAt"] != float64(20) {
				t.Error("unexpected initialization request")
			}
			fmt.Fprint(w, tc.reply)
		}))
		s := &Sync{client: srv.Client(), tokenPath: token, base: srv.URL}
		got, err := s.InitializeSharedSystemConfig(t.Context(), "user1", "alice", 10, 20)
		srv.Close()
		if got != tc.want || (err == nil) != tc.ok {
			t.Errorf("response %s got %s err %v", tc.reply, got, err)
		}
	}
}

func TestGatewayGitKeysReleaseRequiresZeroRemaining(t *testing.T) {
	token := t.TempDir() + "/token"
	if err := os.WriteFile(token, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, reply := range []string{`{}`, `{"remaining":null}`, `{"remaining":-1}`, `{"remaining":1}`, `{"remaining":0}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "DELETE" || r.URL.Path != "/v1/gateways/gw-park/git-keys" || r.Header.Get("Authorization") != "Bearer fixture" {
				t.Error("unexpected release scope")
			}
			fmt.Fprint(w, reply)
		}))
		s := Sync{client: srv.Client(), tokenPath: token, base: srv.URL}
		proof, kept, err := s.ReleaseGatewayGitKeys(t.Context(), "gw-park")
		srv.Close()
		if (err == nil && kept == "" && proof["gatewayId"] == "gw-park") != (reply == `{"remaining":0}`) {
			t.Fatalf("invalid release proof for %s", reply)
		}
	}
}

func TestAbsentHolderReleaseFencedToServiceClock(t *testing.T) {
	const stamp = "2026-01-12T03:04:05.123Z"
	token := t.TempDir() + "/token"
	if err := os.WriteFile(token, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.EscapedPath() {
		case "GET /v1/git-key-holders":
			fmt.Fprint(w, `{"asOf":"`+stamp+`","holders":[{"holder":"gw/pod","gatewayId":"gw"}]}`)
		case "DELETE /v1/git-key-holders/gw%2Fpod":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["putBefore"] != stamp {
				t.Error("missing service timestamp", body)
			}
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, `{"remaining":1}`)
		default:
			t.Error("unexpected endpoint")
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	s := Sync{client: srv.Client(), tokenPath: token, base: srv.URL}
	rows, err := s.GitHolders(t.Context())
	if err != nil || len(rows.Holders) != 1 {
		t.Fatal(err)
	}
	if err := s.ReleaseAbsentHolder(t.Context(), rows.Holders[0].Holder, rows.AsOf); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseAbsentHolder(t.Context(), "gw/pod", time.Time{}); err == nil {
		t.Fatal("unfenced release")
	}
}

func TestGitWorkspaceMirrorAndDefaults(t *testing.T) {
	s, err := New(nil, map[string]string{
		"PROVISIONING_SERVICE_URL":        "http://provisioning-service.fixture.svc.cluster.local:8080",
		"PROVISIONING_SERVICE_TOKEN_PATH": "/fixture",
		"K8S_NAMESPACE":                   "fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.home != "/home/node/.openclaw" {
		t.Fatalf("default home = %q, want /home/node/.openclaw", s.home)
	}

	const repoURL = "http://octogee-gitea-http.fixture.svc.cluster.local:3000/alice/workspace.git"
	const transition = "2026-12-17T21:14:43.456Z"
	parsedTransition, err := time.Parse(time.RFC3339Nano, transition)
	if err != nil {
		t.Fatal(err)
	}
	started := parsedTransition.UnixMilli() - 1000
	now := parsedTransition.UnixMilli() + 5000

	res := resource{UID: "u1", Generation: 1}
	res.Status.ObservedGeneration = 1
	res.Status.Conditions = []condition{{Type: "GitReady", Status: "True", LastTransitionTime: transition}}
	res.Status.Outputs.Git = gitOutputs{
		Owner:        "alice",
		Repositories: map[string]gitRepo{"workspace": {CloneURL: repoURL}},
	}

	gotURL, gotAt, err := res.gitWorkspace("alice", &started, now)
	if err != nil || gotURL != repoURL || gotAt != parsedTransition.UnixMilli() {
		t.Fatalf("got (%q, %d, %v), want (%q, %d, nil)", gotURL, gotAt, err, repoURL, parsedTransition.UnixMilli())
	}

	// Clamp gitCreatedAt to startedAt when transition precedes startedAt by clock skew.
	laterStart := parsedTransition.UnixMilli() + 200
	gotURL, gotAt, err = res.gitWorkspace("alice", &laterStart, now)
	if err != nil || gotURL != repoURL || gotAt != laterStart {
		t.Fatalf("skew clamp got (%q, %d, %v), want at=%d", gotURL, gotAt, err, laterStart)
	}

	// Fall back to now when LastTransitionTime is absent.
	resNoTS := res
	resNoTS.Status.Conditions = []condition{{Type: "GitReady", Status: "True"}}
	gotURL, gotAt, err = resNoTS.gitWorkspace("alice", &started, now)
	if err != nil || gotURL != repoURL || gotAt != now {
		t.Fatalf("fallback got (%q, %d, %v), want at=%d", gotURL, gotAt, err, now)
	}

	// Ignore when GitReady is not True.
	resNotReady := res
	resNotReady.Status.Conditions = []condition{{Type: "GitReady", Status: "False", LastTransitionTime: transition}}
	gotURL, gotAt, err = resNotReady.gitWorkspace("alice", &started, now)
	if err != nil || gotURL != "" || gotAt != 0 {
		t.Fatalf("not ready got (%q, %d, %v)", gotURL, gotAt, err)
	}

	// Refuse mismatched Git owner.
	if _, _, err := res.gitWorkspace("otheruser", &started, now); err != errSlug {
		t.Fatalf("mismatched owner got err=%v, want %v", err, errSlug)
	}

	// Missing both fields -> patches both.
	uEmpty := &platformstate.PlatformUserRecord{Provisioning: platformstate.UserProvisioning{StartedAt: &started}}
	patch := gitMirrorPatch(uEmpty, repoURL, parsedTransition.UnixMilli())
	if patch["gitRepoUrl"] != repoURL || patch["gitCreatedAt"] != parsedTransition.UnixMilli() {
		t.Fatalf("unexpected patch for empty user: %v", patch)
	}

	// Existing legacy values -> idempotent no-op (never overwrites).
	existingAt := int64(1796146766651)
	uExisting := &platformstate.PlatformUserRecord{
		Provisioning: platformstate.UserProvisioning{
			StartedAt:    &started,
			GitRepoURL:   "http://octogee-gitea-http.fixture.svc.cluster.local:3000/bob/workspace",
			GitCreatedAt: &existingAt,
		},
	}
	if patch := gitMirrorPatch(uExisting, repoURL, parsedTransition.UnixMilli()); patch != nil {
		t.Fatalf("expected nil patch for already-populated user, got %v", patch)
	}
}
