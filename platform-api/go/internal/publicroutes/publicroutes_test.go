package publicroutes

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func testVerifier(users map[string]middleware.AuthUser) middleware.TokenVerifier {
	return func(_ context.Context, token string) (middleware.AuthUser, error) {
		u, ok := users[token]
		if !ok {
			return middleware.AuthUser{}, errors.New("invalid token")
		}
		return u, nil
	}
}

type fakePublicStore struct {
	users       map[string]*platformstate.PlatformUserRecord
	accounts    map[string]platformstate.UserAccountRecord
	creds       map[string]*platformstate.ModelCredentialRecord
	secrets     map[string]*platformstate.UserSecret
	gateways    map[string]*platformstate.GatewayRoot
	releases    map[string][]platformstate.GatewayRelease
	assignments map[string]platformstate.GatewayAssignment
	registry    map[string]platformstate.FleetRegistryRecord
	workspaces  map[string]*platformstate.WorkspaceRecord
	members     map[string][]platformstate.WorkspaceMember
	platConfig  map[string]*platformstate.PlatformConfigEntry
	orchConfig  *platformstate.OrchestratorConfig
	ops         map[string]platformstate.OperationRecord
	tickets     []platformstate.ControlTicket
	denials     []string
	audits      []map[string]any
}

func newFakePublicStore() *fakePublicStore {
	return &fakePublicStore{
		users:       map[string]*platformstate.PlatformUserRecord{},
		accounts:    map[string]platformstate.UserAccountRecord{},
		creds:       map[string]*platformstate.ModelCredentialRecord{},
		secrets:     map[string]*platformstate.UserSecret{},
		gateways:    map[string]*platformstate.GatewayRoot{},
		releases:    map[string][]platformstate.GatewayRelease{},
		assignments: map[string]platformstate.GatewayAssignment{},
		registry:    map[string]platformstate.FleetRegistryRecord{},
		workspaces:  map[string]*platformstate.WorkspaceRecord{},
		members:     map[string][]platformstate.WorkspaceMember{},
		platConfig:  map[string]*platformstate.PlatformConfigEntry{},
		orchConfig:  &platformstate.OrchestratorConfig{SizingProfiles: map[string]any{}, PlacementAutomationOwner: "platform"},
		ops:         map[string]platformstate.OperationRecord{},
	}
}

func (f *fakePublicStore) GetUser(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return f.users[uid], nil
}

func (f *fakePublicStore) FindUserByMattermostUserID(_ context.Context, mmID string) (*platformstate.PlatformUserRecord, error) {
	for _, u := range f.users {
		if u.MattermostUserID != nil && *u.MattermostUserID == mmID {
			return u, nil
		}
	}
	return nil, nil
}

func (f *fakePublicStore) GetUserSecret(_ context.Context, uid, secretID string) (*platformstate.UserSecret, error) {
	return f.secrets[uid+":"+secretID], nil
}

func (f *fakePublicStore) GetWorkspace(_ context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return f.workspaces[slug], nil
}

func (f *fakePublicStore) FindWorkspaceByMattermostTeamID(_ context.Context, teamID string) (*platformstate.WorkspaceRecord, error) {
	for _, ws := range f.workspaces {
		if ws.MattermostTeamID != nil && *ws.MattermostTeamID == teamID {
			return ws, nil
		}
	}
	return nil, nil
}

func (f *fakePublicStore) GetWorkspaceChannel(_ context.Context, _ platformstate.WorkspaceChannelScope, _ string) (*platformstate.WorkspaceChannel, error) {
	return nil, nil
}

func (f *fakePublicStore) CreateGatewayTicket(_ context.Context, _ platformstate.GatewayTicket) error {
	return nil
}

func (f *fakePublicStore) ListWorkspaceChannels(_ context.Context, _ platformstate.WorkspaceChannelScope) ([]platformstate.WorkspaceChannel, error) {
	return nil, nil
}

func (f *fakePublicStore) GetGatewayRoot(_ context.Context, id string) (*platformstate.GatewayRoot, error) {
	return f.gateways[id], nil
}

func (f *fakePublicStore) ListGatewayRootsByOwner(_ context.Context, ownerUID string) ([]platformstate.GatewayRoot, error) {
	var out []platformstate.GatewayRoot
	for _, g := range f.gateways {
		if g.OwnerUID != nil && *g.OwnerUID == ownerUID {
			out = append(out, *g)
		}
	}
	return out, nil
}

func (f *fakePublicStore) GetGatewayRelease(_ context.Context, id string, rel int) (*platformstate.GatewayRelease, error) {
	for _, r := range f.releases[id] {
		if r.Release == rel {
			cp := r
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakePublicStore) GetGatewayAssignment(_ context.Context, id, uid string) (*platformstate.GatewayAssignment, error) {
	a, ok := f.assignments[id+":"+uid]
	if !ok {
		return nil, nil
	}
	return &a, nil
}

func (f *fakePublicStore) GetFleetRegistry(_ context.Context, id string) (*platformstate.FleetRegistryRecord, error) {
	r, ok := f.registry[id]
	if !ok {
		return nil, nil
	}
	return &r, nil
}

func (f *fakePublicStore) ListWorkspaceMembersForUID(_ context.Context, uid string) ([]platformstate.WorkspaceMember, error) {
	return f.members[uid], nil
}

func (f *fakePublicStore) GetWorkspaceMember(_ context.Context, slug, uid string) (*platformstate.WorkspaceMember, error) {
	for _, m := range f.members[uid] {
		if m.WorkspaceSlug == slug {
			cp := m
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakePublicStore) ListProjectMembersForUID(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (f *fakePublicStore) CreateControlTicket(_ context.Context, ticket platformstate.ControlTicket) error {
	f.tickets = append(f.tickets, ticket)
	return nil
}

func (f *fakePublicStore) RecordAccessDenial(_ context.Context, _ int64, _ string, _ *string, reason string, _ map[string]any) error {
	f.denials = append(f.denials, reason)
	return nil
}

func (f *fakePublicStore) VerifiedDeploymentTarget(_ context.Context) (string, error) {
	return "local-dev", nil
}

func (f *fakePublicStore) GetPlatformConfig(_ context.Context, key string) (*platformstate.PlatformConfigEntry, error) {
	return f.platConfig[key], nil
}

func (f *fakePublicStore) PutPlatformConfig(_ context.Context, key string, val map[string]any, by string, at any) error {
	var ts *int64
	if n, ok := at.(int64); ok {
		ts = &n
	}
	f.platConfig[key] = &platformstate.PlatformConfigEntry{Key: key, Value: val, UpdatedBy: &by, UpdatedAt: ts}
	return nil
}

func TestFeaturesHandler(t *testing.T) {
	store := newFakePublicStore()
	slug := "alice"
	store.users["admin-1"] = &platformstate.PlatformUserRecord{UID: "admin-1", Slug: &slug}
	store.users["user-1"] = &platformstate.PlatformUserRecord{UID: "user-1", Slug: &slug}
	policy := NewFeaturePolicy(NewStaticFeatureFlagProvider([]FeatureFlagKey{FlagVoiceTalk, "release-repo-setup"}), time.Second, nil)
	h := NewFeaturesHandler(FeaturesDeps{
		Policy:      policy,
		VerifyToken: testVerifier(map[string]middleware.AuthUser{"adm": {UID: "admin-1", IsAdmin: true}, "usr": {UID: "user-1"}}),
		RequireUser: store.GetUser,
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer adm")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Flags map[string]bool `json:"flags"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if !body.Flags[string(FlagVoiceTalk)] || !body.Flags[string(FlagProjectRepoSource)] {
		t.Fatalf("expected admin bypass for repo source & enabled voice talk, got %v", body.Flags)
	}

	uReq := httptest.NewRequest(http.MethodGet, "/", nil)
	uReq.Header.Set("Authorization", "Bearer usr")
	uRec := httptest.NewRecorder()
	h.ServeHTTP(uRec, uReq)
	if uRec.Code != http.StatusOK {
		t.Fatalf("user status=%d", uRec.Code)
	}
	var uBody struct {
		Flags map[string]bool `json:"flags"`
	}
	_ = json.Unmarshal(uRec.Body.Bytes(), &uBody)
	if !uBody.Flags[string(FlagVoiceTalk)] || uBody.Flags[string(FlagProjectRepoSource)] {
		t.Fatalf("unexpected non-admin flags %v", uBody.Flags)
	}
	if !uBody.Flags["release-repo-setup"] {
		t.Fatalf("expected repository setup to be on, got %v", uBody.Flags)
	}
}

func TestPureGoAvatarRenderAndProfileAppearance(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 400, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 400; x++ {
			src.Set(x, y, color.RGBA{R: 120, G: 200, B: 80, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, src); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	if SniffImageKind(buf.Bytes()) != AvatarPNG {
		t.Fatalf("expected PNG sniff")
	}
	out, err := RenderAvatarPNG(buf.Bytes())
	if err != nil {
		t.Fatalf("RenderAvatarPNG: %v", err)
	}
	decoded, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decode output png: %v", err)
	}
	if decoded.Bounds().Dx() != AvatarPixelSize || decoded.Bounds().Dy() != AvatarPixelSize {
		t.Fatalf("unexpected avatar size %v", decoded.Bounds())
	}
	if err := AssertSafeSVG(`<svg><foreignObject></foreignObject></svg>`); err == nil {
		t.Fatalf("expected unsafe SVG to fail")
	}
	if err := AssertSafeSVG(`<svg><use href="https://evil.example.com/a.svg"/></svg>`); err == nil {
		t.Fatalf("expected external href SVG to fail")
	}

	coralSVG := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256"><rect width="256" height="256" rx="48" fill="#0E3D4A"/><path d="M128 22l6.5 13.9 15.2 1.8-11.2 10.6 2.9 15-13.4-7.4-13.4 7.4 2.9-15L106.3 37.7l15.2-1.8z" fill="#FFD36B"/><circle cx="128" cy="128" r="50" fill="#FF9A8A"/></svg>`
	svgOut, err := RenderAvatarPNG([]byte(coralSVG))
	if err != nil {
		t.Fatalf("RenderAvatarPNG(svg): %v", err)
	}
	svgImg, err := png.Decode(bytes.NewReader(svgOut))
	if err != nil {
		t.Fatalf("decode svg png: %v", err)
	}
	starR, starG, starB, starA := svgImg.At(128, 44).RGBA()
	if starA == 0 || starR>>8 < 240 || starG>>8 < 200 || starB>>8 > 130 {
		t.Fatalf("expected gold star pixel at (128,44), got rgba(%d,%d,%d,%d)", starR>>8, starG>>8, starB>>8, starA>>8)
	}
	bodyR, bodyG, bodyB, bodyA := svgImg.At(128, 128).RGBA()
	if bodyA == 0 || bodyR>>8 < 240 || bodyG>>8 < 140 || bodyG>>8 > 170 || bodyB>>8 < 120 || bodyB>>8 > 155 {
		t.Fatalf("expected coral body pixel at (128,128), got rgba(%d,%d,%d,%d)", bodyR>>8, bodyG>>8, bodyB>>8, bodyA>>8)
	}

	store := newFakePublicStore()
	mmID := "mmuser12345678901234567890"
	store.users["u1"] = &platformstate.PlatformUserRecord{UID: "u1", MattermostUserID: &mmID}
	store.secrets["u1:mattermost"] = &platformstate.UserSecret{PersonalToken: "mm-pat"}
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/image") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(buf.Bytes())),
					Header:     http.Header{"Content-Type": {"image/png"}},
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"id":"mmuser12345678901234567890","first_name":"Alice","last_name":"Tester"}`)),
				Header:     http.Header{"Content-Type": {"application/json"}},
			}, nil
		}),
	}
	app, err := LoadOpenClawProfileAppearance(
		context.Background(),
		store,
		"http://mm.internal",
		client,
		nil,
		"u1",
	)
	if err != nil {
		t.Fatalf("LoadOpenClawProfileAppearance: %v", err)
	}
	if app.DisplayName != "Alice Tester" || app.Avatar == nil {
		t.Fatalf("unexpected profile appearance: %+v", app)
	}
	jpegBytes, err := app.Avatar.Read(context.Background())
	if err != nil || len(jpegBytes) == 0 {
		t.Fatalf("Avatar.Read failed: %v", err)
	}
}

func TestUserGatewaysAndMattermostProxy(t *testing.T) {
	store := newFakePublicStore()
	slug := "alice"
	mmID := "mmuser12345678901234567890"
	profile := "standard"
	gwID := "gw-alice"
	ownerUID := "u1"
	store.users["u1"] = &platformstate.PlatformUserRecord{
		UID:              "u1",
		Slug:             &slug,
		MattermostUserID: &mmID,
		Gateway:          &platformstate.IsolatedGatewayMirror{GatewayID: gwID},
	}
	store.secrets["u1:mattermost"] = &platformstate.UserSecret{Kind: "builder-mattermost", PersonalToken: "mm-pat-1"}
	store.workspaces[slug] = &platformstate.WorkspaceRecord{Slug: slug, OwnerUID: "u1"}
	liveRel := 1
	store.gateways[gwID] = &platformstate.GatewayRoot{
		GatewayID:      gwID,
		GatewayClass:   "isolated",
		DesiredStatus:  "running",
		OwnerUID:       &ownerUID,
		BuilderSlug:    &slug,
		Profile:        &profile,
		LiveRelease:    &liveRel,
		DesiredRelease: 1,
		LatestRelease:  1,
		BuilderAccess:  map[string]any{"controlUiEnabled": true},
	}
	store.releases[gwID] = []platformstate.GatewayRelease{{GatewayID: gwID, Release: 1}}
	store.registry[gwID] = controlTestRegistry(gwID, time.Now().UnixMilli())
	cfg := store.registry[gwID].Heartbeat["configStatus"].(map[string]any)
	cfg["state"] = "clean"
	cfg["acceptedCommit"] = "commit"
	cfg["lastSyncedAt"] = "2026-12-14T00:00:00Z"
	cfg["lastErrorCode"] = strings.Repeat("😀", 41)
	store.assignments[gwID+":u1"] = platformstate.GatewayAssignment{GatewayID: gwID, UID: "u1", Slug: slug, State: "serving"}

	verifier := testVerifier(map[string]middleware.AuthUser{
		"tok-u1":    {UID: "u1"},
		"tok-other": {UID: "other"},
	})
	gwHandler := NewUserGatewaysHandler(UserGatewaysDeps{
		Store:         store,
		VerifyToken:   verifier,
		ReadSizingKey: func(context.Context, string) (string, error) { return "builder-1", nil },
		APIPublicURL:  "https://api.example.com",
	})

	req := httptest.NewRequest(http.MethodGet, "/gateways/me", nil)
	req.Header.Set("Authorization", "Bearer tok-u1")
	rec := httptest.NewRecorder()
	gwHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"controlUiEnabled":true`) {
		t.Fatalf("/gateways/me failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	var result struct {
		Gateways []struct {
			ConfigStatus map[string]string `json:"configStatus"`
		} `json:"gateways"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || len(result.Gateways) != 1 {
		t.Fatalf("gateway list: %v %s", err, rec.Body)
	}
	if got := result.Gateways[0].ConfigStatus; len(got) != 3 || got["state"] != "clean" || got["acceptedCommit"] != "commit" || got["lastSyncedAt"] != cfg["lastSyncedAt"] {
		t.Fatalf("unexpected public config status: %#v", got)
	}

	tReq := httptest.NewRequest(http.MethodPost, "/gateways/gw-alice/openclaw-ticket", nil)
	tReq.Header.Set("Authorization", "Bearer tok-u1")
	tRec := httptest.NewRecorder()
	gwHandler.ServeHTTP(tRec, tReq)
	if tRec.Code != http.StatusCreated || len(store.tickets) != 1 {
		t.Fatalf("ticket failed: status=%d tickets=%d body=%s", tRec.Code, len(store.tickets), tRec.Body.String())
	}

	forbReq := httptest.NewRequest(http.MethodPost, "/gateways/gw-alice/openclaw-ticket", nil)
	forbReq.Header.Set("Authorization", "Bearer tok-other")
	forbRec := httptest.NewRecorder()
	gwHandler.ServeHTTP(forbRec, forbReq)
	if forbRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-member, got %d", forbRec.Code)
	}

	if !IsAllowedMMRestRequest(http.MethodGet, "/api/v4/users/me") || IsAllowedMMRestRequest(http.MethodDelete, "/api/v4/users/me") {
		t.Fatalf("unexpected MM REST route check")
	}
	mint := NewMattermostMintHandler(MattermostProxyDeps{
		Store:        store,
		VerifyToken:  verifier,
		APIPublicURL: "https://api.example.com",
	})
	mReq := httptest.NewRequest(http.MethodPost, "/", nil)
	mReq.Header.Set("Authorization", "Bearer tok-u1")
	mRec := httptest.NewRecorder()
	mint.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), `"mmToken":"mm-pat-1"`) {
		t.Fatalf("mint failed: status=%d body=%s", mRec.Code, mRec.Body.String())
	}

	proxy := NewMattermostRestProxyHandler(MattermostProxyDeps{
		MMInternalURL: "http://mm.internal",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/v4/users/me" {
					t.Fatalf("unexpected upstream path %s", r.URL.Path)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"id":"me"}`)),
					Header:     http.Header{"Content-Type": {"application/json"}},
				}, nil
			}),
		},
	})
	pReq := httptest.NewRequest(http.MethodGet, "/api/mm/users/me", nil)
	pRec := httptest.NewRecorder()
	proxy.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK || !strings.Contains(pRec.Body.String(), `"id":"me"`) {
		t.Fatalf("proxy failed: status=%d body=%s", pRec.Code, pRec.Body.String())
	}
}

func TestMattermostCommandsVerification(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatalf("marshal pubkey: %v", err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	store := newFakePublicStore()
	slug := "alice"
	teamID := "team1234567890123456789012"
	mmUID := "mmuid123456789012345678901"
	gwID := "gw-alice"
	store.users["u1"] = &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug, MattermostUserID: &mmUID, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: gwID}}
	store.workspaces[slug] = &platformstate.WorkspaceRecord{Slug: slug, OwnerUID: "u1", MattermostTeamID: &teamID}
	ownerUID := "u1"
	liveRel := 1
	store.gateways[gwID] = &platformstate.GatewayRoot{
		GatewayID:      gwID,
		GatewayClass:   "isolated",
		DesiredStatus:  "running",
		OwnerUID:       &ownerUID,
		BuilderSlug:    &slug,
		LiveRelease:    &liveRel,
		DesiredRelease: 1,
		LatestRelease:  1,
		BuilderAccess:  map[string]any{"controlUiEnabled": true},
	}
	store.releases[gwID] = []platformstate.GatewayRelease{{GatewayID: gwID, Release: 1}}
	store.registry[gwID] = controlTestRegistry(gwID, 1_700_000_000_000)
	store.assignments[gwID+":u1"] = platformstate.GatewayAssignment{GatewayID: gwID, UID: "u1", Slug: slug, State: "serving"}

	nowMs := int64(1_700_000_000_000)
	h := NewMattermostCommandsHandler(MattermostCommandsDeps{
		Store:           store,
		RouterPublicKey: pemStr,
		CommandTokenMatches: func(_ context.Context, _ string, _ string, tok string) (bool, error) {
			return tok == "cmd-tok", nil
		},
		APIPublicURL: "https://api.example.com",
		Now:          func() time.Time { return time.UnixMilli(nowMs) },
	})

	bodyStr := "command=%2Fui&token=cmd-tok&team_id=" + teamID + "&user_id=" + mmUID + "&channel_id=chan1234567890123456789012"
	ts := "1700000000000"
	sum := sha256.Sum256([]byte(bodyStr))
	payload := "v1-mattermost-command\ncontrol-ui\n" + ts + "\n" + hex.EncodeToString(sum[:])
	sig := ed25519.Sign(priv, []byte(payload))
	req := httptest.NewRequest(http.MethodPost, "/control-ui", strings.NewReader(bodyStr))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Octogee-Mattermost-Command", "control-ui")
	req.Header.Set("X-Octogee-Mattermost-Command-Timestamp", ts)
	req.Header.Set("X-Octogee-Mattermost-Command-Signature", hex.EncodeToString(sig))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"response_type":"ephemeral"`) {
		t.Fatalf("/control-ui command failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminRoutesAuthorizationAndCRUD(t *testing.T) {
	store := newFakePublicStore()
	slug := "alice"
	store.users["u1"] = &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug}
	store.accounts["u1"] = platformstate.UserAccountRecord{UID: "u1", Name: "Alice", Email: "alice@octogee.com"}

	h := NewAdminHandler(AdminDeps{
		Store: store,
		VerifyToken: testVerifier(map[string]middleware.AuthUser{
			"usr": {UID: "u1", IsAdmin: false},
			"adm": {UID: "admin-1", IsAdmin: true},
		}),
	})

	forb := httptest.NewRequest(http.MethodGet, "/identity", nil)
	forb.Header.Set("Authorization", "Bearer usr")
	forbRec := httptest.NewRecorder()
	h.ServeHTTP(forbRec, forb)
	if forbRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin, got %d", forbRec.Code)
	}

	idReq := httptest.NewRequest(http.MethodGet, "/identity", nil)
	idReq.Header.Set("Authorization", "Bearer adm")
	idRec := httptest.NewRecorder()
	h.ServeHTTP(idRec, idReq)
	if idRec.Code != http.StatusOK || !strings.Contains(idRec.Body.String(), `"role":"admin"`) {
		t.Fatalf("admin identity failed: %d %s", idRec.Code, idRec.Body.String())
	}

	putCfg := httptest.NewRequest(http.MethodPut, "/platform-config", strings.NewReader(`{
		"freeTierModelRef":"platform-openai/gpt-6-luna",
		"opsAgentModelRef":"platform-openrouter/openai/gpt-6-luna",
		"builderAgentModelRef":"platform-openai/gpt-6.1-terra",
		"builderAgentFallbackModelRef":null
	}`))
	putCfg.Header.Set("Authorization", "Bearer adm")
	putRec := httptest.NewRecorder()
	h.ServeHTTP(putRec, putCfg)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT platform-config failed: %d %s", putRec.Code, putRec.Body.String())
	}

	for _, tc := range []struct {
		method, body, fragment string
		code                   int
	}{
		{"GET", "", "platform-openrouter/mistralai/mistral-medium-3-5", 200},
		{"PUT", `{"freeTierModelRef":"platform-openrouter/mistralai/mistral-medium-3-5"}`, defaultUserAgentFallbackRef, 200},
		{"PUT", `{"freeTierModelRef":"platform-openai/gpt-6-luna","builderAgentFallbackModelRef":null}`, `"builderAgentFallbackModelRef":null`, 200},
		{"PUT", `{"freeTierModelRef":"platform-openai/gpt-6-luna","opsAgentModelRef":"platform-openai/gpt-6-luna"}`, "invalid_model_ref", 400},
	} {
		req := httptest.NewRequest(tc.method, "/platform-config", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer adm")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.fragment) {
			t.Fatalf("%s %s code=%d missing %s", tc.method, tc.body, rec.Code, tc.fragment)
		}
	}
	for _, tc := range []struct{ method, path string }{
		{"POST", "/gateways"}, {"POST", "/users/u1/delete"}, {"GET", "/users"}, {"PUT", "/sizing-profiles/builder-1"}, {"GET", "/fleet/state"}, {"POST", "/shared-gateways"}, {"GET", "/gateway-releases/example"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer adm")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("fleet route %s reached platform handler: %d", tc.path, rec.Code)
		}
	}
	t.Setenv("DEPLOYMENT_TARGET_ID", "unverified")
	if _, err := (&AdminPlatformStateAdapter{}).VerifiedDeploymentTarget(t.Context()); err == nil {
		t.Fatal("unverified deployment target")
	}
}

func TestWorkspaceNativeAccessAndMountClusterRoutes(t *testing.T) {
	store := newFakePublicStore()
	slug := "acme"
	ownerUID := "u1"
	mmUser := "mmuser12345678901234567890"
	mmUser2 := "mmusr212345678901234567890"
	mmChan := "mmchan12345678901234567890"
	cs := "mattermost-general"
	st := "active"
	store.users["u1"] = &platformstate.PlatformUserRecord{
		UID:              "u1",
		Slug:             &slug,
		MattermostUserID: &mmUser,
		Gateway:          &platformstate.IsolatedGatewayMirror{GatewayID: "gw-1"},
	}
	store.workspaces["acme"] = &platformstate.WorkspaceRecord{Slug: "acme", OwnerUID: "u1"}
	store.gateways["gw-1"] = &platformstate.GatewayRoot{
		GatewayID:     "gw-1",
		BuilderSlug:   &slug,
		OwnerUID:      &ownerUID,
		BuilderAccess: map[string]any{"controlIdentity": "per-user"},
		GatewayClass:  "isolated",
	}
	store.assignments["gw-1:u1"] = platformstate.GatewayAssignment{GatewayID: "gw-1", UID: "u1", State: "serving"}
	store.members["u2"] = []platformstate.WorkspaceMember{{
		WorkspaceSlug:       "acme",
		UID:                 "u2",
		Role:                "member",
		MattermostUserID:    &mmUser2,
		MattermostChannelID: &mmChan,
		CanonicalSource:     &cs,
		CanonicalState:      &st,
	}}

	native := NewWorkspaceNativeAccessHandler(WorkspaceNativeAccessDeps{
		Store:         store,
		ReadSizingKey: func(context.Context, string) (string, error) { return "builder-standard", nil },
		VerifyToken:   testVerifier(map[string]middleware.AuthUser{"tok-u1": {UID: "u1"}}),
		ResolveToolConversation: func(_ context.Context, claim ToolConversationClaim) (map[string]any, error) {
			return map[string]any{"ok": true, "channelId": claim.ChannelID, "gatewayId": claim.GatewayID}, nil
		},
	})

	clusterMux := http.NewServeMux()
	MountClusterRoutes(clusterMux, ClusterMountConfig{
		AdminHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			server.WriteJSON(w, http.StatusOK, map[string]any{"adminPath": r.URL.Path})
		}),
		ExtraRoutes: []ExtraRouteMount{{
			Prefix:  "/internal/openclaw-control",
			Handler: native,
		}},
	})

	wsReq := httptest.NewRequest(http.MethodPost, "/internal/openclaw-control/workspace-access", strings.NewReader(`{"gatewayId":"gw-1","targetUid":"u2"}`))
	wsReq.Header.Set("Authorization", "Bearer tok-u1")
	wsReq = wsReq.WithContext(middleware.WithBoundTenant(wsReq.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-1"}))
	wsRec := httptest.NewRecorder()
	clusterMux.ServeHTTP(wsRec, wsReq)
	if wsRec.Code != http.StatusOK || !strings.Contains(wsRec.Body.String(), `"targetUid":"u2"`) {
		t.Fatalf("workspace-access failed: %d %s", wsRec.Code, wsRec.Body.String())
	}

	toolReq := httptest.NewRequest(http.MethodPost, "/internal/openclaw-control/tool-conversation", strings.NewReader(`{"gatewayId":"gw-1","uid":"u1","channelId":"`+mmChan+`","purpose":"control"}`))
	toolReq = toolReq.WithContext(middleware.WithBoundTenant(toolReq.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw-1"}))
	toolRec := httptest.NewRecorder()
	clusterMux.ServeHTTP(toolRec, toolReq)
	if toolRec.Code != http.StatusOK || !strings.Contains(toolRec.Body.String(), `"ok":true`) {
		t.Fatalf("tool-conversation failed: %d %s", toolRec.Code, toolRec.Body.String())
	}

	admReq := httptest.NewRequest(http.MethodGet, "/api/admin/health", nil)
	admRec := httptest.NewRecorder()
	clusterMux.ServeHTTP(admRec, admReq)
	if admRec.Code != http.StatusOK || !strings.Contains(admRec.Body.String(), `"/health"`) {
		t.Fatalf("mounted admin route failed: %d %s", admRec.Code, admRec.Body.String())
	}
}

func TestGatewayConfigStatusRequiresServingGateway(t *testing.T) {
	reg := controlTestRegistry("gw", 0)
	cfg := reg.Heartbeat["configStatus"].(map[string]any)
	cfg["state"] = "error"
	cfg["lastErrorCode"] = "SYNC_FAILED"
	if got := gatewayConfigStatus(&reg, "gw"); len(got) != 2 || got["lastErrorCode"] != "SYNC_FAILED" {
		t.Fatalf("unexpected public fields: %v", got)
	}
	if gatewayConfigStatus(&reg, "other") != nil {
		t.Fatal("mismatched gateway")
	}
	reg.Lifecycle = "retired"
	if gatewayConfigStatus(&reg, "gw") != nil {
		t.Fatal("non-serving gateway")
	}
	reg.Lifecycle = "serving"
	cfg["state"] = "unknown"
	if gatewayConfigStatus(&reg, "gw") != nil {
		t.Fatal("unrecognized state")
	}
}

func TestAdminCORSPreflightAndRateLimitHeaders(t *testing.T) {
	store := newFakePublicStore()
	t.Setenv("DEPLOYMENT_TARGET_ID", "test-target")

	mux := http.NewServeMux()
	MountClusterRoutes(mux, ClusterMountConfig{
		AdminHandler: NewAdminHandler(AdminDeps{
			Store:       store,
			VerifyToken: testVerifier(map[string]middleware.AuthUser{"adm": {UID: "admin-1", IsAdmin: true}}),
			Limiter:     middleware.NewRateLimiter(2, time.Minute, nil, nil),
		}),
	})
	h := server.Wrap(mux, server.Options{
		AllowedOrigins: []string{"https://app.example.com"},
	})

	const origin = "https://app.example.com"
	call := func(method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/admin/platform-config", nil)
		req.Header.Set("Origin", origin)
		if method != http.MethodOptions {
			req.Header.Set("Authorization", "Bearer adm")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for i := 0; i < 3; i++ {
		opt := call(http.MethodOptions)
		if opt.Code != http.StatusNoContent ||
			opt.Header().Get("Access-Control-Allow-Origin") != origin ||
			opt.Header().Get("Access-Control-Max-Age") != "3600" {
			t.Fatalf("preflight %d failed: code=%d headers=%+v", i+1, opt.Code, opt.Header())
		}
	}

	for i := 0; i < 2; i++ {
		ok := call(http.MethodGet)
		if ok.Code != http.StatusOK {
			t.Fatalf("GET %d = %d, want 200 (preflights should not consume rate limit)", i+1, ok.Code)
		}
	}

	limited := call(http.MethodGet)
	if limited.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd GET = %d, want 429", limited.Code)
	}
	if limited.Header().Get("Access-Control-Allow-Origin") != origin ||
		limited.Header().Get("Access-Control-Allow-Credentials") != "true" ||
		limited.Header().Get("Vary") != "Origin" {
		t.Fatalf("429 response missing CORS headers: %+v", limited.Header())
	}

	afterLimitOpt := call(http.MethodOptions)
	if afterLimitOpt.Code != http.StatusNoContent ||
		afterLimitOpt.Header().Get("Access-Control-Allow-Origin") != origin ||
		afterLimitOpt.Header().Get("Access-Control-Max-Age") != "3600" {
		t.Fatalf("preflight after 429 failed: code=%d headers=%+v", afterLimitOpt.Code, afterLimitOpt.Header())
	}
}
