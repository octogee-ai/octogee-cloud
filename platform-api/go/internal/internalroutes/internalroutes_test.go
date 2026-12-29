package internalroutes

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type mockPlatformStore struct {
	connector        map[string]any
	schedule         *platformstate.GatewayTicket
	ticket           *platformstate.ControlTicket
	fleet            *platformstate.FleetRegistryRecord
	fleetByID        map[string]*platformstate.FleetRegistryRecord
	assignments      map[string]*platformstate.GatewayAssignment
	gatewayRootErr   error
	turnKeys         map[string]*platformstate.GatewayTurnCapabilityKey
	turnKeyErr       error
	turnKeyCalls     int
	fleetRegistryErr error
	assignmentErr    error
	assignmentCalls  int
	users            map[string]*platformstate.PlatformUserRecord
	accounts         map[string]*platformstate.UserAccountRecord
	secrets          map[string]*platformstate.UserSecret
	configs          map[string]*platformstate.PlatformConfigEntry
	sizing           map[string]map[string]any
	ws               map[string]*platformstate.WorkspaceRecord
	projs            map[string]*platformstate.WorkspaceProject
	gateways         map[string]*platformstate.GatewayRoot
	flows            map[string]map[string]any
}

func (m *mockPlatformStore) GetUser(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return m.users[uid], nil
}
func (m *mockPlatformStore) RefuseWhileMoving(context.Context, string) error { return nil }
func (m *mockPlatformStore) RefuseSetup(context.Context, string) error       { return nil }
func (m *mockPlatformStore) GetManyUsers(_ context.Context, uids []string) (map[string]platformstate.PlatformUserRecord, error) {
	out := map[string]platformstate.PlatformUserRecord{}
	for _, id := range uids {
		if u := m.users[id]; u != nil {
			out[id] = *u
		}
	}
	return out, nil
}
func (m *mockPlatformStore) FindUserByMattermostUserID(_ context.Context, mm string) (*platformstate.PlatformUserRecord, error) {
	for _, u := range m.users {
		if u.MattermostUserID != nil && *u.MattermostUserID == mm {
			return u, nil
		}
	}
	return nil, nil
}
func (m *mockPlatformStore) FindUserBySlug(_ context.Context, slug string) (*platformstate.PlatformUserRecord, error) {
	for _, u := range m.users {
		if u.Slug != nil && *u.Slug == slug {
			return u, nil
		}
	}
	return nil, nil
}
func (m *mockPlatformStore) PatchUser(_ context.Context, uid string, patch map[string]any, _ *platformstate.UserFence) error {
	if u := m.users[uid]; u != nil {
		if name, ok := patch["displayName"].(string); ok {
			u.DisplayName = &name
		}
	}
	return nil
}
func (m *mockPlatformStore) GetUserAccount(_ context.Context, uid string) (*platformstate.UserAccountRecord, error) {
	return m.accounts[uid], nil
}
func (m *mockPlatformStore) PutUserAccount(_ context.Context, acc platformstate.UserAccountRecord, _ bool) error {
	m.accounts[acc.UID] = &acc
	return nil
}
func (m *mockPlatformStore) GetUserSecret(_ context.Context, uid, sid string) (*platformstate.UserSecret, error) {
	return m.secrets[uid+":"+sid], nil
}
func (m *mockPlatformStore) PutUserSecret(_ context.Context, uid string, s platformstate.UserSecret) error {
	m.secrets[uid+":"+s.SecretID] = &s
	return nil
}
func (m *mockPlatformStore) RecordAgentSetup(ctx context.Context, p *platformstate.WorkspaceProject, _ any, agent map[string]any, s *platformstate.UserSecret) error {
	project := m.projs[p.WorkspaceSlug+"/"+p.ProjectSlug]
	project.Agent = agentObject(project.Agent)
	maps.Copy(project.Agent, agent)
	if s == nil {
		return nil
	}
	return m.PutUserSecret(ctx, p.OwnerUID, *s)
}
func (m *mockPlatformStore) DeleteUserSecret(_ context.Context, uid, sid string) error {
	delete(m.secrets, uid+":"+sid)
	return nil
}
func (m *mockPlatformStore) ListUserConnectors(_ context.Context, uid, id string) ([]map[string]any, error) {
	if m.connector != nil && m.connector["uid"] == uid && (id == "" || m.connector["connectorId"] == id) {
		return []map[string]any{m.connector}, nil
	}
	return nil, nil
}
func (m *mockPlatformStore) PutConnector(_ context.Context, record map[string]any) error {
	m.connector = record
	return nil
}
func (m *mockPlatformStore) CreateConnectFlow(_ context.Context, flow map[string]any) error {
	m.flows[flow["flowId"].(string)] = flow
	return nil
}
func (m *mockPlatformStore) GetConnectFlow(_ context.Context, flowID string) (map[string]any, error) {
	return m.flows[flowID], nil
}
func (m *mockPlatformStore) PatchConnectFlow(_ context.Context, flowID string, patch map[string]any) error {
	for k, v := range patch {
		m.flows[flowID][k] = v
	}
	return nil
}
func (m *mockPlatformStore) GetGatewayRoot(_ context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	if m.gatewayRootErr != nil {
		return nil, m.gatewayRootErr
	}
	return m.gateways[gwID], nil
}
func (m *mockPlatformStore) GetGatewayTurnCapabilityKey(_ context.Context, gwID string) (*platformstate.GatewayTurnCapabilityKey, error) {
	m.turnKeyCalls++
	if m.turnKeyErr != nil {
		return nil, m.turnKeyErr
	}
	return m.turnKeys[gwID], nil
}
func (m *mockPlatformStore) PatchGatewayRoot(_ context.Context, gwID string, patch map[string]any, fence *platformstate.GatewayRootFence) error {
	root := m.gateways[gwID]
	if root == nil {
		return &platformstate.MissingRecordError{}
	}
	if fence != nil && fence.Revision != "" && root.Revision != fence.Revision {
		return &platformstate.FenceMismatchError{}
	}
	if ba, ok := patch["builderAccess"].(map[string]any); ok {
		root.BuilderAccess = ba
	}
	return nil
}
func (m *mockPlatformStore) PutControlSession(_ context.Context, _ platformstate.ControlSession) error {
	return nil
}
func (m *mockPlatformStore) DeleteControlSession(_ context.Context, _ string) error { return nil }
func (m *mockPlatformStore) DeleteControlSessionsByAttachment(_ context.Context, _ string) (int, error) {
	return 1, nil
}
func (m *mockPlatformStore) GetPlatformConfig(_ context.Context, key string) (*platformstate.PlatformConfigEntry, error) {
	return m.configs[key], nil
}
func (m *mockPlatformStore) PutPlatformConfig(_ context.Context, key string, val map[string]any, by string, _ any) error {
	m.configs[key] = &platformstate.PlatformConfigEntry{Key: key, Value: val, UpdatedBy: &by}
	return nil
}
func (m *mockPlatformStore) GetSizingProfile(_ context.Context, key string) (map[string]any, error) {
	return m.sizing[key], nil
}
func (m *mockPlatformStore) GetWorkspace(_ context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return m.ws[slug], nil
}
func (m *mockPlatformStore) ReserveWorkspace(_ context.Context, rec map[string]any) error {
	slug, _ := rec["slug"].(string)
	owner, _ := rec["ownerUid"].(string)
	m.ws[slug] = &platformstate.WorkspaceRecord{Slug: slug, OwnerUID: owner}
	return nil
}
func (m *mockPlatformStore) DeleteWorkspace(_ context.Context, slug string) error {
	delete(m.ws, slug)
	return nil
}
func (m *mockPlatformStore) ListWorkspaceMembers(_ context.Context, _ string) ([]platformstate.WorkspaceMember, error) {
	return nil, nil
}
func (m *mockPlatformStore) PutWorkspaceMember(_ context.Context, _ map[string]any) error {
	return nil
}
func (m *mockPlatformStore) DeleteWorkspaceMember(_ context.Context, _, _ string) error {
	return nil
}
func (m *mockPlatformStore) ListWorkspaceChannels(_ context.Context, _ platformstate.WorkspaceChannelScope) ([]platformstate.WorkspaceChannel, error) {
	return nil, nil
}
func (m *mockPlatformStore) GetWorkspaceChannel(_ context.Context, _ platformstate.WorkspaceChannelScope, _ string) (*platformstate.WorkspaceChannel, error) {
	return nil, nil
}
func (m *mockPlatformStore) PutWorkspaceChannel(_ context.Context, _ platformstate.WorkspaceChannelScope, _ map[string]any) error {
	return nil
}
func (m *mockPlatformStore) GetWorkspaceProject(_ context.Context, ws, ps string) (*platformstate.WorkspaceProject, error) {
	return m.projs[ws+"/"+ps], nil
}
func (m *mockPlatformStore) ListWorkspaceProjects(_ context.Context, _ string) ([]platformstate.WorkspaceProject, error) {
	return nil, nil
}
func (m *mockPlatformStore) ListAllProjectsByOwner(_ context.Context, _ string) ([]platformstate.WorkspaceProject, error) {
	return nil, nil
}
func (m *mockPlatformStore) OwnAgentNames(_ context.Context, _, _ string, names []string) ([]string, error) {
	return names, nil
}

func (m *mockPlatformStore) PutWorkspaceProject(_ context.Context, proj map[string]any) error {
	ws, _ := proj["workspaceSlug"].(string)
	ps, _ := proj["projectSlug"].(string)
	m.projs[ws+"/"+ps] = &platformstate.WorkspaceProject{WorkspaceSlug: ws, ProjectSlug: ps}
	return nil
}
func (m *mockPlatformStore) PatchWorkspaceProject(_ context.Context, _, _ string, _ map[string]any, _ string) error {
	return nil
}
func (m *mockPlatformStore) DeleteWorkspaceProject(_ context.Context, ws, ps string) error {
	delete(m.projs, ws+"/"+ps)
	return nil
}
func (m *mockPlatformStore) PutProjectMember(_ context.Context, _ map[string]any) error { return nil }
func (m *mockPlatformStore) DeleteProjectMember(_ context.Context, _, _, _ string) error {
	return nil
}
func (m *mockPlatformStore) GetModelCredential(_ context.Context, _ string) (*platformstate.ModelCredentialRecord, error) {
	return nil, nil
}
func (m *mockPlatformStore) LeaseTransaction(_ context.Context, fn func(LeaseStore) error) error {
	return fn(m)
}
func (m *mockPlatformStore) SetActivationLease(_ context.Context, uid string, lease map[string]any, fence platformstate.ActivationLeaseFence) error {
	cur := m.users[uid].ActivationLease
	if !fence.HasLeaseID || !fence.HasGeneration || ((cur == nil) != (fence.LeaseID == nil)) || ((cur == nil) != (fence.Generation == nil)) || cur != nil && (cur["leaseId"] != *fence.LeaseID || agentNumber(cur["generation"]) != int64(*fence.Generation)) {
		return &platformstate.FenceMismatchError{}
	}
	if len(fence.Statuses) > 0 {
		match := false
		for _, v := range fence.Statuses {
			match = match || cur["status"] == v
		}
		if !match {
			return &platformstate.FenceMismatchError{}
		}
	}
	m.users[uid].ActivationLease = lease
	return nil
}
func (m *mockPlatformStore) GetAssignment(_ context.Context, gw, uid string) (*platformstate.GatewayAssignment, error) {
	m.assignmentCalls++
	if m.assignmentErr != nil {
		return nil, m.assignmentErr
	}
	if m.assignments != nil {
		return m.assignments[gw+"/"+uid], nil
	}
	return &platformstate.GatewayAssignment{GatewayID: gw, UID: uid, Epoch: 7, State: "serving"}, nil
}
func (m *mockPlatformStore) ScheduleDeletion(context.Context, string, map[string]any, int64) (deletionResult, error) {
	return deletionResult{code: 404, reason: "not_found"}, nil
}
func TestPlatformStateAPIAndGiteaAdminRoutes(t *testing.T) {
	slug := "alice"
	store := &mockPlatformStore{
		users: map[string]*platformstate.PlatformUserRecord{
			"u1": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}},
		},
		accounts: map[string]*platformstate.UserAccountRecord{},
		secrets:  map[string]*platformstate.UserSecret{},
		configs:  map[string]*platformstate.PlatformConfigEntry{},
		sizing:   map[string]map[string]any{"small": {"cpu": "2"}},
		ws:       map[string]*platformstate.WorkspaceRecord{"alice": {Slug: "alice", OwnerUID: "u1"}},
		projs:    map[string]*platformstate.WorkspaceProject{},
		gateways: map[string]*platformstate.GatewayRoot{"gw1": {GatewayID: "gw1"}},
		flows:    map[string]map[string]any{},
	}

	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})
	platCtx := middleware.WithBoundTenant(context.Background(), middleware.BoundTenant{Kind: "platform", Actor: "product-api"})
	gwCtx := middleware.WithBoundTenant(context.Background(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1"})

	reqDeny := httptest.NewRequest(http.MethodGet, "/users/u1", nil).WithContext(gwCtx)
	recDeny := httptest.NewRecorder()
	h.ServeHTTP(recDeny, reqDeny)
	if recDeny.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when non-product-api hits /internal/platform, got %d", recDeny.Code)
	}

	reqPutAcc := httptest.NewRequest(http.MethodPut, "/users/u1/account", strings.NewReader(`{"name":"Alice","email":"alice@example.com"}`)).WithContext(platCtx)
	recPutAcc := httptest.NewRecorder()
	h.ServeHTTP(recPutAcc, reqPutAcc)
	if recPutAcc.Code != http.StatusCreated {
		t.Fatalf("put account failed: %d %s", recPutAcc.Code, recPutAcc.Body.String())
	}

	reqGetUser := httptest.NewRequest(http.MethodGet, "/users/u1", nil).WithContext(platCtx)
	recGetUser := httptest.NewRecorder()
	h.ServeHTTP(recGetUser, reqGetUser)
	if recGetUser.Code != http.StatusOK || !strings.Contains(recGetUser.Body.String(), `"alice"`) {
		t.Fatalf("get user failed: %d %s", recGetUser.Code, recGetUser.Body.String())
	}

	reqPutCfg := httptest.NewRequest(http.MethodPut, "/config/platform/models", strings.NewReader(`{"freeTierModelRef":"x"}`)).WithContext(platCtx)
	recPutCfg := httptest.NewRecorder()
	h.ServeHTTP(recPutCfg, reqPutCfg)
	if recPutCfg.Code != http.StatusOK {
		t.Fatalf("put config failed: %d", recPutCfg.Code)
	}

	reqSizing := httptest.NewRequest(http.MethodGet, "/sizing-profiles/small", nil).WithContext(platCtx)
	recSizing := httptest.NewRecorder()
	h.ServeHTTP(recSizing, reqSizing)
	if recSizing.Code != http.StatusOK || !strings.Contains(recSizing.Body.String(), `"cpu":"2"`) {
		t.Fatalf("get sizing profile failed: %d %s", recSizing.Code, recSizing.Body.String())
	}

	gitHost, _ := hosts.NewGiteaGitHost(hosts.GitHostConfig{
		APIBaseURL: "http://gitea.local/api/v1",
		Token:      func() string { return "tok" },
		AdminBasicAuth: func() *hosts.GiteaAdminBasicAuth {
			return &hosts.GiteaAdminBasicAuth{Username: "gitea-admin", Password: "secret"}
		},
		HTTPClient: &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tokens") {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`[]`))}, nil
				}
				if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/tokens") {
					return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(`{"id":1,"sha1":"gitea-http-secret"}`))}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"id":1}`))}, nil
			}),
		},
	})
	giteaH := NewGiteaAdminHandler(GiteaAdminDeps{GitHost: gitHost, Store: store})
	reqToken := httptest.NewRequest(http.MethodPost, "/http-token", strings.NewReader(`{"org":"alice"}`)).WithContext(gwCtx)
	recToken := httptest.NewRecorder()
	giteaH.ServeHTTP(recToken, reqToken)
	if recToken.Code != http.StatusOK || !strings.Contains(recToken.Body.String(), "gitea-http-secret") {
		t.Fatalf("gitea http-token failed: %d %s", recToken.Code, recToken.Body.String())
	}
}

type mockReleaseStore struct {
	rel *platformstate.GatewayRelease
}

func (m *mockReleaseStore) GetUser(_ context.Context, _ string) (*platformstate.PlatformUserRecord, error) {
	return &platformstate.PlatformUserRecord{UID: "u1", Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}}, nil
}
func (m *mockReleaseStore) GetGatewayRoot(_ context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	live := 1
	return &platformstate.GatewayRoot{GatewayID: gwID, DesiredStatus: "running", LiveRelease: &live}, nil
}
func (m *mockReleaseStore) ListSharedGatewayRoots(_ context.Context) ([]platformstate.GatewayRoot, error) {
	live := 1
	return []platformstate.GatewayRoot{{GatewayID: "shared1", DesiredStatus: "running", GatewayClass: "shared", LiveRelease: &live}}, nil
}
func (m *mockReleaseStore) GetGatewayRelease(_ context.Context, _ string, _ int) (*platformstate.GatewayRelease, error) {
	return m.rel, nil
}
func (m *mockReleaseStore) GetPlatformReleaseImageTag(_ context.Context) (string, error) {
	return "", nil
}

type mockReaperBlobs struct{ fleetbroker.BlobStore }

func (mockReaperBlobs) DeletePrefix(context.Context, string) error { return nil }

type mockReaperStore struct {
	recs    []platformstate.AgentImportRecord
	deleted []string
}

func (m *mockReaperStore) ListExpiredAgentImports(_ context.Context, _ int64, _ int) ([]platformstate.AgentImportRecord, error) {
	return m.recs, nil
}
func (m *mockReaperStore) DeleteAgentImport(_ context.Context, uid, importID string) error {
	m.deleted = append(m.deleted, uid+"/"+importID)
	return nil
}

func TestOpenClawReleaseAndAgentImportReaper(t *testing.T) {
	relHandler := NewOpenClawReleaseHandler(OpenClawReleaseDeps{
		Store: &mockReleaseStore{
			rel: &platformstate.GatewayRelease{
				CreatedAt: 1700000000000,
				Payload:   map[string]any{"imageTag": "abcdef12-oc2026.12.1"},
			},
		},
		Verify: func(_ context.Context, tok string) (middleware.AuthUser, error) {
			return middleware.AuthUser{UID: "u1"}, nil
		},
	})
	recRel := httptest.NewRecorder()
	relHandler.ServeHTTP(recRel, httptest.NewRequest(http.MethodGet, "/", nil))
	if recRel.Code != http.StatusOK || !strings.Contains(recRel.Body.String(), `"2026.12.1"`) {
		t.Fatalf("openclaw-release / failed: %d %s", recRel.Code, recRel.Body.String())
	}

	reqMe := httptest.NewRequest(http.MethodGet, "/me", nil)
	reqMe.Header.Set("Authorization", "Bearer tok")
	recMe := httptest.NewRecorder()
	relHandler.ServeHTTP(recMe, reqMe)
	if recMe.Code != http.StatusOK || !strings.Contains(recMe.Body.String(), `"2026.12.1"`) {
		t.Fatalf("openclaw-release /me failed: %d %s", recMe.Code, recMe.Body.String())
	}

	slug := "alice"
	reapStore := &mockReaperStore{
		recs: []platformstate.AgentImportRecord{{UID: "u1", ImportID: "imp1", Kind: "import", Slug: &slug}},
	}
	reapDeps := AgentImportReaperDeps{
		Store:       reapStore,
		BearerToken: "reap-secret",
		Now:         func() time.Time { return time.Unix(1700000000, 0) },
	}
	reqReap := httptest.NewRequest(http.MethodPost, "/", nil)
	reqReap.Header.Set("Authorization", "Bearer reap-secret")
	recReap := httptest.NewRecorder()
	NewAgentImportReaperHandler(reapDeps).ServeHTTP(recReap, reqReap)
	if recReap.Code != 503 || len(reapStore.deleted) != 0 {
		t.Fatal("lost receipt with unavailable blob storage")
	}
	reapDeps.Blobs = mockReaperBlobs{}
	recReap = httptest.NewRecorder()
	NewAgentImportReaperHandler(reapDeps).ServeHTTP(recReap, reqReap)
	if recReap.Code != http.StatusOK || len(reapStore.deleted) != 1 {
		t.Fatalf("agent-import-reaper failed: %d body=%s deleted=%v", recReap.Code, recReap.Body.String(), reapStore.deleted)
	}
	var out map[string]any
	_ = json.Unmarshal(recReap.Body.Bytes(), &out)
	if out["cleaned"] != float64(1) {
		t.Fatalf("expected cleaned=1, got %+v", out)
	}
}
func (m *mockPlatformStore) ListProjectMembers(_ context.Context, slug, project, uid string) ([]platformstate.WorkspaceProjectMember, error) {
	if uid != "" && uid != "u1" {
		return nil, nil
	}
	return []platformstate.WorkspaceProjectMember{{WorkspaceSlug: slug, ProjectSlug: project, UID: "u1", Role: "owner"}}, nil
}
func (m *mockPlatformStore) FindChannelByMattermostID(_ context.Context, id string) (*platformstate.WorkspaceChannel, error) {
	return &platformstate.WorkspaceChannel{ChannelID: "general", MattermostChannelID: &id}, nil
}
func (m *mockPlatformStore) GetAgentIdentity(_ context.Context, uid string) (map[string]any, error) {
	return map[string]any{"uid": uid, "mattermostUserId": "agent1"}, nil
}

func (m *mockPlatformStore) AddAgents(context.Context, string, []string) error { return nil }

func (m *mockPlatformStore) FindByAgent(_ context.Context, id, gw string) (*platformstate.PlatformUserRecord, error) {
	for _, u := range m.users {
		for _, ag := range u.Agents.AgentIDs {
			if ag == id && (gw == "" || u.Gateway != nil && u.Gateway.GatewayID == gw) {
				return u, nil
			}
		}
	}
	return nil, nil
}
func (m *mockPlatformStore) GetFleetRegistry(_ context.Context, gwID string) (*platformstate.FleetRegistryRecord, error) {
	if m.fleetRegistryErr != nil {
		return nil, m.fleetRegistryErr
	}
	if m.fleetByID != nil {
		return m.fleetByID[gwID], nil
	}
	return m.fleet, nil
}
func (m *mockPlatformStore) PutScheduleTicket(_ context.Context, t platformstate.GatewayTicket) error {
	m.schedule = &t
	return nil
}
func (m *mockPlatformStore) GetGatewayTicket(_ context.Context, id string) (*platformstate.GatewayTicket, error) {
	if m.schedule != nil && m.schedule.TicketID == id {
		return m.schedule, nil
	}
	return nil, nil
}
func (m *mockPlatformStore) DeleteGatewayTicket(_ context.Context, id string) error {
	if m.schedule != nil && m.schedule.TicketID == id {
		m.schedule = nil
	}
	return nil
}
func (m *mockPlatformStore) CreateControlTicket(_ context.Context, t platformstate.ControlTicket) error {
	if m.ticket != nil && m.ticket.TicketHash == t.TicketHash {
		return &platformstate.AlreadyExistsError{}
	}
	m.ticket = &t
	return nil
}
func (m *mockPlatformStore) GetControlTicket(_ context.Context, id string) (*platformstate.ControlTicket, error) {
	if m.ticket != nil && m.ticket.TicketHash == id {
		return m.ticket, nil
	}
	return nil, nil
}
func (m *mockPlatformStore) MarkControlTicketRedeemed(_ context.Context, id string, now int64) error {
	if m.ticket == nil || m.ticket.TicketHash != id || m.ticket.RedeemedAt != nil {
		return &platformstate.FenceMismatchError{}
	}
	m.ticket.RedeemedAt = &now
	return nil
}
func (m *mockPlatformStore) PutAgentIdentity(context.Context, string, string, int64) error {
	return nil
}
func (m *mockPlatformStore) SubscriptionSummaries(context.Context, string) ([]map[string]any, error) {
	return nil, nil
}

func (m *mockPlatformStore) ListOperationsForUID(context.Context, string, string, []string) ([]platformstate.OperationRecord, error) {
	return nil, nil
}
