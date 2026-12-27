package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
)

type erasureTestTransport func(*http.Request) (*http.Response, error)

func (f erasureTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func cleanupReply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func TestExternalCleanupGCS(t *testing.T) {
	ctx := t.Context()
	id := strings.Repeat("a", 64)
	p, err := cleanupPrefixes(userCleanup{UID: "u1", Slug: "alice", Artifacts: []string{id}}, "gcs")
	if err != nil || !slices.Equal(p, []string{"agent-imports/u1/", "customers/alice/", "avatars/u1/", "post-covers/u1/", "chat-artifacts/" + id + "/"}) {
		t.Fatalf("scope %v %v", p, err)
	}
	for _, c := range []userCleanup{{UID: "../"}, {UID: "u1", Slug: "../bob"}, {UID: "u1", Artifacts: []string{"bad"}}} {
		if _, err := cleanupPrefixes(c, "gcs"); err == nil {
			t.Fatal("accepted invalid scope")
		}
	}
	const prefix = "avatars/u1/"
	const one = `{"items":[{"name":"avatars/u1/a","generation":"1"}]}`
	for _, tc := range []struct {
		name, page string
		verify, ok bool
	}{
		{"empty", "{}", true, true}, {"residual", one, true, false}, {"missing body", "null", false, false},
		{"bad items", `{"items":null}`, false, false}, {"bad generation", `{"items":[{"name":"avatars/u1/a","generation":"0"}]}`, false, false},
		{"outside prefix", `{"items":[{"name":"avatars/u10/a","generation":"1"}]}`, false, false},
		{"repeated token", `{"nextPageToken":"same"}`, false, false}, {"empty token", `{"nextPageToken":""}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			client := &http.Client{Transport: erasureTestTransport(func(r *http.Request) (*http.Response, error) {
				count++
				if count > 2 || r.Method != "GET" {
					t.Fatalf("unexpected cleanup call %s", r.Method)
				}
				return cleanupReply(200, tc.page), nil
			})}
			g := cleanupGoogle{client, compute.StaticTokenProvider{Token: "fixture"}}
			if err := g.gcsPrefix(ctx, "test", prefix, tc.verify); (err == nil) != tc.ok {
				t.Fatalf("got %v", err)
			}
		})
	}
	var calls []string
	client := &http.Client{Transport: erasureTestTransport(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("unauthorized GCS request")
		}
		calls = append(calls, r.Method+q.Get("generation"))
		if r.Method == "GET" {
			if q.Get("prefix") != prefix || q.Get("versions") != "true" {
				t.Fatal("unscoped listing")
			}
			if q.Get("pageToken") == "" {
				return cleanupReply(200, `{"items":[{"name":"avatars/u1/a","generation":"2"}],"nextPageToken":"two"}`), nil
			}
			return cleanupReply(200, one), nil
		}
		if q.Get("generation") == "" || q.Get("ifGenerationMatch") != q.Get("generation") || !strings.HasSuffix(r.URL.EscapedPath(), "/avatars%2Fu1%2Fa") {
			t.Fatal("unfenced deletion")
		}
		return cleanupReply(404, ""), nil
	})}
	g := cleanupGoogle{client, compute.StaticTokenProvider{Token: "fixture"}}
	if err := g.gcsPrefix(ctx, "test", prefix, false); err != nil || !slices.Equal(calls, []string{"GET", "GET", "DELETE2", "DELETE1"}) {
		t.Fatalf("cleanup %v %v", calls, err)
	}
}

func cleanupTestEnv(endpoint string) map[string]string {
	return map[string]string{
		"AWS_ACCESS_KEY_ID": "fixture", "AWS_SECRET_ACCESS_KEY": "fixture", "BLOB_STORE_BACKEND": "s3",
		"BLOB_S3_ENDPOINT": endpoint, "BLOB_S3_BUCKET": "assets", "BLOB_S3_WORKSPACE_BUCKET": "workspace",
		"MM_URL": endpoint, "MM_ADMIN_TOKEN": "fixture", "GIT_API_URL": endpoint + "/api/v1", "GIT_API_TOKEN": "fixture",
		"SECRET_STORE_ROOT_KEY": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=",
	}
}

func TestExternalCleanupS3(t *testing.T) {
	for _, mode := range []string{"ok", "residual", "foreign", "invalid", "empty-truncated", "partial-failure", "stuck"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			deletes := map[string]bool{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				prefix := r.URL.Query().Get("prefix")
				w.Header().Set("Content-Type", "application/xml")
				if r.Method == "GET" {
					if !r.URL.Query().Has("versions") {
						t.Error("expected version listing")
					}
					if deletes[r.URL.Path] && mode != "stuck" {
						fmt.Fprint(w, "<ListVersionsResult/>")
						return
					}
					if mode == "empty-truncated" {
						fmt.Fprint(w, "<ListVersionsResult><IsTruncated>true</IsTruncated></ListVersionsResult>")
						return
					}
					key, version := prefix+"object", "v1"
					if mode == "foreign" {
						key = "agent-imports/u10/object"
					}
					if mode == "invalid" {
						version = ""
					}
					fmt.Fprintf(w, "<ListVersionsResult><Version><Key>%s</Key><VersionId>%s</VersionId></Version><DeleteMarker><Key>%s</Key><VersionId>gone</VersionId></DeleteMarker></ListVersionsResult>", key, version, key)
					return
				}
				if mode == "residual" || mode == "foreign" || mode == "invalid" || mode == "empty-truncated" {
					t.Error("unexpected delete")
				}
				b, _ := io.ReadAll(r.Body)
				if r.Method != "POST" || !r.URL.Query().Has("delete") || !strings.Contains(string(b), "<VersionId>gone</VersionId>") || !strings.Contains(string(b), "<VersionId>v1</VersionId>") {
					t.Error("missing S3 version or delete marker")
				}
				deletes[r.URL.Path] = true
				if mode == "partial-failure" {
					fmt.Fprint(w, "<DeleteResult><Error><Code>Denied</Code></Error></DeleteResult>")
					return
				}
				fmt.Fprint(w, "<DeleteResult/>")
			}))
			defer srv.Close()
			d := deploymentReconciler{env: cleanupTestEnv(srv.URL)}
			err := d.cleanupStorage(t.Context(), userCleanup{UID: "u1"}, mode == "residual")
			if (err == nil) != (mode == "ok") {
				t.Fatalf("got %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if mode == "ok" && len(deletes) != 2 {
				t.Fatalf("deleted buckets %v", deletes)
			}
		})
	}
}

func TestExternalCleanupConnector(t *testing.T) {
	ctx := t.Context()
	key := cleanupTestEnv("")["SECRET_STORE_ROOT_KEY"]
	enc, err := secretstore.NewRootKeyEncryptor(key)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := enc.Encrypt(ctx, "synthetic & test", "")
	if err != nil {
		t.Fatal(err)
	}
	token, err := decryptGrant(ctx, map[string]string{"ENCRYPTION_ROOT_KEY": key}, payload)
	if err != nil {
		t.Fatal(err)
	}
	aad, err := secretstore.SecretEncryptionContext("user_secrets", "u1", "connector:google:refresh_token")
	if err != nil {
		t.Fatal(err)
	}
	v2Payload, err := enc.Encrypt(ctx, "synthetic & test", aad)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decryptGrant(ctx, map[string]string{"ENCRYPTION_ROOT_KEY": key}, v2Payload, aad); err != nil || got != "synthetic & test" {
		t.Fatalf("decryptGrant v2 AAD failed: got=%q err=%v", got, err)
	}
	if _, err := decryptGrant(ctx, map[string]string{"ENCRYPTION_ROOT_KEY": key}, v2Payload, "user_secrets:u2:connector:google:refresh_token"); err == nil {
		t.Fatal("expected cross-user AAD failure on decryptGrant")
	}
	client := &http.Client{Transport: erasureTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://oauth2.googleapis.com/revoke" || r.Method != "POST" || r.FormValue("token") != "synthetic & test" {
			t.Fatal("unexpected revocation request")
		}
		return cleanupReply(200, ""), nil
	})}
	if err := revokeGoogleGrant(ctx, client, token); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresExternalCleanup(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "external-erasure-fixture")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("cleanup_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	var mu sync.Mutex
	var calls []string
	var provisionConflict, userStillPresent bool
	// Retry after a partial cleanup. Only the reserved repo provisioned for the
	// project-coaches role remains. A missing repository is an idempotent 404.
	coachesRemain := true
	// A closing overtook the setup of this agent, so no credential is stored.
	halfAgentRemains, halfAgentErasable, lookupFails, proofFails := true, false, false, false
	storedAgentRemains := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/repos/") {
			switch r.URL.Path {
			case "/api/v1/repos/alice/project_coaches":
				if coachesRemain {
					coachesRemain = false
					w.WriteHeader(http.StatusNoContent)
					return
				}
			case "/api/v1/repos/alice/workspace", "/api/v1/repos/alice/system_config", "/api/v1/repos/alice/custom", "/api/v1/repos/alice/half", "/api/v1/repos/alice/taken", "/api/v1/repos/alice/b-proj-c", "/api/v1/repos/alice/unused", "/api/v1/repos/alice/late", "/api/v1/repos/alice/foreign", "/api/v1/repos/alice/x-proj-y":
			default:
				t.Errorf("unexpected repository deletion: %s", r.URL.Path)
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodDelete && r.URL.Path == "/api/v1/orgs/alice" && coachesRemain {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"message":"user still has ownership of repositories"}`)
			return
		}
		if r.URL.Path == "/v1/users/u1/provisioning" || r.URL.Path == "/v1/users/signup/provisioning" {
			var input struct {
				SourceRevision string `json:"sourceRevision"`
			}
			if r.Method != "DELETE" || r.Header.Get("Authorization") != "Bearer fixture" || json.NewDecoder(r.Body).Decode(&input) != nil || input.SourceRevision == "" || input.SourceRevision == "0" {
				t.Error("missing revision or authorization")
			}
			if provisionConflict {
				w.WriteHeader(409)
				return
			}
			w.WriteHeader(404)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v4/users/username/alice-proj-half-coach":
			if halfAgentRemains {
				fmt.Fprint(w, `{"id":"half-agent","is_bot":true}`)
				return
			}
		case "GET /api/v4/users/username/alice-proj-sample-coach":
			if lookupFails {
				w.WriteHeader(503)
				return
			}
			fmt.Fprint(w, `{"id":"person","is_bot":false}`)
			return
		case "GET /api/v4/users/username/alice-proj-b-proj-c-coach":
			fmt.Fprint(w, `{"id":"stored-shared","is_bot":true}`)
			return
		case "GET /api/v4/users/username/alice-proj-taken-coach":
			fmt.Fprint(w, `{"id":"neighbor-agent","is_bot":true}`)
			return
		case "GET /api/v4/users/username/alice-proj-late-coach":
			if _, err := pool.Exec(ctx, "INSERT INTO "+schema+".users(uid, slug) VALUES ('u6', 'alice-proj-late') ON CONFLICT DO NOTHING"); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `{"id":"late-agent","is_bot":true}`)
			return
		case "GET /api/v4/users/username/alice-proj-foreign-coach":
			fmt.Fprint(w, `{"id":"foreign-bot","is_bot":true}`)
			return
		case "GET /api/v4/users/agent":
			if storedAgentRemains {
				fmt.Fprint(w, `{"id":"agent","is_bot":true}`)
				return
			}
		case "GET /api/v4/users/stored-foreign", "GET /api/v4/users/stored-shared", "GET /api/v4/users/stored-twin":
			fmt.Fprint(w, `{"id":"bot","is_bot":true}`)
			return
		case "GET /api/v4/bots/agent":
			fmt.Fprint(w, `{"username":"alice-proj-sample-coach","owner_id":"admin","description":"Octogee project agent for alice/sample"}`)
			return
		case "GET /api/v4/bots/stored-twin":
			fmt.Fprint(w, `{"username":"alice-proj-sample-coach","owner_id":"someone","description":"Project agent"}`)
			return
		case "GET /api/v4/bots/half-agent":
			fmt.Fprint(w, `{"username":"alice-proj-half-coach","owner_id":"admin","description":"Project agent"}`)
			return
		case "GET /api/v4/bots/neighbor-agent":
			fmt.Fprint(w, `{"username":"alice-proj-taken-coach","owner_id":"admin","description":"Project agent"}`)
			return
		case "GET /api/v4/bots/stored-shared":
			fmt.Fprint(w, `{"username":"alice-proj-b-proj-c-coach","owner_id":"admin","description":"Project agent"}`)
			return
		case "GET /api/v4/bots/late-agent":
			fmt.Fprint(w, `{"username":"alice-proj-late-coach","owner_id":"admin","description":"Project agent"}`)
			return
		case "GET /api/v4/users/username/alice-proj-x-proj-y-coach":
			fmt.Fprint(w, `{"id":"older-agent","is_bot":true}`)
			return
		case "GET /api/v4/bots/older-agent":
			fmt.Fprint(w, `{"username":"alice-proj-x-proj-y-coach","owner_id":"admin","description":"Octogee project agent for alice-proj-x/y"}`)
			return
		case "GET /api/v4/bots/stored-foreign":
			fmt.Fprint(w, `{"username":"reminders","owner_id":"someone","description":"Reminders"}`)
			return
		case "DELETE /api/v4/users/agent":
			storedAgentRemains = false
		case "DELETE /api/v4/users/stored-foreign", "DELETE /api/v4/users/stored-twin", "DELETE /api/v4/users/stored-shared", "DELETE /api/v4/users/late-agent", "DELETE /api/v4/users/older-agent":
			t.Errorf("deleted an account that is not proven to be the customer's: %s", r.URL.Path)
		case "GET /api/v4/bots/foreign-bot":
			if proofFails {
				w.WriteHeader(503)
				return
			}
			fmt.Fprint(w, `{"owner_id":"someone","description":"Reminders"}`)
			return
		case "GET /api/v4/users/me":
			fmt.Fprint(w, `{"id":"admin"}`)
			return
		case "DELETE /api/v4/users/foreign-bot":
			t.Error("deleted a bot that no agent setup created")
		case "DELETE /api/v4/users/neighbor-agent":
			t.Error("deleted the agent of another customer")
		case "DELETE /api/v4/users/person":
			t.Error("deleted a person who has the name of an agent")
		case "DELETE /api/v4/users/half-agent":
			if !halfAgentErasable {
				w.WriteHeader(500)
				return
			}
			halfAgentRemains = false
		}
		if r.URL.Query().Has("versions") {
			fmt.Fprint(w, "<ListVersionsResult/>")
			return
		}
		if r.Method == "GET" {
			if strings.HasSuffix(r.URL.Path, "/channels") {
				fmt.Fprint(w, `[{"id":"public","type":"O"},{"id":"direct","type":"D"}]`)
				return
			}
			if userStillPresent {
				w.WriteHeader(200)
				return
			}
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	metrics := adminapi.NewMetricsRegistry()
	inDoubt := func(want int) {
		t.Helper()
		if row := fmt.Sprintf("\nglm_erasure_agents_in_doubt_total %d\n", want); !strings.Contains(metrics.Render(), row) {
			t.Fatalf("metrics do not have %q", row)
		}
	}
	d := deploymentReconciler{store: db, env: cleanupTestEnv(srv.URL), metrics: metrics}
	d.env["PROVISIONING_SERVICE_URL"] = srv.URL
	d.env["PROVISIONING_SERVICE_TOKEN_PATH"] = t.TempDir() + "/token"
	check(os.WriteFile(d.env["PROVISIONING_SERVICE_TOKEN_PATH"], []byte("fixture\n"), 0600))
	exec := func(sql string) { t.Helper(); _, err := pool.Exec(ctx, d.cleanupSQL(sql)); check(err) }
	exec(`
 INSERT INTO $schema.users(uid,slug,lifecycle_status,lifecycle_deletion_id,agent_store_shard_id)
 VALUES ('u1','alice','deletion_scheduled','d1','agent_store_01'),('u2',null,'deletion_scheduled','d2',null);
 INSERT INTO $schema.user_accounts(uid,name,email,created_at) VALUES ('u1','alice','alice@example.test',1);
 INSERT INTO $schema.user_deletion_jobs(deletion_id,version,uid,slug,status,requested_by,requested_at,erase_after,erasure_operation_id,suspension_operation_id,current_gateway_id)
 VALUES ('d1',1,'u1','alice','suspending','operator',1,2,'erase','suspend','shared-old'),
 ('d2',1,'u2',null,'suspending','operator',1,2,'erase2','suspend2',null);
 INSERT INTO $schema.workspaces(slug,id,owner_uid,channel_host_team_id) VALUES ('alice','ws','u1','team');
 INSERT INTO $schema.workspace_projects(workspace_slug,project_slug,owner_uid,git_repo) VALUES ('alice','sample','u1','custom'),('alice','half','u1',null),('alice','taken','u1',null),('alice','b-proj-c','u1',null),('alice','unused','u1',null),('alice','late','u1',null),('alice','foreign','u1',null),('alice','x-proj-y','u1',null);
 INSERT INTO $schema.workspace_channels(workspace_slug,channel_id,kind,channel_host_channel_id) VALUES ('alice','admin','O','admin-channel');
 INSERT INTO $schema.user_agent_identities(uid) VALUES ('u1');
 INSERT INTO $schema.channel_identities(channel_provider,channel_installation,external_user_id,owner_kind,owner_id)
 VALUES ('managed','default','coach','agent','u1'),('managed','default','owner','user','u1');
 INSERT INTO $schema.user_secrets(uid,secret_id,channel_host_user_id,personal_token) VALUES ('u1','projectAgentMattermost-sample','agent','synthetic'),('u1','projectAgentMattermost-b-proj-c','stored-shared','synthetic'),('u1','projectAgentMattermost-unused','stored-foreign','synthetic'),('u1','projectAgentMattermost-twin','stored-twin','synthetic');
 INSERT INTO $schema.runtime_secrets(name) VALUES ('byok-alice-openai'),('byosub-u1-google'),('byosub-u2-google');
 INSERT INTO $schema.agent_imports(uid,import_id,kind,status,created_at,updated_at,record) VALUES ('u1','imp','import','done',1,1,'{}');
 `)
	exec(`
 INSERT INTO $schema.users(uid,slug) VALUES ('u3','alice-proj-taken'),('u4','alice-proj-b'),('u5','alice-proj-unused');
 INSERT INTO $schema.workspaces(slug,id,owner_uid) VALUES ('alice-proj-b','ws4','u4');
 `)
	load := func(id string) platformstate.UserDeletionJob {
		t.Helper()
		job, err := db.Jobs.GetDeletion(ctx, id)
		check(err)
		return *job
	}
	unclaimed, err := d.userCleanupContext(ctx, load("d2"))
	check(err)
	if unclaimed["slug"] != "" || unclaimed["email"] != nil {
		t.Fatal("wrong unclaimed context")
	}
	job := load("d1")
	data, err := d.userCleanupContext(ctx, job)
	check(err)
	if data["email"] != "alice@example.test" || data["currentGatewayId"] != "shared-old" || data["agentStoreShardId"] != "agent_store_01" || data["mmCoachUserId"] != "coach" || data["mmUserId"] != "owner" {
		t.Fatalf("missing cleanup ids: %v", data)
	}
	if ids := data["agentImportIds"].([]any); len(ids) != 1 || ids[0] != "imp" {
		t.Errorf("missing imports: %v", ids)
	}
	check(db.Jobs.PatchDeletion(ctx, job.DeletionID, map[string]any{"cleanupContext": data}, nil))
	job = load("d1")
	check(d.blockUserSignIn(ctx, job))
	if err := d.revokeUserCredentials(ctx, job); err == nil {
		t.Fatal("a failed removal of an agent without a credential was not reported")
	}
	if _, err := d.verifyUserExternal(ctx, job); err == nil {
		t.Fatal("remaining agent without a credential accepted")
	}
	mu.Lock()
	halfAgentErasable, lookupFails = true, true
	mu.Unlock()
	if err := d.revokeUserCredentials(ctx, job); err == nil {
		t.Fatal("a failed lookup was not reported")
	}
	mu.Lock()
	if halfAgentRemains || storedAgentRemains {
		t.Fatal("a failed lookup kept an agent of the customer")
	}
	lookupFails = false
	mu.Unlock()
	check(d.revokeUserCredentials(ctx, job))
	check(d.revokeUserCredentials(ctx, job))
	var names []string
	check(pool.QueryRow(ctx, d.cleanupSQL(`SELECT ARRAY(SELECT name FROM $schema.runtime_secrets)`)).Scan(&names))
	if !slices.Equal(names, []string{"byosub-u2-google"}) {
		t.Fatalf("unexpected secret names %v", names)
	}
	agent, err := db.Secrets.Get(ctx, "u1", "projectAgentMattermost-sample")
	check(err)
	if agent != nil {
		t.Fatal("agent credentials remain")
	}
	exec(`
 UPDATE $schema.users SET lifecycle_status='erasing' WHERE uid='u1';
 UPDATE $schema.user_deletion_jobs SET status='hibernating' WHERE uid='u1';
 INSERT INTO $schema.chat_artifact_jobs(artifact_id,owner_uid,workspace_slug,workspace_owner_uid,status,attempt,job,created_at,updated_at)
 VALUES(repeat('a',64),'u1','alice','u1','ready',0,'{}','1','2');
 `)
	if err := d.eraseUserExternal(ctx, job); err == nil {
		t.Fatal("stale job accepted")
	}
	job = load("d1")
	if err := d.eraseUserExternal(ctx, job); err == nil {
		t.Fatal("new artifact was not reserved")
	}
	data, err = d.userCleanupContext(ctx, job)
	check(err)
	check(db.Jobs.PatchDeletion(ctx, "d1", map[string]any{"cleanupContext": data}, nil))
	job = load("d1")
	mu.Lock()
	provisionConflict = true
	before := len(calls)
	mu.Unlock()
	if err := d.eraseUserExternal(ctx, job); err == nil {
		t.Fatal("provisioning conflict ignored")
	}
	mu.Lock()
	if len(calls) != before+1 {
		t.Fatal("cleanup continued after provisioning conflict")
	}
	provisionConflict = false
	before = len(calls)
	mu.Unlock()
	wrongOwner := job
	wrongOwner.UID = new("u2")
	wrongOwner.CleanupContext = maps.Clone(job.CleanupContext)
	wrongOwner.CleanupContext["uid"] = "u2"
	wrongOwner.CleanupContext["projectAgentCredentialDocPaths"] = []any{}
	if err := d.eraseUserExternal(ctx, wrongOwner); err == nil {
		t.Fatal("changed workspace owner accepted")
	}
	mu.Lock()
	if len(calls) != before {
		t.Fatal("external actions on a reassigned workspace")
	}
	halfAgentRemains = true
	mu.Unlock()
	check(d.eraseUserExternal(ctx, job))
	mu.Lock()
	if halfAgentRemains {
		t.Fatal("the final erasure left an agent that a late setup made")
	}
	mu.Unlock()
	check(d.eraseUserExternal(ctx, job))
	mu.Lock()
	userStillPresent = true
	mu.Unlock()
	if _, err := d.verifyUserExternal(ctx, job); err == nil {
		t.Fatal("remaining chat user accepted")
	}
	mu.Lock()
	userStillPresent, lookupFails = false, true
	mu.Unlock()
	if _, err := d.verifyUserExternal(ctx, job); err == nil {
		t.Fatal("the final check ignored a failed lookup")
	}
	mu.Lock()
	lookupFails, proofFails = false, true
	mu.Unlock()
	if _, err := d.verifyUserExternal(ctx, job); err == nil {
		t.Fatal("the final check ignored a bot whose creator it could not read")
	}
	mu.Lock()
	proofFails = false
	mu.Unlock()
	d.now = time.Now
	claim := map[string]any{"uid": "u1", "deletionId": "d1"}
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "suspend", "kind": "suspend-user", "status": "succeeded", "createdAt": 1, "completedAt": 2, "input": claim}))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "erase", "kind": "erase-user", "status": "running", "createdAt": 1, "startedAt": 2, "input": claim}))
	erase, err := db.Journal.GetOperation(ctx, "erase")
	check(err)
	check(db.Jobs.PatchDeletion(ctx, "d1", map[string]any{"suspendedAt": 2, "archiveId": "archive"}, nil))
	exec(`UPDATE $schema.chat_artifact_jobs SET status='processing' WHERE owner_uid='u1';
 UPDATE $schema.users SET lifecycle_suspended_at=2, lifecycle_erase_after=2 WHERE uid='u1'`)
	job = load("d1")
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	err = d.completeErasure(ctx, *erase, &job)
	slog.SetDefault(previous)
	if err == nil {
		t.Fatal("finished during an active artifact lease")
	}
	if !strings.Contains(logged.String(), "chatUserId=stored-foreign") {
		t.Fatal("a crash after the receipt would lose the accounts in doubt")
	}
	inDoubt(0)
	exec(`UPDATE $schema.chat_artifact_jobs SET status='ready' WHERE owner_uid='u1'`)
	check(d.completeErasure(ctx, *erase, &job))
	if receipt := load("d1"); receipt.ReceiptFor("u1") != "verified" {
		t.Fatal("missing verified completion")
	}
	inDoubt(7)
	t.Run("unclaimed signup through worker", func(t *testing.T) {
		now := time.Now().Add(-time.Minute)
		d.now = func() time.Time { return now }
		const uid = "signup"
		if err := db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}); err != nil {
			t.Fatal(err)
		}
		plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: uid, Actor: "operator", Now: now.UnixMilli(), EraseNow: true})
		if err != nil {
			t.Fatal(err)
		}
		restarted := false
		for range 7 {
			if err := d.operationTick(ctx); err != nil {
				t.Fatal(err)
			}
			receipt, err := db.Jobs.GetDeletion(ctx, plan.DeletionID)
			if err != nil || receipt == nil {
				t.Fatalf("missing job: %v", err)
			}
			if !restarted && receipt.Status == "hibernating" {
				op, err := db.Journal.GetOperation(ctx, plan.ErasureOperationID)
				check(err)
				if op.Status == "running" {
					// Interrupt external cleanup after the irreversible local claim. The
					// next leader must retain the original operation and its startedAt.
					mu.Lock()
					provisionConflict = true
					mu.Unlock()
					err = d.operationTick(ctx)
					mu.Lock()
					provisionConflict = false
					mu.Unlock()
					if err == nil || !strings.Contains(err.Error(), "provisioning cleanup returned HTTP 409") {
						t.Fatalf("expected interrupted cleanup: %v", err)
					}
					retried, err := db.Journal.GetOperation(ctx, op.ID)
					check(err)
					if retried.NextAttemptAt == nil || retried.StartedAt == nil || *retried.StartedAt != *op.StartedAt || len(retried.AttemptHistory) != 1 {
						t.Fatal("missing fenced cleanup retry")
					}
					now = now.Add(20 * time.Minute)
					_, err = loops.ResumeOrphanedOperations(ctx, loops.ResumeOrphanedDeps{Store: db, ControllerStartedAt: now.UnixMilli(), Now: d.now})
					check(err)
					_, err = loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: db, Now: d.now})
					check(err)
					retained, err := db.Journal.GetOperation(ctx, op.ID)
					check(err)
					if retained == nil || retained.Status != "running" || retained.Revision != retried.Revision || retained.StartedAt == nil || op.StartedAt == nil || *retained.StartedAt != *op.StartedAt {
						t.Fatal("lost the in-flight erasure claim on restart or staleness check")
					}
					restarted = true
				}
			}
			if receipt.ReceiptFor(uid) == "verified" {
				if !restarted {
					t.Fatal("did not exercise running erasure restart")
				}
				if receipt.CleanupContext != nil || receipt.UID != nil {
					t.Fatal("receipt kept private scope")
				}
				if user, err := db.Users.Get(ctx, uid); err != nil || user != nil {
					t.Fatalf("user remains: %v", err)
				}
				if suspend, err := db.Journal.GetOperation(ctx, plan.SuspensionOperationID); err != nil || suspend != nil {
					t.Fatalf("suspension remains: %v", err)
				}
				if erase, err := db.Journal.GetOperation(ctx, plan.ErasureOperationID); err != nil || erase == nil || erase.Status != "succeeded" || len(erase.Input) > 0 {
					t.Fatalf("erase not finalized: %v", err)
				}
				return
			}
		}
		t.Fatal("account erasure did not converge")
	})
	t.Run("OpenShell scope conflict", func(t *testing.T) { testOpenShellScopeConflict(t, db) })
	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{"DELETE /v1/users/signup/provisioning", "PUT /api/v4/users/owner/active", "POST /api/v4/users/owner/sessions/revoke/all", "PATCH /api/v1/admin/users/ws-alice", "PATCH /api/v1/admin/users/gw-alice",
		"DELETE /api/v1/repos/alice/custom", "DELETE /api/v1/repos/alice/project_coaches", "DELETE /api/v1/orgs/alice", "DELETE /api/v4/users/coach", "DELETE /api/v4/users/agent",
		"DELETE /api/v4/channels/admin-channel", "DELETE /api/v4/channels/public", "DELETE /api/v4/teams/team", "GET /api/v4/users/owner"} {
		if !slices.Contains(calls, want) {
			t.Errorf("missing call %s", want)
		}
	}
	if slices.Contains(calls, "DELETE /api/v4/channels/direct") {
		t.Error("direct channel deleted")
	}
}
