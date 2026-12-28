package brokers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

func TestPostgresControl(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-control-test")
	must(err)
	defer pool.Close()
	schema := fmt.Sprintf("control_test_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	must(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); must(err) }()
	enc, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	must(err)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema, Encryptor: enc})
	const id = "abcdefghijklmnopqrstuvwxyz"
	const post = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	viewer, coach := "aaaaaaaaaaaaaaaaaaaaaaaaaa", "cccccccccccccccccccccccccc"
	now := time.UnixMilli(1700000000000)
	clock := func() time.Time { return now }
	for uid, slug := range map[string]string{"u1": "alice", "u2": "bruno"} {
		must(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(1)}))
		must(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: record{}, CreatedAt: int64(1), ProvisioningStartedAt: int64(2)}))
	}
	must(db.Users.Patch(ctx, "u2", record{"mattermostUserId": viewer}, nil))
	must(db.Workspaces.Put(ctx, record{"slug": "alice", "id": "ws1", "ownerUid": "u1", "ownerActive": true}))
	must(db.Workspaces.PutMember(ctx, record{"workspaceSlug": "alice", "uid": "u2", "role": "member", "mattermostUserId": viewer, "mattermostChannelId": id, "canonicalSource": "mattermost-general", "canonicalState": "active"}))
	must(db.Workspaces.PutChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: "alice"}, record{"channelId": "general", "kind": "general", "mattermostChannelId": id}))
	must(db.Secrets.Put(ctx, "u2", platformstate.UserSecret{SecretID: platformstate.UserMattermostSecretID, PersonalToken: "fixture", MattermostUserID: &viewer}))
	must(db.Secrets.Put(ctx, "u1", platformstate.UserSecret{SecretID: platformstate.DefaultAgentMattermostSecretID, PersonalToken: "coach-fixture", MattermostUserID: &coach}))
	must(db.Gateways.CreateRoot(ctx, record{"gatewayId": "gw1", "createdAt": 1000, "createdBy": "op", "updatedAt": 1000, "updatedBy": "op", "latestRelease": 1, "liveRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "standard", "ownerUid": "u1", "builderSlug": "alice", "builderAccess": record{"controlUiEnabled": true, "controlIdentity": "per-user"}}))
	reg, err := (controlGatewayFixture{now: now.UnixMilli()}).GetFleetRegistry(ctx, "gw1")
	must(err)
	must(db.FleetRegistry.Create(ctx, record{"gatewayId": "gw1", "release": 1, "lifecycle": "serving", "createdAt": 1000, "runtime": "gce-vm", "vm": record{"instanceId": "123", "status": "RUNNING", "startedAt": 1000}, "helm": record{}, "heartbeat": reg.Heartbeat, "lastError": record{}}))
	must(db.Transaction(ctx, platformstate.TransactionOptions{Label: "control-fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{UID: "u1", Slug: "alice", GatewayID: "gw1", State: "serving", Source: "onboarding", Epoch: 1, CreatedAt: 1000, UpdatedAt: 1000}); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u1", record{"gatewayId": "gw1", "gatewayAssignedAt": 1000}, nil)
	}))
	mm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			w.WriteHeader(403)
			return
		}
		var data record
		switch r.URL.Path {
		case "/api/v4/users/me":
			data = record{"id": viewer}
		case "/api/v4/channels/" + id + "/members/" + viewer:
			data = record{"user_id": viewer, "channel_id": id}
		case "/api/v4/channels/" + id:
			data = record{"id": id, "type": "P", "delete_at": 0}
		case "/api/v4/posts/" + post:
			data = record{"id": post, "channel_id": id, "user_id": viewer}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(data)
	}))
	defer mm.Close()
	verify := func(context.Context, string) (middleware.AuthUser, error) { return middleware.AuthUser{UID: "u2"}, nil }
	sizing := func(context.Context, string) (string, error) { return "builder", nil }
	runtime := OpenClawRuntimeDeps{DB: db, Store: &RuntimeStore{DB: db}, ReadSizingKey: sizing, MMInternalURL: mm.URL, Now: clock}
	store := &publicroutes.UserGatewayStore{DB: db}
	members, err := store.ListWorkspaceMembersForUID(ctx, "u2")
	must(err)
	if len(members) != 1 || !publicroutes.IsCanonicalWorkspaceMembership(&members[0]) {
		t.Fatal("canonical membership missing")
	}
	mux := http.NewServeMux()
	publicroutes.MountClusterRoutes(mux, publicroutes.ClusterMountConfig{UserGatewaysHandler: publicroutes.NewUserGatewaysHandler(publicroutes.UserGatewaysDeps{Store: store, VerifyToken: verify, ReadSizingKey: sizing, APIPublicURL: "https://api.example.test", Now: clock})})
	const prefix = "/internal/openclaw-control"
	mux.Handle(prefix+"/", http.StripPrefix(prefix, NewOpenClawControlBrokerHandler(OpenClawControlDeps{Runtime: runtime, LoadProfile: func(context.Context, string) (record, error) {
		return record{"displayName": "Bruno", "avatar": nil}, nil
	}})))
	const ready = "/internal/channel-agent-readiness"
	mux.Handle(ready+"/", http.StripPrefix(ready, middleware.RequireAuthenticatedUser(verify, NewChannelReadinessAuthorizationBrokerHandler(AuthBrokersDeps{Store: readinessUsers{users: store}, VerifyChannelReady: runtime.ChannelReadiness}))))
	tenant := middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1", PodName: "octogee-gateway-gw1-aa", PodUID: "pod1"}
	handler := middleware.NewTenantEnforcementMiddleware(middleware.TenantEnforcementOptions{Store: &middleware.PlatformStateTenantAdapter{Store: db}}, mux)
	call := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(middleware.WithBoundTenant(ctx, tenant), http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer synthetic")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	check := func(path, body string, status int, contains string) {
		t.Helper()
		r := call(path, body)
		if r.Code != status || !strings.Contains(r.Body.String(), contains) {
			t.Fatalf("%s got %d want %d containing %s", path, r.Code, status, contains)
		}
	}
	const mint = "/api/builder/gateways/gw1/openclaw-ticket"
	mintTicket := func() string {
		t.Helper()
		m := call(mint, "")
		if m.Code != 201 {
			t.Fatalf("mint %d %s", m.Code, m.Body)
		}
		var grant struct {
			LaunchURL string `json:"launchUrl"`
		}
		must(json.Unmarshal(m.Body.Bytes(), &grant))
		ticket, ok := strings.CutPrefix(grant.LaunchURL, "https://api.example.test/g/gw1/openclaw/launch/")
		if !ok || len(ticket) != 43 {
			t.Fatal("invalid launch URL")
		}
		return ticket
	}
	ticket := mintTicket()
	if stored, err := db.Access.GetControlTicket(ctx, ticket); err != nil || stored != nil {
		t.Fatalf("the ticket itself is stored: %v, %v", stored, err)
	}
	const base = `{"gatewayId":"gw1","revisionId":"gw1","sessionId":"12345678-1234-4234-8234-123456789abc"`
	exchange := base + `,"ticket":"` + ticket + `"}`
	check(prefix+"/redeem", strings.Replace(exchange, `"revisionId":"gw1"`, `"revisionId":"other"`, 1), 403, "forbidden")
	check(prefix+"/redeem", base+`,"ticket":"a","extra":true}`, 400, "invalid-request")
	check(prefix+"/redeem", base+`,"ticket":"`+strings.Repeat("x", 16<<10)+`"}`, 413, "request-too-large")
	minted := now
	now = minted.Add(publicroutes.OpenClawControlTicketTTL - time.Millisecond)
	check(prefix+"/redeem", exchange, 409, "gateway-not-ready")
	now = minted.Add(publicroutes.OpenClawControlTicketTTL)
	check(prefix+"/redeem", exchange, 404, "ticket-invalid")
	now = minted
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- call(prefix+"/redeem", exchange) }()
	}
	a, b := <-results, <-results
	if a.Code == 404 {
		a, b = b, a
	}
	if a.Code != 200 || b.Code != 404 {
		t.Fatalf("double spend: %d %s / %d %s", a.Code, a.Body, b.Code, b.Body)
	}
	var response record
	must(json.Unmarshal(a.Body.Bytes(), &response))
	if response["uid"] != "u2" || response["workspaceSlug"] != "alice" || response["gatewayId"] != "gw1" || response["revisionId"] != "gw1" || positiveTime(response["expiresAt"]) != now.Add(time.Hour).UnixMilli() {
		t.Fatal("incomplete redemption")
	}
	check(prefix+"/authorize", base+"}", 204, "")
	check(prefix+"/redeem", exchange, 404, "ticket-invalid")
	check(prefix+"/authorize", strings.Replace(base, "12345678", "92345678", 1)+"}", 404, "session-invalid")
	check(prefix+"/mattermost/channels", base+"}", 200, `[{"channelId":"`+id+`"}]`)
	channel := base + `,"channelId":"` + id + `"`
	check(prefix+"/mattermost/authorize", channel+`,"requireActiveLedger":true}`, 200, `"agentMmUserId":"`+coach+`"`)
	check(prefix+"/profile", channel+`,"postId":"`+post+`"}`, 200, `"username":"bruno"`)
	const request = `{"gatewayId":"gw1","channelId":"` + id + `"}`
	check(ready+"/authorize", request, 200, `"vmStartedAt":1000`)
	check(ready+"/authorize", strings.Replace(request, "gw1", "gw2", 1), 403, "tenant-enforcement")
	check(ready+"/authorize", strings.Replace(request, id, post, 1), 404, "not_found")
	check(prefix+"/mattermost/authorize", base+`,"channelId":"`+post+`"}`, 404, "channel-unavailable")
	now = now.Add(16 * time.Second)
	check(mint, "", 409, "gateway-not-ready")
	check(prefix+"/authorize", base+"}", 204, "")
	must(db.FleetRegistry.Patch(ctx, "gw1", record{"vm": record{"status": "STOPPED"}}, nil))
	check(ready+"/authorize", request, 503, `"retryable":true`)
	must(db.Workspaces.DeleteMember(ctx, "alice", "u2"))
	check(prefix+"/authorize", base+"}", 403, "capability-disabled")
	check(mint, "", 404, "not-found")
}

type readinessUsers struct {
	AuthBrokersStore
	users *publicroutes.UserGatewayStore
}

func (r readinessUsers) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return r.users.GetUser(ctx, uid)
}
