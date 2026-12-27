package fleetbroker

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type memBlobStore struct {
	mu   sync.Mutex
	data map[string][]byte
	meta map[string]BlobMetadata
}

func newMemBlobStore() *memBlobStore {
	return &memBlobStore{
		data: make(map[string][]byte),
		meta: make(map[string]BlobMetadata),
	}
}

func (m *memBlobStore) Save(_ context.Context, key string, b []byte, _ string, ifGen string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ifGen == "0" {
		if _, exists := m.data[key]; exists {
			return ErrBlobPreconditionFailed
		}
	}
	m.data[key] = append([]byte(nil), b...)
	m.meta[key] = BlobMetadata{Size: string(rune('0' + len(b))), Generation: "1001"}
	return nil
}

func (m *memBlobStore) Download(_ context.Context, key string) (*BlobObject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[key]
	if !ok {
		return nil, nil
	}
	return &BlobObject{Bytes: append([]byte(nil), b...), Revision: "1001"}, nil
}

func (m *memBlobStore) Move(_ context.Context, from, to string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[to] = m.data[from]
	delete(m.data, from)
	return nil
}

func (m *memBlobStore) Delete(_ context.Context, key, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

func (m *memBlobStore) DeletePrefix(_ context.Context, prefix string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.data {
		if strings.HasPrefix(k, prefix) {
			delete(m.data, k)
		}
	}
	return nil
}

func (m *memBlobStore) ListPrefix(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.data {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

func (m *memBlobStore) Metadata(_ context.Context, key string) (*BlobMetadata, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[key]
	if !ok {
		return nil, ErrBlobNotFound
	}
	return &BlobMetadata{Size: formatInt(len(b)), Generation: "1001"}, nil
}

func formatInt(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

func (m *memBlobStore) SignedURL(_ context.Context, in BlobSignedURLInput, exp time.Time) (*BlobSignedURL, error) {
	method := "GET"
	if in.Action == "write" {
		method = "PUT"
	}
	return &BlobSignedURL{
		URL:       "https://storage.googleapis.com/test-bucket/" + in.GCSPath + "?X-Goog-Signature=stub",
		Method:    method,
		GCSPath:   in.GCSPath,
		ExpiresAt: exp.UTC().Format(time.RFC3339),
		Storage:   "gcs",
	}, nil
}

type mockFleetStore struct {
	bundle      map[string]any
	users       map[string]*platformstate.PlatformUserRecord
	slugs       map[string]*platformstate.PlatformUserRecord
	roots       map[string]*platformstate.GatewayRoot
	assignments map[string][]platformstate.GatewayAssignment
	fleet       map[string]*platformstate.FleetRegistryRecord
	projects    map[string][]platformstate.WorkspaceProject
	secrets     map[string]platformstate.UserSecret
	transfers   []platformstate.ScheduleTransfer
}

func (s *mockFleetStore) GetUser(_ context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return s.users[uid], nil
}

func (s *mockFleetStore) GetManyUsers(_ context.Context, uids []string) (map[string]platformstate.PlatformUserRecord, error) {
	out := map[string]platformstate.PlatformUserRecord{}
	for _, id := range uids {
		if u := s.users[id]; u != nil {
			out[id] = *u
		}
	}
	return out, nil
}

func (s *mockFleetStore) FindUserBySlug(_ context.Context, slug string) (*platformstate.PlatformUserRecord, error) {
	return s.slugs[slug], nil
}

func (s *mockFleetStore) ListUsersByGateway(_ context.Context, gwID string) ([]platformstate.PlatformUserRecord, error) {
	var out []platformstate.PlatformUserRecord
	for _, u := range s.users {
		if u.Gateway != nil && u.Gateway.GatewayID == gwID {
			out = append(out, *u)
		}
	}
	return out, nil
}

func (s *mockFleetStore) PatchUser(_ context.Context, uid string, patch map[string]any, _ *platformstate.UserFence) error {
	if u := s.users[uid]; u != nil {
		if cp := asObject(asObject(patch["home"])["homeCheckpoint"]); cp != nil {
			u.Home.HomeCheckpoint = cp
		}
		if cp, ok := patch["workspaceCheckpoint"].(map[string]any); ok {
			u.WorkspaceCheckpoint = cp
		}
		if cp, ok := patch["scheduleCheckpoint"].(map[string]any); ok {
			u.ScheduleCheckpoint = cp
		}
		if st, ok := asObject(patch["provisioning"])["status"].(string); ok {
			u.Provisioning.Status = st
		}
	}
	return nil
}

func (s *mockFleetStore) GetUserAccount(_ context.Context, uid string) (*platformstate.UserAccountRecord, error) {
	return &platformstate.UserAccountRecord{UID: uid, Name: "Alice", Email: "alice@example.com"}, nil
}

func (s *mockFleetStore) GetManyUserAccounts(_ context.Context, _ []string) (map[string]platformstate.UserAccountRecord, error) {
	return nil, nil
}

func (s *mockFleetStore) GetUserSecret(_ context.Context, uid, sid string) (*platformstate.UserSecret, error) {
	sec, ok := s.secrets[uid+":"+sid]
	if !ok {
		return nil, nil
	}
	return &sec, nil
}

func (s *mockFleetStore) PutUserSecret(_ context.Context, uid string, sec platformstate.UserSecret) error {
	s.secrets[uid+":"+sec.SecretID] = sec
	return nil
}

func (s *mockFleetStore) GetGatewayRoot(_ context.Context, gwID string) (*platformstate.GatewayRoot, error) {
	return s.roots[gwID], nil
}

func (s *mockFleetStore) PatchGatewayRoot(_ context.Context, gwID string, patch map[string]any, _ *platformstate.GatewayRootFence) error {
	if r := s.roots[gwID]; r != nil {
		if flush, ok := patch["lastPreStopFlush"].(recoveryObject); ok {
			r.LastPreStopFlush = flush
		}
		if ew, ok := patch["ephemeralWriter"].(map[string]any); ok {
			r.EphemeralWriter = ew
		}
	}
	return nil
}

func (s *mockFleetStore) ListAssignments(_ context.Context, gwID string) ([]platformstate.GatewayAssignment, error) {
	return s.assignments[gwID], nil
}

func (s *mockFleetStore) GetAssignment(_ context.Context, gwID, uid string) (*platformstate.GatewayAssignment, error) {
	for _, a := range s.assignments[gwID] {
		if a.UID == uid {
			return &a, nil
		}
	}
	return nil, nil
}

func (s *mockFleetStore) FindAssignmentBySlug(_ context.Context, gwID, slug string) (*platformstate.GatewayAssignment, error) {
	for _, a := range s.assignments[gwID] {
		if a.Slug == slug {
			return &a, nil
		}
	}
	return nil, nil
}

func (s *mockFleetStore) GetFleetRegistry(_ context.Context, gwID string) (*platformstate.FleetRegistryRecord, error) {
	return s.fleet[gwID], nil
}

func (s *mockFleetStore) ListUnrestoredScheduleTransfers(context.Context) ([]platformstate.ScheduleTransfer, error) {
	return s.transfers, nil
}

func (s *mockFleetStore) ListUnrestoredScheduleTransfersForUID(_ context.Context, uid string) ([]platformstate.ScheduleTransfer, error) {
	var out []platformstate.ScheduleTransfer
	for _, t := range s.transfers {
		if t.UID == uid {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *mockFleetStore) PatchFleetRegistry(_ context.Context, gwID string, patch map[string]any, _ string) error {
	if fr := s.fleet[gwID]; fr != nil {
		if heartbeat := asObject(patch["heartbeat"]); heartbeat != nil {
			fr.Heartbeat = heartbeat
		}
		if cp := asObject(patch["vmHome"]); cp != nil {
			fr.VMHome = cp
		}
		if v, ok := patch["openclawHealthyBuild"]; ok {
			fr.OpenClawHealthyBuild = v
		}
		if v, ok := patch["vmImages"].(map[string]any); ok {
			fr.VMImages = v
		}
		if v, ok := patch["vmDisk"].(map[string]any); ok {
			fr.VMDisk = v
		}
		if v, ok := patch["vmPreemption"].(map[string]any); ok {
			fr.VMPreemption = v
		}
		if v, ok := patch["vmBootRecovery"].(map[string]any); ok {
			fr.VMBootRecovery = v
		}
		if hb, ok := patch["heartbeat"].(map[string]any); ok {
			fr.Heartbeat = hb
		}
		if ve, ok := patch["vmEgress"].(map[string]any); ok {
			fr.VMEgress = ve
		}
	}
	return nil
}

func (s *mockFleetStore) GetWorkspace(_ context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return &platformstate.WorkspaceRecord{Slug: slug, OwnerUID: "u1"}, nil
}

func (s *mockFleetStore) PutWorkspace(_ context.Context, _ map[string]any) error { return nil }

func (s *mockFleetStore) GetWorkspaceProject(_ context.Context, ws, ps string) (*platformstate.WorkspaceProject, error) {
	for _, p := range s.projects[ws] {
		if p.ProjectSlug == ps {
			return &p, nil
		}
	}
	return nil, nil
}

func (s *mockFleetStore) ListWorkspaceProjects(_ context.Context, ws string) ([]platformstate.WorkspaceProject, error) {
	return s.projects[ws], nil
}

func (s *mockFleetStore) PatchWorkspaceProject(_ context.Context, _, _ string, _ map[string]any, _ string) error {
	return nil
}

func (s *mockFleetStore) GetWorkspaceChannel(_ context.Context, _ platformstate.WorkspaceChannelScope, _ string) (*platformstate.WorkspaceChannel, error) {
	return nil, nil
}

func (s *mockFleetStore) PutWorkspaceChannel(_ context.Context, _ platformstate.WorkspaceChannelScope, _ map[string]any) error {
	return nil
}

func (s *mockFleetStore) ListOperationsForUID(_ context.Context, _, _ string, _ []string) ([]platformstate.OperationRecord, error) {
	return nil, nil
}

func (s *mockFleetStore) GetOperation(_ context.Context, _ string) (*platformstate.OperationRecord, error) {
	return nil, nil
}

func (s *mockFleetStore) WatchAggregate(_ context.Context, _ string) (*platformstate.WatchSubscription, error) {
	return nil, nil
}

func (s *mockFleetStore) ReadSizingProfile(_ context.Context, _ string) (map[string]any, error) {
	return nil, nil
}

func TestGCSV4SignedURLGenerationWithRSAPEMAndS3Signer(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der := x509.MarshalPKCS1PrivateKey(priv)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der})

	fixedNow := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	gcs, err := NewGCSBlobStore(GCSClientOptions{
		Bucket:         "octogee-blobs",
		ServiceAccount: "signer@example.iam.gserviceaccount.com",
		PrivateKeyPEM:  string(pemBytes),
		Now:            func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	cl := int64(42)
	signed, err := gcs.SignedURL(context.Background(), BlobSignedURLInput{
		Action:            "write",
		GCSPath:           "customers/alice/workspace/file.png",
		ContentType:       "image/png",
		ContentMD5:        "1B2M2Y8AsgTpgAmY7PhCfg==",
		ContentLength:     &cl,
		IfGenerationMatch: "0",
	}, fixedNow.Add(5*time.Minute))
	if err != nil {
		t.Fatalf("SignedURL failed: %v", err)
	}
	u, err := url.Parse(signed.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("X-Goog-Algorithm") != "GOOG4-RSA-SHA256" || q.Get("X-Goog-Expires") != "300" {
		t.Fatalf("unexpected GCS V4 query params: %v", q)
	}
	sigHex := q.Get("X-Goog-Signature")
	sigBytes, err := hex.DecodeString(sigHex)
	if err != nil || len(sigBytes) != 256 {
		t.Fatalf("expected 256-byte RSA signature hex, got len=%d err=%v", len(sigBytes), err)
	}

	iamSigned := false
	gcsIAM, err := NewGCSBlobStore(GCSClientOptions{
		Bucket:         "octogee-blobs",
		ServiceAccount: "signer@example.iam.gserviceaccount.com",
		TokenProvider:  func(context.Context) (string, error) { return "access-tok", nil },
		Now:            func() time.Time { return fixedNow },
		HTTPClient: &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, ":signBlob") {
					iamSigned = true
					var reqBody struct {
						Payload string `json:"payload"`
					}
					raw, _ := io.ReadAll(r.Body)
					_ = json.Unmarshal(raw, &reqBody)
					_ = sha256.Sum256([]byte("test"))
					digest := sha256.Sum256([]byte(reqBody.Payload))
					_ = rsa.VerifyPKCS1v15
					_ = crypto.SHA256
					_ = digest
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"signedBlob":"AQIDBA=="}`)),
					}, nil
				}
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resIAM, err := gcsIAM.SignedURL(context.Background(), BlobSignedURLInput{
		Action:  "read",
		GCSPath: "customers/alice/workspace/readme.md",
	}, fixedNow.Add(2*time.Minute))
	if err != nil || !iamSigned || !strings.Contains(resIAM.URL, "X-Goog-Signature=01020304") {
		t.Fatalf("IAM signBlob fallback failed: iamSigned=%v res=%+v err=%v", iamSigned, resIAM, err)
	}

	s3, err := NewS3BlobStore(S3BlobStoreOptions{
		Endpoint:        "http://minio:9000",
		Bucket:          "platform-blobs",
		WorkspaceBucket: "workspace-blobs",
		Region:          "us-east-1",
		AccessKeyID:     "minioadmin",
		SecretAccessKey: "miniosecret",
		Now:             func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	s3URL, err := s3.SignedURL(context.Background(), BlobSignedURLInput{
		Action:  "read",
		GCSPath: "customers/alice/workspace/notes.md",
	}, fixedNow.Add(5*time.Minute))
	if err != nil || !strings.Contains(s3URL.URL, "/workspace-blobs/customers/alice/workspace/notes.md") || !strings.Contains(s3URL.URL, "X-Amz-Signature=") {
		t.Fatalf("unexpected S3 signed URL: %+v err=%v", s3URL, err)
	}
}

func TestFleetBrokerRoutesEndToEnd(t *testing.T) {
	slug := "alice"
	owner := "u1"
	store := &mockFleetStore{
		users: map[string]*platformstate.PlatformUserRecord{
			"u1": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}},
		},
		slugs: map[string]*platformstate.PlatformUserRecord{
			"alice": {UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}},
		},
		roots: map[string]*platformstate.GatewayRoot{
			"gw1": {GatewayID: "gw1", DesiredStatus: "running", GatewayClass: "isolated", OwnerUID: &owner, BuilderSlug: &slug, Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: owner}},
		},
		assignments: map[string][]platformstate.GatewayAssignment{
			"gw1": {{GatewayID: "gw1", UID: "u1", Slug: "alice", State: "serving", Epoch: 2}},
		},
		fleet: map[string]*platformstate.FleetRegistryRecord{
			"gw1": {GatewayID: "gw1", Lifecycle: "serving", Heartbeat: map[string]any{}, Revision: "r1"},
		},
		projects: map[string][]platformstate.WorkspaceProject{
			"alice": {{WorkspaceSlug: "alice", ProjectSlug: "app1", OwnerUID: "u1"}},
		},
		secrets: map[string]platformstate.UserSecret{},
	}

	blobs := newMemBlobStore()
	fixedTime := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	h := NewHandler(FleetDeps{
		Store:               store,
		Blobs:               blobs,
		ProvisioningService: &ProvisioningService{},
		Namespace:           "octogee",
		Now:                 func() time.Time { return fixedTime },
	})

	callRoute := func(path, payload string, bound middleware.BoundTenant) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(middleware.WithBoundTenant(req.Context(), bound))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	gwBound := middleware.BoundTenant{
		Kind:      "gateway",
		GatewayID: "gw1",
		OwnerUID:  "u1",
		PodName:   "octogee-gateway-gw1-0",
		PodUID:    "12345",
	}

	rec := callRoute("/assigned-users", `{"gatewayId":"gw1"}`, gwBound)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"alice"`) {
		t.Fatalf("assigned-users failed: %d %s", rec.Code, rec.Body.String())
	}

	recRoster := callRoute("/assignment-roster", `{"gatewayId":"gw1","revisionId":"gw1"}`, gwBound)
	if recRoster.Code != http.StatusOK || !strings.Contains(recRoster.Body.String(), `"epoch":2`) {
		t.Fatalf("assignment-roster failed: %d %s", recRoster.Code, recRoster.Body.String())
	}

	recSnap := callRoute("/user-snapshot", `{"uid":"u1"}`, gwBound)
	if recSnap.Code != http.StatusOK || !strings.Contains(recSnap.Body.String(), `"app1"`) {
		t.Fatalf("user-snapshot failed: %d %s", recSnap.Code, recSnap.Body.String())
	}

	recNpm := callRoute("/npm-registry-credentials", `{"uid":"u1"}`, gwBound)
	if recNpm.Code != http.StatusOK {
		t.Fatalf("npm-registry-credentials failed: %d %s", recNpm.Code, recNpm.Body.String())
	}
	var creds NpmCacheRegistryCredentials
	_ = json.Unmarshal(recNpm.Body.Bytes(), &creds)
	recAuthNpm := callRoute("/npm-cache-authorize", `{"token":"`+creds.Token+`"}`, middleware.BoundTenant{Kind: "platform", Actor: "npm-cache-proxy"})
	if recAuthNpm.Code != http.StatusOK || !strings.Contains(recAuthNpm.Body.String(), `"audience":"octogee-npm-cache-proxy"`) {
		t.Fatalf("npm-cache-authorize failed: %d %s", recAuthNpm.Code, recAuthNpm.Body.String())
	}

	recBlob := callRoute("/blob/upload-url", `{"slug":"alice","path":"workspace/pic.png","mimeType":"image/png","size":3}`, gwBound)
	if recBlob.Code != http.StatusOK || !strings.Contains(recBlob.Body.String(), `"method":"PUT"`) {
		t.Fatalf("blob upload-url failed: %d %s", recBlob.Code, recBlob.Body.String())
	}

	cpBytes := []byte("tarball-data")
	_ = blobs.Save(context.Background(), "customers/alice/computer-home/checkpoints/20261213T120000Z.tar.gz", cpBytes, "application/gzip", "")
	sha := sha256.Sum256(cpBytes)
	cpReq := `{"requestedAt":null,"slug":"alice","name":"20261213T120000Z.tar.gz","size":12,"sha256":"` + hex.EncodeToString(sha[:]) + `"}`
	rtName := "gce-vm"
	store.fleet["gw1"].Runtime = &rtName
	store.fleet["gw1"].VM = map[string]any{"instanceId": "12345"}
	recCommit := callRoute("/computer-home/commit", cpReq, gwBound)
	store.fleet["gw1"].Runtime = nil
	store.fleet["gw1"].VM = nil
	if recCommit.Code != http.StatusOK {
		t.Fatalf("computer-home/commit failed: %d %s", recCommit.Code, recCommit.Body.String())
	}

	sizeGiB := 8
	store.roots["gw1"].Allocation.EphemeralHomeGiB = &sizeGiB
	recClaim := callRoute("/ephemeral-writer/claim", `{"gatewayId":"gw1"}`, gwBound)
	if recClaim.Code != http.StatusNoContent {
		t.Fatalf("ephemeral-writer/claim failed: %d %s", recClaim.Code, recClaim.Body.String())
	}

	recStatus := callRoute("/system-config-status", `{"revisionId":"gw1","status":{"state":"clean","acceptedCommit":"0123456789abcdef0123456789abcdef01234567"}}`, gwBound)
	if recStatus.Code != http.StatusNoContent {
		t.Fatalf("system-config-status failed: %d %s", recStatus.Code, recStatus.Body.String())
	}

	recGit := callRoute("/git-key", `{"uid":"u1"}`, gwBound)
	if recGit.Code != http.StatusNoContent {
		t.Fatalf("git-key failed: %d body=%s", recGit.Code, recGit.Body.String())
	}

	recProv := callRoute("/provisioned", `{"uid":"u1","first":true}`, gwBound)
	if recProv.Code != http.StatusNoContent {
		t.Fatalf("provisioned failed: %d %s", recProv.Code, recProv.Body.String())
	}
}

func (s *mockFleetStore) Transaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(s)
}

func (s *mockFleetStore) ReadTransaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(s)
}

func (s *mockFleetStore) SnapshotChannels(context.Context, string) ([]platformstate.WorkspaceChannel, error) {
	return nil, nil
}
func (s *mockFleetStore) ProjectAgents(context.Context, string) ([]platformstate.UserSecret, error) {
	return nil, nil
}
func (s *mockFleetStore) SnapshotModels(context.Context, string) (map[string]any, error) {
	return nil, nil
}
func (s *mockFleetStore) ModelDefaults(context.Context) (map[string]any, error) { return nil, nil }

func (s *mockFleetStore) AddAgents(context.Context, string, []string) error { return nil }
func (s *mockFleetStore) SetRuntimeReset(_ context.Context, uid string, marker, _ map[string]any) error {
	s.users[uid].Fences.RuntimeReset = marker
	return nil
}
func (s *mockFleetStore) MirrorIdentity(context.Context, string, string) (bool, string, error) {
	return false, "", nil
}
func (s *mockFleetStore) GetAudit(context.Context, string) (map[string]any, error) { return nil, nil }
func (s *mockFleetStore) ListGatewayOperations(context.Context, string) ([]platformstate.OperationRecord, error) {
	return nil, nil
}

func (s *mockFleetStore) GetVMRuntime(context.Context, string) (map[string]any, error) {
	return s.bundle, nil
}

func TestSupervisorOperationEvents(t *testing.T) {
	s, b := snapshotFixture()
	d := FleetDeps{Store: s}
	postFleet(t, d, b, "/prestop-flush", `{"phase":"unknown"}`, 400)
	const start = `{"gatewayClass":"shared","phase":"started","reason":"prestop"}`
	postFleet(t, d, b, "/prestop-flush", start, 204)
	root := s.roots["gw1"]
	if root.LastPreStopFlush["phase"] != "started" || root.LastPreStopFlush["at"] == nil || root.LastPreStopFlush["podUid"] != nil {
		t.Fatal(root.LastPreStopFlush)
	}
	size := 10
	root.Allocation = &platformstate.IsolatedGatewayAllocation{EphemeralHomeGiB: &size}
	postFleet(t, d, b, "/prestop-flush", start, 409)
	root.EphemeralWriter = recoveryObject{"podName": b.PodName, "podUid": b.PodUID}
	postFleet(t, d, b, "/prestop-flush", `{"gatewayClass":"isolated","phase":"completed","reason":"prestop","result":{"ok":false,"durationMs":5,"steps":[{"name":"flush","durationMs":3,"status":"failed","error":"busy"}]}}`, 204)
	if root.LastPreStopFlush["podUid"] != b.PodUID || asObject(root.LastPreStopFlush["result"])["ok"] != false {
		t.Fatal(root.LastPreStopFlush)
	}
	const event = `{"agentId":"octogee-alice-coach","usage":{"model":"sample","input":1,"output":2,"totalTokens":3,"cacheRead":0,"cacheWrite":0,"costUsd":0.015,"costBreakdown":{"input":0.005,"output":0.01,"cacheRead":0,"cacheWrite":0}}}`
	postFleet(t, d, b, "/usage-event", event, 403)
	s.users["u1"].Agents.AgentIDs = []string{"octogee-alice-coach"}
	postFleet(t, d, b, "/usage-event", event, 503)
	var seen recoveryObject
	d.UsageEventFn = func(_ context.Context, ev recoveryObject) error { seen = ev; return nil }
	postFleet(t, d, b, "/usage-event", strings.Replace(event, "0.015", "-1", 1), 400)
	postFleet(t, d, b, "/usage-event", event, 204)
	if seen["workspaceSlug"] != "alice" || seen["uid"] != "u1" || seen["gatewayId"] != "gw1" || asObject(seen["usage"])["costUsd"] != 0.015 {
		t.Fatal(seen)
	}
}
