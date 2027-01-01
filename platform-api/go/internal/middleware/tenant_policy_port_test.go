package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const fallThroughDenial = "route is not admitted for gateway tenants and the request names no owned user, slug, gateway, or flow"

var (
	walterTenant   = BoundTenant{Kind: "gateway", GatewayID: "walter", OwnerUID: "owner-walter"}
	walterPod      = BoundTenant{Kind: "gateway", GatewayID: "walter", OwnerUID: "owner-walter", PodName: "octogee-gateway-walter-r2-5bc5949d46-p946t", PodUID: "b0de5f4c-2d38-4dc9-9bb7-3f20a0d7beef"}
	walterRetired  = BoundTenant{Kind: "gateway", GatewayID: "walter", OwnerUID: "owner-walter", PodName: "octogee-gw-walter", PodUID: "4242", FinalHomeCheckpoint: true}
	fixtureProduct = ProductTenantRoutes{
		PlatformActorRoutes: map[string][]string{
			"cron":       {"/internal/product-jobs/first", "/internal/product-jobs/second", "/internal/product-fanout"},
			"llm-broker": {"/internal/product-events"},
		},
		UserTargetedRoutes:     []string{"/api/product-ingest"},
		PlatformOnlyRoutes:     []string{"/internal/product-fanout"},
		TenantBoundAPIRoutes:   []string{"/api/product-ingest"},
		SelfScopedBrokerRoutes: []string{"/internal/product-broker/list"},
	}
)

func platformTenant(actor string) *BoundTenant {
	return &BoundTenant{Kind: "platform", Actor: actor}
}

func tenantPtr(t BoundTenant) *BoundTenant {
	return &t
}

func strPtr(s string) *string {
	return &s
}

func tenantFixtureStore() *mockTenantStore {
	alice := platformstate.PlatformUserRecord{UID: "alice", Slug: strPtr("alice"), Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "walter"}}
	victim := platformstate.PlatformUserRecord{UID: "victim", Slug: strPtr("victim"), Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "other"}}
	return &mockTenantStore{
		roots:      map[string]*platformstate.GatewayRoot{},
		saToRoot:   map[string]*platformstate.GatewayRoot{},
		users:      map[string]*platformstate.PlatformUserRecord{"alice": &alice, "victim": &victim},
		slugUsers:  map[string]*platformstate.PlatformUserRecord{"alice": &alice, "victim": &victim},
		gwUsers:    map[string][]platformstate.PlatformUserRecord{"walter": {alice}, "other": {victim}},
		fleet:      map[string]*platformstate.FleetRegistryRecord{},
		vmLookup:   map[string]string{},
		inboundMig: map[string]bool{},
	}
}

type tenantPolicyFixture struct {
	store         *mockTenantStore
	routes        ProductTenantRoutes
	flows         map[string]string
	handlerStatus int
	denials       []TenantDenial
	access        []TenantAccessRecord
	reportDenials bool
}

func newTenantPolicyFixture() *tenantPolicyFixture {
	return &tenantPolicyFixture{store: tenantFixtureStore(), routes: fixtureProduct, flows: map[string]string{}, handlerStatus: http.StatusOK, reportDenials: true}
}

func (f *tenantPolicyFixture) handler(t *testing.T, tenant *BoundTenant) http.Handler {
	t.Helper()
	policy := TenantEnforcementOptions{
		Store:         f.store,
		ProductRoutes: f.routes,
		ReadFlowGateway: func(_ context.Context, flowID string) (string, error) {
			return f.flows[flowID], nil
		},
		OnAccess: func(record TenantAccessRecord) { f.access = append(f.access, record) },
	}
	if f.reportDenials {
		policy.OnDenied = func(_ context.Context, denial TenantDenial) { f.denials = append(f.denials, denial) }
	}
	routes := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		server.WriteJSON(w, f.handlerStatus, map[string]any{"ok": true})
	})
	enforced, err := NewTenantRouter(policy, InternalUpstreamProxyOptions{}, routes)
	if err != nil {
		t.Fatal(err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tenant != nil {
			r = r.WithContext(WithBoundTenant(r.Context(), *tenant))
		}
		enforced.ServeHTTP(w, r)
	})
}

func (f *tenantPolicyFixture) call(t *testing.T, tenant *BoundTenant, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	f.handler(t, tenant).ServeHTTP(rec, req)
	return rec
}

func configuredWalterRoot(change func(*platformstate.GatewayRoot)) *platformstate.GatewayRoot {
	root := &platformstate.GatewayRoot{GatewayID: "walter", DesiredStatus: "running", GatewayClass: "isolated", OwnerUID: strPtr("owner-walter"), BuilderSlug: strPtr("victim"), ServiceAccountName: strPtr("octogee-gw-walter")}
	if change != nil {
		change(root)
	}
	return root
}

type policyRow struct {
	name         string
	tenant       *BoundTenant
	method, path string
	body         string
	want         int
}

func runPolicyRows(t *testing.T, setup func(*tenantPolicyFixture), rows []policyRow) {
	t.Helper()
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f := newTenantPolicyFixture()
			if setup != nil {
				setup(f)
			}
			method := row.method
			if method == "" {
				method = http.MethodPost
			}
			rec := f.call(t, row.tenant, method, row.path, row.body)
			if rec.Code != row.want {
				t.Fatalf("%s %s %s = %d, want %d: %s", method, row.path, row.body, rec.Code, row.want, rec.Body.String())
			}
		})
	}
}

func TestTenantEnforcementRefusesUnboundCallersBeforeRouteHandlers(t *testing.T) {
	f := newTenantPolicyFixture()
	req := httptest.NewRequest(http.MethodPost, "/internal/product-jobs/first", strings.NewReader(`{}`))
	req.Header.Set("X-Internal-Service-Key", "platform-key")
	legacy := httptest.NewRecorder()
	f.handler(t, nil).ServeHTTP(legacy, req)
	if legacy.Code != http.StatusForbidden {
		t.Fatalf("legacy service key = %d, want 403", legacy.Code)
	}

	rec := f.call(t, nil, http.MethodPost, "/internal/probe", `{"agentId":42}`)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"error": "forbidden: request carries no gateway tenant binding", "code": "tenant-enforcement"}
	if rec.Code != http.StatusForbidden || !reflect.DeepEqual(body, want) {
		t.Fatalf("unbound = %d %v, want 403 %v", rec.Code, body, want)
	}

	for _, path := range []string{"/internal/openclaw/notifications/final-reply", "/internal/voice/archive"} {
		if rec := f.call(t, nil, http.MethodPost, path, `{"gatewayId":"walter"}`); rec.Code != http.StatusForbidden {
			t.Fatalf("unbound %s = %d, want 403", path, rec.Code)
		}
	}
}

func TestTenantEnforcementAdmitsPlatformActorsOnlyOnTheirOwnRoutes(t *testing.T) {
	runPolicyRows(t, nil, []policyRow{
		{"cron on its first product job", platformTenant("cron"), "", "/internal/product-jobs/first", `{}`, 200},
		{"cron on its second product job", platformTenant("cron"), "", "/internal/product-jobs/second", `{}`, 200},
		{"cron on the platform-only social fanout", platformTenant("cron"), "", "/internal/product-fanout", `{"actorUid":"admin","type":"announcement","targetUserIds":[]}`, 200},
		{"cron on an unlisted internal route", platformTenant("cron"), "", "/internal/probe", `{}`, 403},
		{"cron on an artifact worker route", platformTenant("cron"), "", "/internal/chat-artifacts/claim", `{"workerId":"cron"}`, 403},
		{"cron on the broker product event", platformTenant("cron"), "", "/internal/product-events", `{"uid":"uid-alice"}`, 403},
		{"cron on npm cache authorization", platformTenant("cron"), "", "/internal/fleet/npm-cache-authorize", `{"token":"opaque"}`, 403},
		{"cron on a gateway final reply", platformTenant("cron"), "", "/internal/openclaw/notifications/final-reply", `{"gatewayId":"walter"}`, 403},
		{"cron on session context", platformTenant("cron"), "", "/internal/openclaw/activity/session-context", `{"agentId":"octogee-alice-coach","channelId":"mattermost-task-channel"}`, 403},
		{"cron on dispatch context", platformTenant("cron"), "", "/internal/openclaw/activity/dispatch-context", `{"agentId":"octogee-alice-coach"}`, 403},
		{"cron on voice archive custody", platformTenant("cron"), "", "/internal/voice/archive", `{"sessionId":"native"}`, 403},
		{"cron on a git key release", platformTenant("cron"), "", "/internal/fleet/git-key/release", `{"slug":"victim"}`, 403},
		{"artifact worker claim", platformTenant("artifact-worker"), "", "/internal/chat-artifacts/claim", `{"workerId":"artifact-worker-1"}`, 200},
		{"artifact worker lease", platformTenant("artifact-worker"), "", "/internal/chat-artifacts/" + strings.Repeat("a", 64) + "/lease", `{}`, 200},
		{"artifact worker on a product job", platformTenant("artifact-worker"), "", "/internal/product-jobs/first", `{}`, 403},
		{"broker product event", platformTenant("llm-broker"), "", "/internal/product-events", `{"uid":"uid-alice"}`, 200},
		{"broker on a product job", platformTenant("llm-broker"), "", "/internal/product-jobs/first", `{}`, 403},
		{"npm cache proxy authorization", platformTenant("npm-cache-proxy"), "", "/internal/fleet/npm-cache-authorize", `{"token":"opaque"}`, 200},
		{"npm cache proxy on a product event", platformTenant("npm-cache-proxy"), "", "/internal/product-events", `{"uid":"uid-alice"}`, 403},
	})

	noProduct := func(f *tenantPolicyFixture) { f.routes = ProductTenantRoutes{} }
	var rows []policyRow
	for _, actor := range []string{"cron", "glm-controller", "octogee-api", "llm-broker"} {
		for _, path := range []string{"/internal/product-jobs/first", "/internal/product-events", "/internal/product-fanout"} {
			rows = append(rows, policyRow{"without product routes " + actor + " on " + path, platformTenant(actor), "", path, `{}`, 403})
		}
	}
	rows = append(rows,
		policyRow{"without product routes the artifact worker keeps its claim", platformTenant("artifact-worker"), "", "/internal/chat-artifacts/claim", `{}`, 200},
		policyRow{"without product routes the npm cache proxy keeps its authorization", platformTenant("npm-cache-proxy"), "", "/internal/fleet/npm-cache-authorize", `{}`, 200},
		policyRow{"glm controller issues model keys", platformTenant("glm-controller"), "", "/internal/model-keys/issue", `{}`, 200},
		policyRow{"glm controller revokes model keys", platformTenant("glm-controller"), "", "/internal/model-keys/revoke", `{}`, 200},
		policyRow{"glm controller on assigned users", platformTenant("glm-controller"), "", "/internal/fleet/assigned-users", `{}`, 403},
		policyRow{"without product routes a gateway names itself on a product path", &walterTenant, "", "/internal/product-fanout", `{"gatewayId":"walter"}`, 200},
		policyRow{"without product routes a product broker is not self-scoped", &walterTenant, "", "/internal/product-broker/list", `{"agentId":"octogee-alice-coach","uid":"victim"}`, 403},
	)
	runPolicyRows(t, noProduct, rows)
}

func TestTenantEnforcementRefusesGatewayCallersOnPlatformOnlyRoutes(t *testing.T) {
	ksa := BoundTenant{Kind: "gateway", GatewayID: "walter", OwnerUID: "alice", SAName: "octogee-gw-walter", PodName: "octogee-gateway-walter-0", PodUID: "pod-1"}
	for _, routes := range []ProductTenantRoutes{{}, fixtureProduct} {
		for _, path := range []string{"/internal/model-keys/issue", "/internal/model-keys/revoke", "/internal/chat-artifacts", "/internal/chat-artifacts/job-1", "/internal/fleet/npm-cache-authorize", "/internal/platform/users/alice"} {
			f := newTenantPolicyFixture()
			f.routes = routes
			rec := f.call(t, &ksa, http.MethodPost, path, `{"gatewayId":"walter"}`)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "route is platform-only") {
				t.Fatalf("%s = %d %s, want 403 route is platform-only", path, rec.Code, rec.Body.String())
			}
		}
	}
	f := newTenantPolicyFixture()
	if rec := f.call(t, &walterTenant, http.MethodPost, "/internal/product-fanout", `{"gatewayId":"walter","actorUid":"alice","type":"announcement","targetUserIds":[]}`); rec.Code != http.StatusForbidden {
		t.Fatalf("gateway on the product social fanout = %d, want 403", rec.Code)
	}
}

func TestTenantEnforcementBindsGatewayCallersToTheirOwnGateway(t *testing.T) {
	ext := `"agentId":"octogee-alice-coach","requestId":"tool-1","provider":"brave","query":"octopus research"`
	rows := []policyRow{
		{"own gateway", &walterTenant, "", "/internal/probe", `{"gatewayId":"walter"}`, 200},
		{"foreign gateway", &walterTenant, "", "/internal/probe", `{"gatewayId":"other"}`, 403},
		{"foreign gateway in the query", &walterTenant, http.MethodGet, "/internal/probe?gatewayId=other", "", 403},
		{"web extension naming its gateway", &walterTenant, "", "/internal/fleet/agent/web-search", `{"gatewayId":"walter",` + ext + `}`, 200},
		{"web extension naming no gateway", &walterTenant, "", "/internal/fleet/agent/web-search", `{` + ext + `}`, 403},
		{"web extension naming a foreign gateway", &walterTenant, "", "/internal/fleet/agent/web-extract", `{"gatewayId":"other","urls":["https://example.com"],` + ext + `}`, 403},
		{"final reply for own gateway", &walterTenant, "", "/internal/openclaw/notifications/final-reply", `{"gatewayId":"walter"}`, 200},
		{"final reply for a foreign gateway", &walterTenant, "", "/internal/openclaw/notifications/final-reply", `{"gatewayId":"other"}`, 403},
		{"voice archive custody", &walterTenant, "", "/internal/voice/archive", `{"voiceGrant":"` + strings.Repeat("g", 43) + `","sessionId":"native","truncated":false}`, 200},
		{"voice archive naming a foreign gateway", &walterTenant, "", "/internal/voice/archive", `{"gatewayId":"other","sessionId":"native"}`, 403},
		{"workspace access for own gateway", &walterTenant, "", "/internal/fleet/workspace-access", `{}`, 200},
		{"workspace access for a foreign gateway", &walterTenant, "", "/internal/fleet/workspace-access", `{"gatewayId":"other"}`, 403},
		{"stale slug eviction", &walterTenant, "", "/internal/fleet/uid-for-slug", `{"gatewayId":"walter","slug":"departed"}`, 200},
		{"slug lookup for a foreign gateway", &walterTenant, "", "/internal/fleet/uid-for-slug", `{"gatewayId":"other","slug":"alice"}`, 403},
		{"computer agent context", &walterTenant, "", "/internal/computer/agent-context", `{"agentId":"octogee-alice-coach"}`, 200},
		{"new subscription flow", &walterTenant, "", "/internal/byok/byosub-flow", `{"flowId":"fresh-flow-123","agentId":"octogee-alice-coach","provider":"anthropic"}`, 200},
		{"new subscription flow for a foreign gateway", &walterTenant, "", "/internal/byok/byosub-flow", `{"gatewayId":"other","flowId":"fresh-flow-123","agentId":"octogee-alice-coach"}`, 403},
		{"egress mode with an empty body", &walterTenant, "", "/internal/fleet/computer-egress", `{}`, 200},
		{"egress mode", &walterTenant, "", "/internal/fleet/computer-egress", `{"mode":"desktop"}`, 200},
		{"egress mode for a foreign gateway", &walterTenant, "", "/internal/fleet/computer-egress", `{"gatewayId":"other","mode":"desktop"}`, 403},
	}
	selfScoped := map[string]string{
		"/internal/connectors/access-token":                   `,"uid":"victim","access":{"kind":"project","requestingUid":"owner-walter","workspaceSlug":"victim","projectSlug":"octo"}`,
		"/internal/byok/byosub-cred-syncback":                 `,"agentId":"octogee-alice-coach","provider":"openai","credential":"{}"`,
		"/internal/byok/agent-usage-status":                   `,"agentId":"octogee-alice-coach"`,
		"/internal/byok/broker-inspect":                       `,"agentId":"octogee-alice-coach"`,
		"/internal/openclaw/activity/session-context":         `,"agentId":"octogee-alice-coach","channelId":"mattermost-task-channel"`,
		"/internal/openclaw/activity/dispatch-context":        `,"agentId":"octogee-alice-coach"`,
		"/internal/openclaw-control/redeem":                   `,"uid":"victim"`,
		"/internal/openclaw-control/authorize":                `,"uid":"victim"`,
		"/internal/openclaw-control/profile":                  `,"uid":"victim"`,
		"/internal/openclaw-control/tool-conversation":        `,"uid":"victim"`,
		"/internal/openclaw-control/mattermost/authorize":     `,"uid":"victim"`,
		"/internal/openclaw-control/mattermost/channels":      `,"uid":"victim"`,
		"/internal/voice/conversation":                        `,"uid":"victim","channelId":"` + strings.Repeat("c", 26) + `","text":"hello"`,
		"/internal/voice/turn":                                `,"uid":"victim","channelId":"` + strings.Repeat("c", 26) + `","text":"hello"`,
		"/internal/fleet/user-snapshot":                       `,"uid":"victim"`,
		"/internal/fleet/configured-builder-bootstrap":        `,"revisionId":"walter-r2","slug":"victim"`,
		"/internal/fleet/builder-runtime-state/download-url":  `,"revisionId":"walter-r2","slug":"victim"`,
		"/internal/fleet/builder-runtime-state/snapshot-urls": `,"revisionId":"walter-r2","slug":"victim","size":1024,"recoveryTiers":["minute"]`,
		"/internal/fleet/builder-runtime-state/prune":         `,"revisionId":"walter-r2","slug":"victim"`,
		"/internal/fleet/agent-anchors/report":                `,"revisionId":"walter-r2","slug":"victim","configuredAgentIds":["octogee-victim-coach"]`,
		"/internal/fleet/agent-anchors/read":                  `,"revisionId":"walter-r2","slug":"victim"`,
		"/internal/channel-agent-readiness/authorize":         `,"channelId":"` + strings.Repeat("a", 26) + `"`,
		"/internal/fleet/computer-home/checkpoint-url":        `,"slug":"victim","size":1`,
		"/internal/fleet/computer-home/commit":                `,"slug":"victim","size":1`,
		"/internal/fleet/computer-home/download-url":          `,"slug":"victim","size":1`,
		"/internal/fleet/computer-home/prune":                 `,"slug":"victim","size":1`,
		"/internal/fleet/npm-registry-credentials":            `,"slug":"victim","access":{"kind":"project-clone","builderSlug":"victim","projectSlug":"project"}`,
		"/internal/connectors/github-project-clone-access":    `,"slug":"victim","access":{"kind":"project-clone","builderSlug":"victim","projectSlug":"project"}`,
		"/internal/fleet/builder-identity":                    ``,
		"/internal/product-broker/list":                       `,"agentId":"octogee-alice-coach","uid":"victim"`,
	}
	for path, rest := range selfScoped {
		rows = append(rows,
			policyRow{"route-level authorization for own gateway on " + path, &walterPod, "", path, `{"gatewayId":"walter"` + rest + `}`, 200},
			policyRow{"foreign gateway on " + path, &walterPod, "", path, `{"gatewayId":"other"` + rest + `}`, 403},
		)
	}
	runPolicyRows(t, func(f *tenantPolicyFixture) { f.store.roots["walter"] = configuredWalterRoot(nil) }, rows)
}

func TestTenantEnforcementAdmitsOnlyUsersAssignedToTheBoundGateway(t *testing.T) {
	runPolicyRows(t, nil, []policyRow{
		{"assigned user", &walterTenant, "", "/internal/probe", `{"uid":"alice"}`, 200},
		{"user on another gateway", &walterTenant, "", "/internal/probe", `{"uid":"victim"}`, 403},
		{"own gateway with an assigned user", &walterTenant, "", "/internal/probe", `{"gatewayId":"walter","uid":"alice"}`, 200},
		{"own gateway with a foreign user", &walterTenant, "", "/internal/probe", `{"gatewayId":"walter","uid":"victim"}`, 403},
		{"foreign owner uid", &walterTenant, "", "/internal/probe", `{"ownerUid":"victim"}`, 403},
		{"foreign actor uid", &walterTenant, "", "/internal/probe", `{"actorUid":"victim"}`, 403},
		{"provisioned report for an assigned user", &walterTenant, "", "/internal/fleet/provisioned", `{"first":true,"gatewayId":"walter","uid":"alice"}`, 200},
		{"provisioned report for a foreign user", &walterTenant, "", "/internal/fleet/provisioned", `{"first":true,"gatewayId":"walter","uid":"victim"}`, 403},
		{"provisioned report for a foreign gateway", &walterTenant, "", "/internal/fleet/provisioned", `{"first":true,"gatewayId":"other","uid":"alice"}`, 403},
		{"provisioning status of an assigned user", &walterTenant, "", "/internal/fleet/set-provisioning-status", `{"uid":"alice"}`, 200},
		{"provisioning status of a foreign user", &walterTenant, "", "/internal/fleet/set-provisioning-status", `{"uid":"victim"}`, 403},
		{"notification recipients on the gateway", &walterTenant, "", "/api/product-ingest", `{"gatewayId":"walter","targetUserIds":["alice"]}`, 200},
		{"a foreign notification recipient", &walterTenant, "", "/api/product-ingest", `{"gatewayId":"walter","targetUserIds":["alice","victim"]}`, 403},
		{"a user-targeted route naming no user", &walterTenant, "", "/api/product-ingest", `{"gatewayId":"walter"}`, 403},
	})

	claim := func(desired string, claimedBy string) func(*tenantPolicyFixture) {
		return func(f *tenantPolicyFixture) {
			for _, uid := range []string{"uid-fixture", "uid-other"} {
				f.store.users[uid] = &platformstate.PlatformUserRecord{UID: uid, Slug: strPtr(strings.TrimPrefix(uid, "uid-")), Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "shared-0"}}
			}
			f.store.roots["fixture-s-072b95aa"] = &platformstate.GatewayRoot{
				GatewayID: "fixture-s-072b95aa", DesiredStatus: desired, GatewayClass: "isolated", OwnerUID: strPtr(claimedBy), BuilderSlug: strPtr("fixture"),
				Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: claimedBy},
			}
		}
	}
	claiming := &BoundTenant{Kind: "gateway", GatewayID: "fixture-s-072b95aa", OwnerUID: "uid-fixture"}
	runPolicyRows(t, claim("running", "uid-fixture"), []policyRow{
		{"a booting disposable gateway bootstraps its claimed user", claiming, "", "/internal/fleet/system-config-status", `{"uid":"uid-fixture"}`, 200},
		{"a disposable gateway names a user it has not claimed", claiming, "", "/internal/fleet/system-config-status", `{"uid":"uid-other"}`, 403},
	})
	runPolicyRows(t, claim("retired", "uid-fixture"), []policyRow{
		{"a retired gateway with a stale claim", claiming, "", "/internal/fleet/system-config-status", `{"uid":"uid-fixture"}`, 403},
	})
}

func TestTenantEnforcementAdmitsOnlySlugsAssignedToTheBoundGateway(t *testing.T) {
	runPolicyRows(t, nil, []policyRow{
		{"assigned slug", &walterTenant, "", "/internal/probe", `{"slug":"alice"}`, 200},
		{"slug on another gateway", &walterTenant, "", "/internal/probe", `{"slug":"victim"}`, 403},
		{"own gateway with a foreign slug", &walterTenant, "", "/internal/probe", `{"gatewayId":"walter","slug":"victim"}`, 403},
		{"foreign workspace slug", &walterTenant, "", "/internal/probe", `{"workspaceSlug":"victim"}`, 403},
		{"foreign org", &walterTenant, http.MethodGet, "/internal/probe?org=victim", "", 403},
	})

	inbound := func(to string) func(*tenantPolicyFixture) {
		return func(f *tenantPolicyFixture) { f.store.inboundMig["victim:"+to] = true }
	}
	runPolicyRows(t, inbound("walter"), []policyRow{
		{"git broker during an inbound migration", &walterTenant, http.MethodGet, "/internal/gitea/user-pubkey?slug=victim", "", 200},
		{"ordinary route during an inbound migration", &walterTenant, "", "/internal/probe", `{"slug":"victim"}`, 403},
	})
	runPolicyRows(t, inbound("other"), []policyRow{
		{"git broker during a migration to another gateway", &walterTenant, http.MethodGet, "/internal/gitea/user-pubkey?slug=victim", "", 403},
	})

	f := newTenantPolicyFixture()
	f.store.inboundMig["victim:walter"] = true
	f.store.slugErr = &platformstate.DuplicateRecordError{Aggregate: "users", Lookup: "slug", Value: "victim", KeysFound: []string{"victim", "impostor"}}
	rec := f.call(t, &walterTenant, http.MethodGet, "/internal/gitea/user-pubkey?slug=victim", "")
	if rec.Code != http.StatusForbidden || len(f.denials) != 1 || !strings.HasPrefix(f.denials[0].Reason, "authorization check failed: ") {
		t.Fatalf("two users claiming the slug = %d %+v, want 403 authorization check failed", rec.Code, f.denials)
	}
}

func TestTenantEnforcementLetsAPodReleaseOnlyItsOwnGitKey(t *testing.T) {
	for _, route := range []string{"/internal/fleet/git-key/release", "/internal/gitea/release-user-key"} {
		retired := func(f *tenantPolicyFixture) {
			f.store.roots["walter"] = configuredWalterRoot(func(r *platformstate.GatewayRoot) { r.DesiredStatus = "retired" })
		}
		runPolicyRows(t, nil, []policyRow{
			{"slug assigned elsewhere on " + route, &walterPod, "", route, `{"slug":"victim"}`, 200},
			{"slug no user carries on " + route, &walterPod, "", route, `{"slug":"departed"}`, 200},
			{"own slug on " + route, &walterPod, "", route, `{"slug":"alice"}`, 200},
			{"token naming no pod on " + route, &walterTenant, "", route, `{"slug":"victim"}`, 403},
			{"body claiming another gateway on " + route, &walterPod, "", route, `{"gatewayId":"other","slug":"victim"}`, 403},
			{"trailing slash on " + route, &walterPod, "", route + "/", `{"slug":"victim"}`, 403},
		})
		runPolicyRows(t, retired, []policyRow{
			{"retired machine's final checkpoint binding on " + route, &walterRetired, "", route, `{"slug":"victim"}`, 403},
		})

		f := newTenantPolicyFixture()
		f.call(t, &walterTenant, http.MethodPost, route, `{"slug":"victim"}`)
		if len(f.denials) != 1 || f.denials[0].Reason != "request names a workspace slug not assigned to the bound gateway" || f.denials[0].Cause != "placement" {
			t.Fatalf("%s denial = %+v, want a placement slug denial", route, f.denials)
		}
	}
	runPolicyRows(t, nil, []policyRow{
		{"same pod token ensuring a foreign user", &walterPod, "", "/internal/gitea/ensure-user", `{"slug":"victim"}`, 403},
		{"same pod token reading a foreign pubkey", &walterPod, http.MethodGet, "/internal/gitea/user-pubkey?slug=victim", "", 403},
		{"same pod token issuing a foreign git key", &walterPod, "", "/internal/fleet/git-key", `{"uid":"victim"}`, 403},
		{"same pod token on an ordinary route", &walterPod, "", "/internal/probe", `{"slug":"victim"}`, 403},
	})
}

func TestTenantEnforcementLimitsARetiredComputerToFinalCheckpointRoutes(t *testing.T) {
	retired := func(f *tenantPolicyFixture) {
		f.store.roots["walter"] = configuredWalterRoot(func(r *platformstate.GatewayRoot) { r.DesiredStatus = "retired" })
	}
	body := `{"gatewayId":"walter","slug":"alice","size":1}`
	var rows []policyRow
	for _, path := range []string{"/internal/fleet/vm-runtime", "/internal/fleet/computer-home/checkpoint-url", "/internal/fleet/computer-home/commit", "/internal/fleet/computer-home/prune"} {
		rows = append(rows, policyRow{"final checkpoint route " + path, &walterRetired, "", path, body, 200})
	}
	for _, path := range []string{
		"/internal/fleet/computer-home/download-url",
		"/internal/fleet/user-snapshot",
		"/internal/fleet/configured-builder-bootstrap",
		"/internal/fleet/builder-identity",
		"/internal/fleet/builder-runtime-state/download-url",
		"/internal/openclaw-control/authorize",
		"/internal/workspace-git/authorize",
		"/internal/channel-agent-readiness/authorize",
		"/internal/byok/agent-usage-status",
		"/internal/byok/broker-inspect",
		"/internal/product-broker/list",
		"/internal/computer/agent-context",
		"/internal/computer/verify-approval",
	} {
		rows = append(rows, policyRow{"other route " + path, &walterRetired, "", path, body, 403})
	}
	rows = append(rows,
		policyRow{"assigned user on an ordinary route", &walterRetired, "", "/internal/probe", `{"uid":"alice"}`, 403},
		policyRow{"own gateway on an ordinary route", &walterRetired, "", "/internal/probe", `{"gatewayId":"walter"}`, 403},
		policyRow{"commit naming a foreign gateway", &walterRetired, "", "/internal/fleet/computer-home/commit", `{"gatewayId":"other","slug":"alice","size":1}`, 403},
	)
	runPolicyRows(t, retired, rows)

	f := newTenantPolicyFixture()
	retired(f)
	rec := f.call(t, &walterRetired, http.MethodPost, "/internal/fleet/npm-registry-credentials", `{"gatewayId":"walter","slug":"alice"}`)
	var got map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusForbidden || got["error"] != "forbidden: retired computer bindings may only reach final-checkpoint routes" {
		t.Fatalf("retired computer denial = %d %v", rec.Code, got)
	}
}

func TestTenantEnforcementAdmitsOnlyFlowsOwnedByTheBoundGateway(t *testing.T) {
	flows := func(f *tenantPolicyFixture) { f.flows = map[string]string{"owned": "walter", "foreign": "other"} }
	runPolicyRows(t, flows, []policyRow{
		{"owned flow", &walterTenant, "", "/internal/probe", `{"flowId":"owned"}`, 200},
		{"foreign flow under the own gateway", &walterTenant, "", "/internal/probe", `{"gatewayId":"walter","flowId":"foreign"}`, 403},
		{"unknown flow", &walterTenant, "", "/internal/probe", `{"flowId":"missing"}`, 403},
	})
}

func TestTenantEnforcementRefusesTargetlessGatewayCallsOutsideSelfScopedBrokers(t *testing.T) {
	runPolicyRows(t, nil, []policyRow{
		{"targetless ordinary route", &walterTenant, "", "/internal/probe", `{}`, 403},
		{"targetless ordinary route without a body", &walterTenant, "", "/internal/probe", "", 403},
		{"agent import sources", &walterTenant, http.MethodGet, "/internal/agent-imports/github/sources", "", 200},
		{"agent import record", &walterTenant, http.MethodGet, "/internal/agent-imports/records/import-1", "", 200},
		{"agent import identity", &walterTenant, http.MethodPatch, "/internal/agent-imports/identity", `{"name":"Moof"}`, 200},
		{"agent import staging", &walterTenant, http.MethodDelete, "/internal/agent-imports/staging/import-1", "", 200},
	})
}

func TestTenantEnforcementReportsEachDenialWithItsCause(t *testing.T) {
	f := newTenantPolicyFixture()
	f.call(t, &walterTenant, http.MethodPost, "/internal/probe", `{"agentId":"octogee-alice-coach"}`)
	f.call(t, &walterTenant, http.MethodPost, "/internal/product-broker/list", `{"gatewayId":"other","agentId":"octogee-alice-coach"}`)
	f.call(t, &walterTenant, http.MethodPost, "/internal/probe", `{"workspaceSlug":"stranger"}`)
	f.call(t, &walterTenant, http.MethodPost, "/internal/probe", `{"uid":"victim"}`)
	f.call(t, &walterRetired, http.MethodPost, "/internal/fleet/user-snapshot", `{}`)
	f.call(t, platformTenant("cron"), http.MethodPost, "/internal/probe", `{}`)
	f.call(t, nil, http.MethodPost, "/internal/probe", `{"agentId":42}`)
	f.call(t, &walterTenant, http.MethodPost, "/internal/product-broker/list", `{"agentId":"octogee-alice-coach"}`)

	want := []TenantDenial{
		{Method: "POST", Path: "/internal/probe", Reason: fallThroughDenial, Cause: "policy", Tenant: walterTenant, AgentID: "octogee-alice-coach"},
		{Method: "POST", Path: "/internal/product-broker/list", Reason: GatewayBindingMismatchReason, Cause: "placement", Tenant: walterTenant, AgentID: "octogee-alice-coach"},
		{Method: "POST", Path: "/internal/probe", Reason: "request names a workspace slug not assigned to the bound gateway", Cause: "placement", Tenant: walterTenant},
		{Method: "POST", Path: "/internal/probe", Reason: "request names a user not assigned to the bound gateway", Cause: "placement", Tenant: walterTenant},
		{Method: "POST", Path: "/internal/fleet/user-snapshot", Reason: RetiredVMBindingDenialReason, Cause: "placement", Tenant: walterRetired},
		{Method: "POST", Path: "/internal/probe", Reason: "platform actor cron is not admitted on this route", Cause: "policy", Tenant: *platformTenant("cron")},
		{Method: "POST", Path: "/internal/probe", Reason: "request carries no gateway tenant binding", Cause: "policy"},
	}
	if !reflect.DeepEqual(f.denials, want) {
		t.Fatalf("denials = %+v\nwant %+v", f.denials, want)
	}

	recorded := newTenantPolicyFixture()
	recorded.reportDenials = false
	recorded.call(t, &walterTenant, http.MethodPost, "/internal/probe", `{"gatewayId":"other"}`)
	recorded.call(t, platformTenant("cron"), http.MethodPost, "/internal/probe", `{}`)
	recorded.call(t, nil, http.MethodPost, "/internal/probe", `{}`)
	recorded.call(t, &walterTenant, http.MethodPost, "/internal/probe", `{"gatewayId":"walter"}`)
	if !reflect.DeepEqual(recorded.store.denials, []string{GatewayBindingMismatchReason}) {
		t.Fatalf("stored gateway denials = %v, want only the gateway mismatch", recorded.store.denials)
	}
}

func TestTenantEnforcementAuditsEveryEnforcedCall(t *testing.T) {
	f := newTenantPolicyFixture()
	f.handlerStatus = http.StatusNotFound
	if rec := f.call(t, &walterPod, http.MethodPost, "/internal/product-broker/list", `{"agentId":"octogee-alice-coach"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("admitted call = %d, want the handler's 404", rec.Code)
	}
	f.handlerStatus = http.StatusOK
	f.call(t, &walterTenant, http.MethodPost, "/internal/product-broker/list", `{"gatewayId":"other","agentId":"octogee-alice-coach"}`)
	f.call(t, platformTenant("llm-broker"), http.MethodPost, "/internal/product-events", `{}`)
	f.call(t, nil, http.MethodPost, "/internal/probe", `{}`)
	f.call(t, platformTenant("artifact-worker"), http.MethodGet, "/internal/chat-artifacts/demo/source?token=private", "")
	f.call(t, &walterTenant, http.MethodPost, "/internal/fleet/assignment-roster", `{"revisionId":"walter"}`)

	want := []TenantAccessRecord{
		{Method: "POST", Path: "/internal/product-broker/list", Decision: "admitted", Status: 404, ResponseCompleted: true, Tenant: walterPod, PodName: walterPod.PodName, AgentID: "octogee-alice-coach"},
		{Method: "POST", Path: "/internal/product-broker/list", Decision: "denied", Status: 403, ResponseCompleted: true, Reason: GatewayBindingMismatchReason, Tenant: walterTenant, AgentID: "octogee-alice-coach"},
		{Method: "POST", Path: "/internal/product-events", Decision: "admitted", Status: 200, ResponseCompleted: true, Tenant: *platformTenant("llm-broker")},
		{Method: "POST", Path: "/internal/probe", Decision: "denied", Status: 403, ResponseCompleted: true, Reason: "request carries no gateway tenant binding"},
		{Method: "GET", Path: "/internal/chat-artifacts/demo/source", Decision: "admitted", Status: 200, ResponseCompleted: true, Tenant: *platformTenant("artifact-worker")},
	}
	if !reflect.DeepEqual(f.access, want) {
		t.Fatalf("access records = %+v\nwant %+v", f.access, want)
	}
}

type reviewerCall struct {
	fresh bool
}

type scriptedReviewer struct {
	calls  []reviewerCall
	review func(fresh bool) (ExtendedReviewResult, error)
}

func (s *scriptedReviewer) reviewer() Reviewer {
	return func(_ context.Context, _ string, opts ...ReviewOptions) (ExtendedReviewResult, error) {
		fresh := len(opts) > 0 && opts[0].Fresh
		s.calls = append(s.calls, reviewerCall{fresh: fresh})
		return s.review(fresh)
	}
}

func saReview(saName string, pod bool) ExtendedReviewResult {
	r := ExtendedReviewResult{ReviewResult: k8sauth.ReviewResult{Authenticated: true, Namespace: "octogee", SAName: saName, Audiences: []string{k8sauth.TenantBindingAudience}}}
	if pod {
		r.PodName = "octogee-gateway-walter-r7-5bc5949d46-p946t"
		r.PodUID = "b0de5f4c-2d38-4dc9-9bb7-3f20a0d7beef"
	}
	return r
}

func retiringRoot(id string, claim map[string]any) *platformstate.GatewayRoot {
	return &platformstate.GatewayRoot{GatewayID: id, DesiredStatus: "retired", GatewayClass: "shared", RetirementClaim: claim}
}

func inFlightRetirement() map[string]any {
	return map[string]any{"operationId": "op-retire", "version": 1, "claimedAt": 1, "phase": "claimed", "previousDesiredStatus": "running"}
}

type bindingOutcome struct {
	bound  *BoundTenant
	result string
	calls  []reviewerCall
}

func bindThroughMiddleware(t *testing.T, store *mockTenantStore, rev *scriptedReviewer, token, body string) bindingOutcome {
	t.Helper()
	metrics := server.NewMetrics()
	var got *BoundTenant
	probe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := BoundTenantFromContext(r.Context()); ok {
			got = &b
		}
		w.WriteHeader(http.StatusNoContent)
	})
	h := NewTenantBindingMiddleware(TenantBindingMiddlewareOptions{Reviewer: rev.reviewer(), Store: store, Namespace: "octogee", Metrics: metrics}, probe)
	req := httptest.NewRequest(http.MethodPost, "/internal/probe", strings.NewReader(body))
	if token != "" {
		req.Header.Set(k8sauth.K8sSATokenHeader, token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("binding did not soft-fail into the route: %d %s", rec.Code, rec.Body.String())
	}
	result := ""
	for _, line := range strings.Split(metrics.RenderPrometheus(), "\n") {
		if rest, ok := strings.CutPrefix(line, `tenant_binding_attempts_total{result="`); ok {
			result, _, _ = strings.Cut(rest, `"`)
		}
	}
	return bindingOutcome{bound: got, result: result, calls: rev.calls}
}

func TestTenantBindingMapsReviewedIdentitiesToTenants(t *testing.T) {
	token := makeWellFormedJWT("kubernetes/serviceaccount")
	walterRoot := func(change func(*platformstate.GatewayRoot)) func(*mockTenantStore) {
		return func(s *mockTenantStore) { s.roots["walter"] = configuredWalterRoot(change) }
	}
	podTenant := &BoundTenant{Kind: "gateway", GatewayID: "walter", OwnerUID: "owner-walter", SAName: "octogee-gw-walter", PodName: "octogee-gateway-walter-r7-5bc5949d46-p946t", PodUID: "b0de5f4c-2d38-4dc9-9bb7-3f20a0d7beef"}
	ok := func(r ExtendedReviewResult) func(bool) (ExtendedReviewResult, error) {
		return func(bool) (ExtendedReviewResult, error) { return r, nil }
	}
	wrongAudience := saReview("octogee-cron", false)
	wrongAudience.Audiences = []string{"some-other-audience"}
	otherNamespace := saReview("octogee-gw-walter", true)
	otherNamespace.Namespace = "another-namespace"

	for _, tc := range []struct {
		name   string
		setup  func(*mockTenantStore)
		token  string
		body   string
		review func(bool) (ExtendedReviewResult, error)
		bound  *BoundTenant
		result string
		calls  []reviewerCall
	}{
		{name: "no token", token: "", review: ok(saReview("octogee-gw-walter", true)), result: "missing"},
		{name: "token that is not a JWT", token: "not-a-jwt", review: ok(saReview("octogee-gw-walter", true)), result: "malformed"},
		{name: "unauthenticated token", review: func(bool) (ExtendedReviewResult, error) { return ExtendedReviewResult{}, nil }, result: "invalid", calls: []reviewerCall{{}}},
		{name: "reviewer error", review: func(bool) (ExtendedReviewResult, error) { return ExtendedReviewResult{}, context.DeadlineExceeded }, result: "reviewer_error", calls: []reviewerCall{{}}},
		{name: "gateway pod with both pod claims", setup: walterRoot(nil), review: ok(saReview("octogee-gw-walter", true)), bound: podTenant, result: "ok", calls: []reviewerCall{{}}},
		{name: "gateway without verified pod claims", setup: walterRoot(nil), review: ok(saReview("octogee-gw-walter", false)), bound: &BoundTenant{Kind: "gateway", GatewayID: "walter", OwnerUID: "owner-walter"}, result: "ok", calls: []reviewerCall{{}}},
		{name: "request body naming another gateway", setup: walterRoot(nil), body: `{"gatewayId":"other"}`, review: ok(saReview("octogee-gw-walter", true)), bound: podTenant, result: "ok", calls: []reviewerCall{{}}},
		{name: "durable shared gateway without an owner", setup: func(s *mockTenantStore) {
			s.roots["walter"] = &platformstate.GatewayRoot{GatewayID: "walter", DesiredStatus: "running", GatewayClass: "shared"}
		}, review: ok(saReview("octogee-gw-walter", false)), bound: &BoundTenant{Kind: "gateway", GatewayID: "walter"}, result: "ok", calls: []reviewerCall{{}}},
		{name: "unknown gateway", review: ok(saReview("octogee-gw-walter", true)), result: "unknown_tenant", calls: []reviewerCall{{}}},
		{name: "namespace mismatch", setup: walterRoot(nil), review: ok(otherNamespace), result: "ns_mismatch", calls: []reviewerCall{{}}},
		{name: "prefix name differing from the root's custom account", setup: walterRoot(func(r *platformstate.GatewayRoot) { r.ServiceAccountName = strPtr("custom-operator-ksa") }), review: ok(saReview("octogee-gw-walter", true)), result: "unknown_tenant", calls: []reviewerCall{{}}},
		{name: "prefix name differing from the root's prefix account", setup: walterRoot(func(r *platformstate.GatewayRoot) { r.ServiceAccountName = strPtr("octogee-gw-other") }), review: ok(saReview("octogee-gw-walter", true)), result: "unknown_tenant", calls: []reviewerCall{{}}},
		{name: "malformed prefix name", review: ok(saReview("octogee-gw-", false)), result: "malformed_sa", calls: []reviewerCall{{}}},
		{name: "retired operator account named by stale config", setup: walterRoot(func(r *platformstate.GatewayRoot) { r.ServiceAccountName = strPtr("octogee-gateway-walter") }), review: ok(saReview("octogee-gateway-walter", false)), result: "unknown_sa", calls: []reviewerCall{{}}},
		{name: "shared gateway account", review: ok(saReview("octogee-gateway", false)), result: "shared_gateway", calls: []reviewerCall{{}}},
		{name: "custom account through one active root", setup: func(s *mockTenantStore) {
			s.saToRoot["custom-operator-ksa"] = configuredWalterRoot(func(r *platformstate.GatewayRoot) { r.ServiceAccountName = strPtr("custom-operator-ksa") })
		}, review: ok(saReview("custom-operator-ksa", false)), bound: &BoundTenant{Kind: "gateway", GatewayID: "walter", OwnerUID: "owner-walter"}, result: "ok", calls: []reviewerCall{{}}},
		{name: "custom account with no root", review: ok(saReview("custom-operator-ksa", false)), result: "unknown_tenant", calls: []reviewerCall{{}}},
		{name: "custom account claimed by two roots", setup: func(s *mockTenantStore) {
			s.saErr = &platformstate.DuplicateRecordError{Aggregate: "gateways", Lookup: "serviceAccountName", Value: "custom-operator-ksa", KeysFound: []string{"alpha", "beta"}}
		}, review: ok(saReview("custom-operator-ksa", false)), result: "unknown_tenant", calls: []reviewerCall{{}}},
		{name: "custom account on a retired root", setup: func(s *mockTenantStore) {
			s.saToRoot["custom-operator-ksa"] = configuredWalterRoot(func(r *platformstate.GatewayRoot) {
				r.ServiceAccountName = strPtr("custom-operator-ksa")
				r.DesiredStatus = "retired"
			})
		}, review: ok(saReview("custom-operator-ksa", false)), result: "unknown_tenant", calls: []reviewerCall{{}}},
		{name: "unknown account name", review: ok(saReview("octogee-random", false)), result: "unknown_tenant", calls: []reviewerCall{{}}},
		{name: "retired gateway without a retirement claim", setup: func(s *mockTenantStore) { s.roots["walter"] = retiringRoot("walter", nil) }, review: ok(saReview("octogee-gw-walter", true)), result: "unknown_tenant", calls: []reviewerCall{{}}},
		{name: "retiring gateway identity not bound to a pod", setup: func(s *mockTenantStore) { s.roots["walter"] = retiringRoot("walter", inFlightRetirement()) }, review: ok(saReview("octogee-gw-walter", false)), result: "unknown_tenant", calls: []reviewerCall{{}}},
		{name: "retiring gateway pod passing a fresh review", setup: func(s *mockTenantStore) { s.roots["walter"] = retiringRoot("walter", inFlightRetirement()) }, review: ok(saReview("octogee-gw-walter", true)),
			bound: &BoundTenant{Kind: "gateway", GatewayID: "walter", SAName: "octogee-gw-walter", PodName: "octogee-gateway-walter-r7-5bc5949d46-p946t", PodUID: "b0de5f4c-2d38-4dc9-9bb7-3f20a0d7beef"}, result: "ok", calls: []reviewerCall{{}, {fresh: true}}},
		{name: "retiring custom account pod passing a fresh review", setup: func(s *mockTenantStore) {
			root := retiringRoot("walter", inFlightRetirement())
			root.ServiceAccountName = strPtr("custom-operator-ksa")
			s.saToRoot["custom-operator-ksa"] = root
		}, review: ok(saReview("custom-operator-ksa", true)),
			bound: &BoundTenant{Kind: "gateway", GatewayID: "walter", SAName: "custom-operator-ksa", PodName: "octogee-gateway-walter-r7-5bc5949d46-p946t", PodUID: "b0de5f4c-2d38-4dc9-9bb7-3f20a0d7beef"}, result: "ok", calls: []reviewerCall{{}, {fresh: true}}},
		{name: "retiring gateway pod gone on a fresh review", setup: func(s *mockTenantStore) { s.roots["walter"] = retiringRoot("walter", inFlightRetirement()) }, review: func(fresh bool) (ExtendedReviewResult, error) {
			if fresh {
				return ExtendedReviewResult{}, nil
			}
			return saReview("octogee-gw-walter", true), nil
		}, result: "invalid", calls: []reviewerCall{{}, {fresh: true}}},
		{name: "platform cron account", review: ok(saReview("octogee-cron", false)), bound: platformTenant("cron"), result: "ok_platform", calls: []reviewerCall{{}}},
		{name: "platform api account", review: ok(saReview("octogee-api", false)), bound: platformTenant("octogee-api"), result: "ok_platform", calls: []reviewerCall{{}}},
		{name: "platform glm controller account", review: ok(saReview("octogee-glm-controller", false)), bound: platformTenant("glm-controller"), result: "ok_platform", calls: []reviewerCall{{}}},
		{name: "platform artifact worker account", review: ok(saReview("octogee-artifact-worker", false)), bound: platformTenant("artifact-worker"), result: "ok_platform", calls: []reviewerCall{{}}},
		{name: "platform model broker account", review: ok(saReview("llm-broker", false)), bound: platformTenant("llm-broker"), result: "ok_platform", calls: []reviewerCall{{}}},
		{name: "platform npm cache proxy account", review: ok(saReview("octogee-npm-cache-proxy", false)), bound: platformTenant("npm-cache-proxy"), result: "ok_platform", calls: []reviewerCall{{}}},
		{name: "default product api account", review: ok(saReview("octogee-product-api", false)), bound: platformTenant("product-api"), result: "ok_platform", calls: []reviewerCall{{}}},
		{name: "platform account with the wrong audience", review: ok(wrongAudience), result: "audience_mismatch", calls: []reviewerCall{{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tenantFixtureStore()
			if tc.setup != nil {
				tc.setup(store)
			}
			tok := token
			if tc.name == "no token" || tc.token != "" {
				tok = tc.token
			}
			got := bindThroughMiddleware(t, store, &scriptedReviewer{review: tc.review}, tok, tc.body)
			if !reflect.DeepEqual(got.bound, tc.bound) || got.result != tc.result || !reflect.DeepEqual(got.calls, tc.calls) {
				t.Fatalf("bound %+v result %q calls %+v\nwant %+v %q %+v", got.bound, got.result, got.calls, tc.bound, tc.result, tc.calls)
			}
		})
	}
}

func TestTenantBindingHonorsTheConfiguredProductAPIAccount(t *testing.T) {
	t.Setenv("PRODUCT_API_SERVICE_ACCOUNT", "custom-product-api-sa")
	token := makeWellFormedJWT("kubernetes/serviceaccount")
	for sa, want := range map[string]*BoundTenant{"custom-product-api-sa": platformTenant("product-api"), "octogee-product-api": nil} {
		got := bindThroughMiddleware(t, tenantFixtureStore(), &scriptedReviewer{review: func(bool) (ExtendedReviewResult, error) { return saReview(sa, false), nil }}, token, "")
		if !reflect.DeepEqual(got.bound, want) {
			t.Fatalf("%s bound %+v, want %+v", sa, got.bound, want)
		}
	}
}

func TestTenantBindingMapsAComputeInstanceToTheGatewayThatRecordedIt(t *testing.T) {
	token := makeWellFormedJWT("https://accounts.google.com")
	review := func(namespace string) ExtendedReviewResult {
		r := saReview("octogee-computer-test", true)
		r.Namespace = namespace
		r.PodUID = "4242"
		r.ComputeInstance = &ComputeInstanceIdentity{ProjectID: "octogee", Zone: "us-west1-b", InstanceID: "4242", InstanceName: "octogee-gw-b-x"}
		return r
	}
	vmPod := GatewayVmPodName("b-x", "4242")
	live := func(r *platformstate.GatewayRoot) {}
	retired := func(r *platformstate.GatewayRoot) {
		r.DesiredStatus = "retired"
		r.RetirementClaim = map[string]any{"operationId": "op-1", "version": 1}
	}
	for _, tc := range []struct {
		name      string
		recorded  bool
		root      func(*platformstate.GatewayRoot)
		vmHome    map[string]any
		namespace string
		final     bool
		result    string
	}{
		{name: "instance recorded by a serving gateway", recorded: true, root: live, result: "ok"},
		{name: "instance no gateway recorded", recorded: false, root: live, result: "unknown_tenant"},
		{name: "review from another namespace", recorded: true, root: live, namespace: "octogee-other", result: "ns_mismatch"},
		{name: "serving gateway with a checkpoint outstanding", recorded: true, root: live, vmHome: map[string]any{"checkpointRequestedAt": float64(1000), "lastCheckpoint": nil}, result: "ok"},
		{name: "retired gateway with no checkpoint request", recorded: true, root: retired, result: "unknown_tenant"},
		{name: "retired gateway with a cleared checkpoint request", recorded: true, root: retired, vmHome: map[string]any{"checkpointRequestedAt": nil, "lastCheckpoint": nil}, result: "unknown_tenant"},
		{name: "retired gateway with a checkpoint requested", recorded: true, root: retired, vmHome: map[string]any{"checkpointRequestedAt": float64(1000), "lastCheckpoint": nil}, final: true, result: "ok"},
		{name: "retired gateway with an older checkpoint completed", recorded: true, root: retired, vmHome: map[string]any{"checkpointRequestedAt": float64(1000), "lastCheckpoint": map[string]any{"completedAt": float64(900)}}, final: true, result: "ok"},
		{name: "retired gateway with only an older checkpoint completed and acknowledged", recorded: true, root: retired, vmHome: map[string]any{"checkpointRequestedAt": float64(1000), "checkpointAcknowledgedAt": float64(1000), "lastCheckpoint": map[string]any{"completedAt": float64(900)}}, final: true, result: "ok"},
		{name: "retired gateway with the checkpoint completed but not acknowledged", recorded: true, root: retired, vmHome: map[string]any{"checkpointRequestedAt": float64(1000), "lastCheckpoint": map[string]any{"completedAt": float64(1000)}}, final: true, result: "ok"},
		{name: "retired gateway with an acknowledgement older than the checkpoint", recorded: true, root: retired, vmHome: map[string]any{"checkpointRequestedAt": float64(1000), "checkpointAcknowledgedAt": float64(900), "lastCheckpoint": map[string]any{"completedAt": float64(1000)}}, final: true, result: "ok"},
		{name: "retired gateway with the checkpoint completed and acknowledged", recorded: true, root: retired, vmHome: map[string]any{"checkpointRequestedAt": float64(1000), "checkpointAcknowledgedAt": float64(1000), "lastCheckpoint": map[string]any{"completedAt": float64(1000)}}, result: "unknown_tenant"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tenantFixtureStore()
			root := &platformstate.GatewayRoot{GatewayID: "b-x", DesiredStatus: "running", GatewayClass: "isolated", OwnerUID: strPtr("UidA"), BuilderSlug: strPtr("mama")}
			tc.root(root)
			store.roots["b-x"] = root
			store.fleet["b-x"] = &platformstate.FleetRegistryRecord{GatewayID: "b-x", VMHome: tc.vmHome}
			if tc.recorded {
				store.vmLookup["4242"] = "b-x"
			}
			ns := tc.namespace
			if ns == "" {
				ns = "octogee"
			}
			got := bindThroughMiddleware(t, store, &scriptedReviewer{review: func(bool) (ExtendedReviewResult, error) { return review(ns), nil }}, token, "")
			var want *BoundTenant
			if tc.result == "ok" {
				want = &BoundTenant{Kind: "gateway", GatewayID: "b-x", OwnerUID: "UidA", SAName: "octogee-computer-test", PodName: vmPod, PodUID: "4242", FinalHomeCheckpoint: tc.final}
			}
			if got.result != tc.result || !reflect.DeepEqual(got.bound, want) {
				t.Fatalf("result %q bound %+v, want %q %+v", got.result, got.bound, tc.result, want)
			}
		})
	}
}
