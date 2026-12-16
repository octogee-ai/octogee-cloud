package brokers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/usageledger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

type controlGatewayFixture struct {
	publicroutes.UserGatewaysStore
	store *mockBrokerAllStore
	now   int64
}

func (f controlGatewayFixture) GetGatewayRoot(ctx context.Context, id string) (*platformstate.GatewayRoot, error) {
	return f.store.GetGatewayRoot(ctx, id)
}
func (f controlGatewayFixture) GetGatewayAssignment(ctx context.Context, id, uid string) (*platformstate.GatewayAssignment, error) {
	return f.store.GetAssignment(ctx, id, uid)
}
func (f controlGatewayFixture) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return f.store.GetUser(ctx, uid)
}
func (f controlGatewayFixture) GetFleetRegistry(_ context.Context, id string) (*platformstate.FleetRegistryRecord, error) {
	return &platformstate.FleetRegistryRecord{GatewayID: id, Release: 1, Lifecycle: "serving", Heartbeat: record{"status": "ready", "lastHeartbeatAt": f.now, "configStatus": record{"runtimeReady": true, "runtimeHealth": "healthy", "runtimeHealthCheckedAt": f.now, "observedAt": f.now, "dashboardControlState": "ready", "dashboardControlObservedAt": f.now, "dashboardControlProtocol": record{"protocol": "openclaw-dashboard-bridge", "version": 1}}}}, nil
}

type mockBrokerAllStore struct {
	users         map[string]*platformstate.PlatformUserRecord
	slugs         map[string]*platformstate.PlatformUserRecord
	secrets       map[string]*platformstate.UserSecret
	modelCreds    map[string]*platformstate.ModelCredentialRecord
	flows         map[string]*SubscriptionFlow
	roots         map[string]*platformstate.GatewayRoot
	gwTickets     map[string]*platformstate.GatewayTicket
	ctrlTickets   map[string]*platformstate.ControlTicket
	ctrlSess      map[string]*platformstate.ControlSession
	ws            map[string]*platformstate.WorkspaceRecord
	projs         map[string]*platformstate.WorkspaceProject
	channels      map[string]*platformstate.WorkspaceChannel
	imports       map[string]*platformstate.AgentImportRecord
	importPtrs    map[string]*platformstate.AgentImportPointer
	usageSummary  *usageledger.OwnerUsageSummary
	usageErr      error
	fundedLedgers map[string]*usageledger.StoredFundedBudgetLedger
	fundedErr     error
}

func (m *mockBrokerAllStore) GetUser(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return m.users[uid], nil
}
func (m *mockBrokerAllStore) FindUserBySlug(_ context.Context, slug string) (*platformstate.PlatformUserRecord, error) {
	return m.slugs[slug], nil
}
func (m *mockBrokerAllStore) FindUserByMattermostUserID(_ context.Context, mm string) (*platformstate.PlatformUserRecord, error) {
	for _, u := range m.users {
		if u.MattermostUserID != nil && *u.MattermostUserID == mm {
			return u, nil
		}
	}
	return nil, nil
}
func (m *mockBrokerAllStore) ListUsersByGateway(_ context.Context, gwID string) ([]platformstate.PlatformUserRecord, error) {
	var out []platformstate.PlatformUserRecord
	for _, u := range m.users {
		if u.Gateway != nil && u.Gateway.GatewayID == gwID {
			out = append(out, *u)
		}
	}
	return out, nil
}
func (m *mockBrokerAllStore) GetModelCredential(_ context.Context, uid string) (*platformstate.ModelCredentialRecord, error) {
	return m.modelCreds[uid], nil
}
func (m *mockBrokerAllStore) PutModelCredential(_ context.Context, c platformstate.ModelCredentialRecord) error {
	m.modelCreds[c.UID] = &c
	return nil
}
func (m *mockBrokerAllStore) GetUserSecret(_ context.Context, uid, sid string) (*platformstate.UserSecret, error) {
	return m.secrets[uid+":"+sid], nil
}
func (m *mockBrokerAllStore) CreateSubscriptionFlow(_ context.Context, f SubscriptionFlow) error {
	m.flows[f.FlowID] = &f
	return nil
}
func (m *mockBrokerAllStore) GetSubscriptionFlow(_ context.Context, fid string) (*SubscriptionFlow, error) {
	return m.flows[fid], nil
}
func (m *mockBrokerAllStore) ReadUserUsageSummary(_ context.Context, _ string, _ int64) (*usageledger.OwnerUsageSummary, error) {
	if m.usageErr != nil {
		return nil, m.usageErr
	}
	if m.usageSummary != nil {
		return m.usageSummary, nil
	}
	return &usageledger.OwnerUsageSummary{BalanceUsd: 10}, nil
}
func (m *mockBrokerAllStore) ReadFundedBudgetLedger(_ context.Context, ledgerKey string) (*usageledger.StoredFundedBudgetLedger, error) {
	if m.fundedErr != nil {
		return nil, m.fundedErr
	}
	if m.fundedLedgers == nil {
		return nil, nil
	}
	return m.fundedLedgers[ledgerKey], nil
}
func (m *mockBrokerAllStore) GetGatewayRoot(_ context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	return m.roots[gwID], nil
}
func (m *mockBrokerAllStore) GetFleetRegistry(_ context.Context, id string) (*platformstate.FleetRegistryRecord, error) {
	return &platformstate.FleetRegistryRecord{GatewayID: id, Lifecycle: "serving"}, nil
}
func (m *mockBrokerAllStore) GetAssignment(_ context.Context, id, uid string) (*platformstate.GatewayAssignment, error) {
	return &platformstate.GatewayAssignment{UID: uid, GatewayID: id, Slug: "alice", State: "serving"}, nil
}
func (m *mockBrokerAllStore) ListOperationsForUID(context.Context, string, string, []string) ([]platformstate.OperationRecord, error) {
	return nil, nil
}
func (m *mockBrokerAllStore) ListProjectMembers(context.Context, string, string, string) ([]platformstate.WorkspaceProjectMember, error) {
	return nil, nil
}
func (m *mockBrokerAllStore) ListProjectsByOwner(_ context.Context, uid string) ([]platformstate.WorkspaceProject, error) {
	var rows []platformstate.WorkspaceProject
	for _, p := range m.projs {
		if p.OwnerUID == uid {
			rows = append(rows, *p)
		}
	}
	return rows, nil
}
func (m *mockBrokerAllStore) GetGatewayTicket(_ context.Context, id string) (*platformstate.GatewayTicket, error) {
	return m.gwTickets[id], nil
}
func (m *mockBrokerAllStore) CreateGatewayTicket(_ context.Context, t platformstate.GatewayTicket) error {
	m.gwTickets[t.TicketID] = &t
	return nil
}
func (m *mockBrokerAllStore) DeleteGatewayTicket(_ context.Context, id, _ string) error {
	delete(m.gwTickets, id)
	return nil
}
func (m *mockBrokerAllStore) GetControlTicket(_ context.Context, h string) (*platformstate.ControlTicket, error) {
	return m.ctrlTickets[h], nil
}
func (m *mockBrokerAllStore) MarkControlTicketRedeemed(_ context.Context, h string, at int64) error {
	if t := m.ctrlTickets[h]; t != nil {
		t.RedeemedAt = &at
	}
	return nil
}
func (m *mockBrokerAllStore) GetControlSession(_ context.Context, h string) (*platformstate.ControlSession, error) {
	return m.ctrlSess[h], nil
}
func (m *mockBrokerAllStore) PutControlSession(_ context.Context, cs platformstate.ControlSession) error {
	m.ctrlSess[cs.SessionHash] = &cs
	return nil
}
func (m *mockBrokerAllStore) GetWorkspace(_ context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return m.ws[slug], nil
}
func (m *mockBrokerAllStore) GetWorkspaceProject(_ context.Context, ws, ps string) (*platformstate.WorkspaceProject, error) {
	return m.projs[ws+"/"+ps], nil
}
func (m *mockBrokerAllStore) ListWorkspaceProjects(_ context.Context, _ string) ([]platformstate.WorkspaceProject, error) {
	return nil, nil
}
func (m *mockBrokerAllStore) GetWorkspaceChannel(_ context.Context, scope platformstate.WorkspaceChannelScope, id string) (*platformstate.WorkspaceChannel, error) {
	return m.channels[scope.WorkspaceSlug+":"+id], nil
}
func (m *mockBrokerAllStore) ListWorkspaceChannels(_ context.Context, _ platformstate.WorkspaceChannelScope) ([]platformstate.WorkspaceChannel, error) {
	return nil, nil
}
func (m *mockBrokerAllStore) GetAgentImport(_ context.Context, uid, id string) (*platformstate.AgentImportRecord, error) {
	return m.imports[uid+":"+id], nil
}
func (m *mockBrokerAllStore) PutAgentImport(_ context.Context, rec platformstate.AgentImportRecord) error {
	m.imports[rec.UID+":"+rec.ImportID] = &rec
	return nil
}
func (m *mockBrokerAllStore) GetAgentImportPointer(_ context.Context, uid, ptr string) (*platformstate.AgentImportPointer, error) {
	return m.importPtrs[uid+":"+ptr], nil
}
func (m *mockBrokerAllStore) PutAgentImportPointer(_ context.Context, uid, ptr string, val platformstate.AgentImportPointer) error {
	m.importPtrs[uid+":"+ptr] = &val
	return nil
}

type mockTokenStore struct {
	revoked bool
}

func (m *mockTokenStore) IssueToken(_ context.Context, in IssueModelTokenInput) (*IssuedModelToken, error) {
	exp := in.NowMs + 3600*1000
	return &IssuedModelToken{
		Token:  "octk_test_token_value",
		Record: platformstate.ModelBrokerToken{GatewayID: in.GatewayID, ExpiresAt: &exp},
	}, nil
}
func (m *mockTokenStore) RevokeGatewayToken(_ context.Context, _, _ string, _ int64) (bool, error) {
	m.revoked = true
	return true, nil
}
func (m *mockTokenStore) DeleteExpiredOwnerTokens(_ context.Context, _ string, _ int64) error {
	return nil
}
func (m *mockTokenStore) RevokeOwnerGatewayTokens(_ context.Context, _, _ string, _ int64) error {
	return nil
}

type mockSecretStore struct {
	values map[string]string
}

func (m *mockSecretStore) WriteSecret(_ context.Context, in secretstore.SecretWrite) (string, error) {
	m.values[in.Name] = in.Value
	return "v1", nil
}
func (m *mockSecretStore) AddSecretVersionIfExists(_ context.Context, name, value string) (secretstore.SecretVersionWriteResult, error) {
	m.values[name] = value
	return secretstore.SecretVersionWriteResult{OK: true}, nil
}
func (m *mockSecretStore) AddSecretVersionKeepingLatest(_ context.Context, name, value string) (secretstore.SubscriptionSecretVersionResult, error) {
	m.values[name] = value
	return secretstore.SubscriptionSecretVersionResult{OK: true, Changed: true}, nil
}
func (m *mockSecretStore) SecretExists(_ context.Context, name string) (bool, error) {
	_, ok := m.values[name]
	return ok, nil
}
func (m *mockSecretStore) ReadSecret(_ context.Context, name, _ string) (string, error) {
	return m.values[name], nil
}
func (m *mockSecretStore) ReadSecretWithLabels(_ context.Context, name, _ string) (string, map[string]string, error) {
	return m.values[name], nil, nil
}
func (m *mockSecretStore) ArchiveSecret(_ context.Context, _ string) (int, error) { return 0, nil }
func (m *mockSecretStore) DeleteSecret(_ context.Context, name string) (bool, error) {
	delete(m.values, name)
	return true, nil
}
func (m *mockSecretStore) ProvisionGatewayAuthSecret(_ context.Context, _, _ string) (string, bool, error) {
	return "", false, nil
}

type mockBlobMem struct {
	data map[string][]byte
}

func (m *mockBlobMem) Save(_ context.Context, key string, data []byte, _ string, _ string) error {
	m.data[key] = data
	return nil
}
func (m *mockBlobMem) Download(_ context.Context, key string) (*fleetbroker.BlobObject, error) {
	b, ok := m.data[key]
	if !ok {
		return nil, nil
	}
	return &fleetbroker.BlobObject{Bytes: b, Revision: "1"}, nil
}
func (m *mockBlobMem) Move(_ context.Context, from, to string) error                 { return nil }
func (m *mockBlobMem) Delete(_ context.Context, key, _ string) error                 { return nil }
func (m *mockBlobMem) DeletePrefix(_ context.Context, prefix string) error           { return nil }
func (m *mockBlobMem) ListPrefix(_ context.Context, prefix string) ([]string, error) { return nil, nil }
func (m *mockBlobMem) Metadata(_ context.Context, key string) (*fleetbroker.BlobMetadata, error) {
	return nil, nil
}
func (m *mockBlobMem) SignedURL(_ context.Context, in fleetbroker.BlobSignedURLInput, exp time.Time) (*fleetbroker.BlobSignedURL, error) {
	return &fleetbroker.BlobSignedURL{URL: "https://example.com/" + in.GCSPath}, nil
}

func TestModelKeyIssuerAndByokAndConnectorsAndAuthBrokers(t *testing.T) {
	slug := "alice"
	mmID := "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	chID := "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	store := &mockBrokerAllStore{
		users: map[string]*platformstate.PlatformUserRecord{
			"u1": {UID: "u1", Slug: &slug, MattermostUserID: &mmID, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}, OpenClaw: platformstate.UserOpenClawState{Status: "complete", AgentID: "octogee-alice-coach"}},
		},
		slugs: map[string]*platformstate.PlatformUserRecord{
			"alice": {UID: "u1", Slug: &slug, MattermostUserID: &mmID, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}, OpenClaw: platformstate.UserOpenClawState{Status: "complete", AgentID: "octogee-alice-coach"}},
		},
		secrets: map[string]*platformstate.UserSecret{
			"u1:coachMattermost": {SecretID: "coachMattermost", Kind: "coach-mattermost", PersonalToken: "coach-secret-token"},
		},
		modelCreds: map[string]*platformstate.ModelCredentialRecord{
			"u1": {UID: "u1", Active: true, Provider: "anthropic", SecretName: "byosub-u1-anthropic"},
		},
		flows: map[string]*SubscriptionFlow{},
		roots: map[string]*platformstate.GatewayRoot{
			"gw1": {GatewayID: "gw1", DesiredStatus: "running", GatewayClass: "isolated", OwnerUID: strPtr("u1"), BuilderSlug: &slug},
		},
		gwTickets:   map[string]*platformstate.GatewayTicket{"t1": {TicketID: "t1", UID: "u1", GatewayID: "gw1", ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Grant: map[string]any{"purpose": "openclaw-ws"}}},
		ctrlTickets: map[string]*platformstate.ControlTicket{},
		ctrlSess:    map[string]*platformstate.ControlSession{},
		ws:          map[string]*platformstate.WorkspaceRecord{"alice": {Slug: "alice", OwnerUID: "u1"}},
		projs:       map[string]*platformstate.WorkspaceProject{},
		channels:    map[string]*platformstate.WorkspaceChannel{"alice:coach-dm": {MattermostChannelID: &chID}},
		imports:     map[string]*platformstate.AgentImportRecord{},
		importPtrs:  map[string]*platformstate.AgentImportPointer{},
	}

	tokStore := &mockTokenStore{}
	mkHandler := NewModelKeyIssuerHandler(ModelKeyIssuerDeps{Tokens: tokStore, BearerToken: "issuer-secret"})
	reqMK := httptest.NewRequest(http.MethodPost, "/issue", strings.NewReader(`{"gatewayId":"gw1","ownerUid":"u1","secretName":"gateway-model-key-gw1","provider":"anthropic"}`))
	reqMK.Header.Set("Authorization", "Bearer issuer-secret")
	recMK := httptest.NewRecorder()
	mkHandler.ServeHTTP(recMK, reqMK)
	if recMK.Code != http.StatusOK || !strings.Contains(recMK.Body.String(), "octk_test_token_value") {
		t.Fatalf("model-keys/issue failed: %d %s", recMK.Code, recMK.Body.String())
	}

	secStore := &mockSecretStore{values: map[string]string{"byok-alice-openai": "sk-test-openai", "byosub-u1-anthropic": "sub-tok"}}
	gwCtx := middleware.WithBoundTenant(context.Background(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1", PodName: "octogee-gateway-gw1-aa", PodUID: "p1"})
	byokH := NewByokBrokerHandler(ByokBrokerDeps{Store: store, Secrets: secStore, TokenStore: tokStore})

	recKey := httptest.NewRecorder()
	byokH.ServeHTTP(recKey, httptest.NewRequest(http.MethodPost, "/api-key", strings.NewReader(`{"id":"byok-alice-openai"}`)).WithContext(gwCtx))
	if recKey.Code != http.StatusOK || !strings.Contains(recKey.Body.String(), "sk-test-openai") {
		t.Fatalf("byok /api-key failed: %d %s", recKey.Code, recKey.Body.String())
	}

	recTok := httptest.NewRecorder()
	byokH.ServeHTTP(recTok, httptest.NewRequest(http.MethodPost, "/agent-model-token", strings.NewReader(`{"agentId":"octogee-alice-coach","provider":"anthropic","purpose":"chat"}`)).WithContext(gwCtx))
	if recTok.Code != http.StatusOK || !strings.Contains(recTok.Body.String(), "octk_test_token_value") {
		t.Fatalf("byok /agent-model-token failed: %d %s", recTok.Code, recTok.Body.String())
	}

	recFlow := httptest.NewRecorder()
	byokH.ServeHTTP(recFlow, httptest.NewRequest(http.MethodPost, "/byosub-flow", strings.NewReader(`{"agentId":"octogee-alice-coach","flowId":"flow_123456","provider":"claude-max"}`)).WithContext(gwCtx))
	if recFlow.Code != http.StatusOK {
		t.Fatalf("byok /byosub-flow failed: %d %s", recFlow.Code, recFlow.Body.String())
	}

	now := time.UnixMilli(1700000000000)
	rtH := NewOpenClawRuntimeHandler(OpenClawRuntimeDeps{Store: store, Now: func() time.Time { return now }})
	store.gwTickets["t1"].ExpiresAt = now.Add(time.Minute).UnixMilli()
	recRedeem := httptest.NewRecorder()
	rtH.ServeHTTP(recRedeem, httptest.NewRequest(http.MethodPost, "/ws/redeem", strings.NewReader(`{"ticketId":"t1"}`)).WithContext(gwCtx))
	if recRedeem.Code != http.StatusOK || !strings.Contains(recRedeem.Body.String(), `"expectedAgentId":"octogee-alice-coach"`) {
		t.Fatalf("openclaw /ws/redeem failed: %d %s", recRedeem.Code, recRedeem.Body.String())
	}
	recReplay := httptest.NewRecorder()
	rtH.ServeHTTP(recReplay, httptest.NewRequest(http.MethodPost, "/ws/redeem", strings.NewReader(`{"ticketId":"t1"}`)).WithContext(gwCtx))
	if recReplay.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed ticket, got %d", recReplay.Code)
	}

	live := 1
	store.roots["gw1"].LiveRelease = &live
	store.roots["gw1"].DesiredRelease = 1
	store.roots["gw1"].BuilderAccess = record{"controlUiEnabled": true}
	ctrlH := NewOpenClawControlBrokerHandler(OpenClawControlDeps{
		Runtime: OpenClawRuntimeDeps{Now: func() time.Time { return now }},
		transaction: func(_ context.Context, fn controlOperation) error {
			return fn(controlGatewayFixture{store: store, now: now.UnixMilli()}, store)
		},
	})
	store.ctrlTickets[sha256ControlHash("ctrl-tok")] = &platformstate.ControlTicket{
		TicketHash: sha256ControlHash("ctrl-tok"),
		GatewayID:  "gw1",
		UID:        "u1",
		ExpiresAt:  now.Add(time.Minute).UnixMilli(),
		Grant:      map[string]any{"workspaceSlug": "alice", "revisionId": "gw1"},
	}
	sessID := "12345678-1234-4234-8234-123456789abc"
	recCtrl := httptest.NewRecorder()
	ctrlH.ServeHTTP(recCtrl, httptest.NewRequest(http.MethodPost, "/redeem", strings.NewReader(`{"gatewayId":"gw1","revisionId":"gw1","ticket":"ctrl-tok","sessionId":"`+sessID+`"}`)).WithContext(gwCtx))
	var grant struct {
		RevisionID string `json:"revisionId"`
		ExpiresAt  int64  `json:"expiresAt"`
	}
	if recCtrl.Code != http.StatusOK || json.Unmarshal(recCtrl.Body.Bytes(), &grant) != nil || grant.RevisionID != "gw1" || grant.ExpiresAt != now.UnixMilli()+OpenClawControlSessionTTLMs {
		t.Fatalf("openclaw-control/redeem failed: %d %s", recCtrl.Code, recCtrl.Body.String())
	}
	recCtrlAuth := httptest.NewRecorder()
	ctrlH.ServeHTTP(recCtrlAuth, httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(`{"gatewayId":"gw1","revisionId":"gw1","sessionId":"`+sessID+`"}`)).WithContext(gwCtx))
	if recCtrlAuth.Code != http.StatusNoContent || recCtrlAuth.Body.Len() != 0 {
		t.Fatalf("openclaw-control/authorize failed: %d %s", recCtrlAuth.Code, recCtrlAuth.Body.String())
	}

	ts := "1700000000000"
	commitPayload := `{"agentId":"octogee-alice-coach","slug":"alice","project":null}`
	commitSig := ComputeProofSignature("octogee-workspace-commit-v1", "coach-secret-token", ts, WorkspaceCommitProofPath, commitPayload)
	wcH := NewWorkspaceCommitProofBrokerHandler(AuthBrokersDeps{Store: store, Now: func() time.Time { return now }})
	wcReqBody, _ := json.Marshal(map[string]any{
		"target": map[string]any{"agentId": "octogee-alice-coach", "slug": "alice", "project": nil},
		"proof":  map[string]any{"timestamp": ts, "signature": commitSig, "body": commitPayload},
	})
	recWC := httptest.NewRecorder()
	wcH.ServeHTTP(recWC, httptest.NewRequest(http.MethodPost, "/verify-proof", strings.NewReader(string(wcReqBody))).WithContext(gwCtx))
	if recWC.Code != http.StatusOK || !strings.Contains(recWC.Body.String(), `"workspace"`) {
		t.Fatalf("workspace-commit verify-proof failed: %d %s", recWC.Code, recWC.Body.String())
	}

	oaPayload := `{"agentId":"octogee-alice-coach","action":"list"}`
	oaSig := ComputeProofSignature("octogee-owner-automation-v1", "coach-secret-token", ts, OwnerAutomationsProofPath, oaPayload)
	oaH := NewOwnerAutomationAuthorizationBrokerHandler(AuthBrokersDeps{Store: store, Now: func() time.Time { return now }})
	oaReqBody, _ := json.Marshal(map[string]any{
		"gatewayId": "gw1",
		"proof":     map[string]any{"timestamp": ts, "signature": oaSig, "body": oaPayload},
	})
	recOA := httptest.NewRecorder()
	oaH.ServeHTTP(recOA, httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(string(oaReqBody))).WithContext(gwCtx))
	if recOA.Code != http.StatusOK || !strings.Contains(recOA.Body.String(), `"coachChannelId"`) {
		t.Fatalf("owner-automations authorize failed: %d %s", recOA.Code, recOA.Body.String())
	}

	vaults, err := ListObsidianRemoteVaults(context.Background(), "obs-token", func(_ context.Context, args []string, _ string, _ time.Duration) (ObsidianCommandResult, error) {
		return ObsidianCommandResult{Stdout: "Vaults:\n  v123 \"Notes\" (us-east)\n"}, nil
	})
	if err != nil || len(vaults) != 1 || vaults[0].ID != "v123" || vaults[0].Name != "Notes" {
		t.Fatalf("obsidian remote vault parser failed: %+v err=%v", vaults, err)
	}

	userCtx := middleware.WithAuthUser(gwCtx, middleware.AuthUser{UID: "u1", WorkspaceSlug: "alice"})
	impH := NewAgentImportBrokerHandler(AgentImportDeps{
		Store: store,
		Blobs: &mockBlobMem{data: map[string][]byte{}},
		Now:   func() time.Time { return now },
	})
	recImp := httptest.NewRecorder()
	impH.ServeHTTP(recImp, httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(`{"gatewayId":"gw1","intent":"preview"}`)).WithContext(userCtx))
	if recImp.Code != http.StatusOK || !strings.Contains(recImp.Body.String(), `"alice"`) {
		t.Fatalf("agent-imports/authorize failed: %d %s", recImp.Code, recImp.Body.String())
	}

	store.secrets["u1:github"] = &platformstate.UserSecret{SecretID: "github", Kind: "connector", EncryptedAccessToken: strPtr("gh-plain-token")}
	connH := NewConnectorTokenBrokerHandler(ConnectorTokenBrokerDeps{Store: store, ReadFreshToken: func(ctx context.Context, uid, id string) (string, string, error) {
		s, err := store.GetUserSecret(ctx, uid, id)
		return *s.EncryptedAccessToken, "", err
	}})
	recConn := httptest.NewRecorder()
	connH.ServeHTTP(recConn, httptest.NewRequest(http.MethodPost, "/access-token", strings.NewReader(`{"connectorId":"github","uid":"u1"}`)).WithContext(gwCtx))
	if recConn.Code != http.StatusOK || !strings.Contains(recConn.Body.String(), "gh-plain-token") {
		t.Fatalf("connector access-token failed: %d %s", recConn.Code, recConn.Body.String())
	}

	wgH := NewWorkspaceGitAuthorizationBrokerHandler(AuthBrokersDeps{Store: store, ResolveFileTarget: NewWorkspaceFileResolver(store)})
	recWG := httptest.NewRecorder()
	wgH.ServeHTTP(recWG, httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(`{"gatewayId":"gw1","slug":"alice","projectSlug":null,"access":"write","resolveGithubToken":false}`)).WithContext(userCtx))
	if recWG.Code != http.StatusOK || !strings.Contains(recWG.Body.String(), `"workspace"`) {
		t.Fatalf("workspace-git/authorize failed: %d %s", recWG.Code, recWG.Body.String())
	}

	autoH := NewAutomationAuthorizationBrokerHandler(AuthBrokersDeps{Store: store})
	recAuto := httptest.NewRecorder()
	autoH.ServeHTTP(recAuto, httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(`{"gatewayId":"gw1"}`)).WithContext(userCtx))
	if recAuto.Code != http.StatusOK || !strings.Contains(recAuto.Body.String(), `"coachChannelId"`) {
		t.Fatalf("automations/authorize failed: %d %s", recAuto.Code, recAuto.Body.String())
	}

	chH := NewChannelReadinessAuthorizationBrokerHandler(AuthBrokersDeps{
		Store: store,
		VerifyChannelReady: func(_ context.Context, _, channelID, gwID string) (map[string]any, error) {
			return map[string]any{"gatewayId": gwID, "channelId": channelID, "peerKind": "channel"}, nil
		},
	})
	recCH := httptest.NewRecorder()
	chH.ServeHTTP(recCH, httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(`{"gatewayId":"gw1","channelId":"`+chID+`"}`)).WithContext(userCtx))
	if recCH.Code != http.StatusOK || !strings.Contains(recCH.Body.String(), `"peerKind":"channel"`) {
		t.Fatalf("channel-agent-readiness/authorize failed: %d %s", recCH.Code, recCH.Body.String())
	}
}

func strPtr(s string) *string { return &s }

func (m *mockBrokerAllStore) SubscriptionSummaries(_ context.Context, uid string) ([]map[string]any, error) {
	return nil, nil
}
func (m *mockBrokerAllStore) WithSubscriptionOwner(_ context.Context, _ string, _ bool, work func() error) error {
	return work()
}
func (m *mockBrokerAllStore) FindAgentOwner(_ context.Context, agentID string) (*platformstate.PlatformUserRecord, error) {
	return nil, nil
}
