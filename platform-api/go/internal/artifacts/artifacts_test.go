package artifacts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type memBlobStore struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func newMemBlobStore() *memBlobStore {
	return &memBlobStore{objs: make(map[string][]byte)}
}

func (m *memBlobStore) Save(_ context.Context, key string, data []byte, _ string, ifGen string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ifGen == "0" {
		if _, exists := m.objs[key]; exists {
			return fleetbroker.ErrBlobPreconditionFailed
		}
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	m.objs[key] = cp
	return nil
}

func (m *memBlobStore) Download(_ context.Context, key string) (*fleetbroker.BlobObject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return nil, fleetbroker.ErrBlobNotFound
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return &fleetbroker.BlobObject{Bytes: cp, Revision: "1"}, nil
}

func (m *memBlobStore) Move(context.Context, string, string) error { return nil }
func (m *memBlobStore) Delete(_ context.Context, key, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}
func (m *memBlobStore) DeletePrefix(context.Context, string) error           { return nil }
func (m *memBlobStore) ListPrefix(context.Context, string) ([]string, error) { return nil, nil }
func (m *memBlobStore) Metadata(context.Context, string) (*fleetbroker.BlobMetadata, error) {
	return nil, nil
}
func (m *memBlobStore) SignedURL(context.Context, fleetbroker.BlobSignedURLInput, time.Time) (*fleetbroker.BlobSignedURL, error) {
	return nil, nil
}

type mockAccess struct {
	deny bool
}

func (a *mockAccess) AuthorizeRequest(_ context.Context, _ string, raw map[string]any) (ArtifactRequest, ArtifactOwnership, error) {
	if a.deny {
		return ArtifactRequest{}, ArtifactOwnership{}, &AccessDeniedError{Message: "denied"}
	}
	req, err := ParseArtifactRequestMap(raw)
	if err != nil {
		return ArtifactRequest{}, ArtifactOwnership{}, err
	}
	return req, ArtifactOwnership{WorkspaceSlug: "acme", WorkspaceOwnerUID: "owner-1"}, nil
}

func (a *mockAccess) AssertChannelMember(context.Context, string, string) error {
	if a.deny {
		return &AccessDeniedError{Message: "denied"}
	}
	return nil
}

type mockSource struct {
	data []byte
}

func (s *mockSource) Open(context.Context, string) (ArtifactSourceStream, error) {
	return ArtifactSourceStream{
		Body:       io.NopCloser(bytes.NewReader(s.data)),
		ByteLength: int64(len(s.data)),
		MediaType:  "application/pdf",
	}, nil
}

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestArtifactPublicAndWorkerLifecycle(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	store := NewMemoryArtifactJobStore()
	reg := NewRegistry(store, RegistryOptions{
		Now: func() time.Time { return now },
	})
	blobs := &FleetBlobArtifactStore{Store: newMemBlobStore()}
	pdfBytes := []byte("%PDF-1.4\nhello")
	access := &mockAccess{}
	src := &mockSource{data: pdfBytes}

	mmUserID := strings.Repeat("a", 26)
	verifier := func(_ context.Context, tok string) (middleware.AuthUser, error) {
		if tok != "user-tok" {
			return middleware.AuthUser{}, http.ErrNoCookie
		}
		return middleware.AuthUser{UID: "u-1"}, nil
	}
	pubHandler := NewPublicHandler(PublicDeps{
		Registry:     reg,
		Blobs:        blobs,
		Access:       access,
		VerifyToken:  verifier,
		LoadMMUserID: func(context.Context, string) (string, error) { return mmUserID, nil },
	})
	workerHandler := NewWorkerHandler(WorkerDeps{
		Registry: reg,
		Blobs:    blobs,
		Source:   src,
	})

	fileID := strings.Repeat("b", 26)
	chanID := strings.Repeat("c", 26)
	postID := strings.Repeat("d", 26)
	rootID := strings.Repeat("e", 26)

	reqBody, _ := json.Marshal(map[string]any{
		"mattermostFileId": fileID,
		"channelId":        chanID,
		"sourcePostId":     postID,
		"runRootPostId":    rootID,
		"filename":         "doc.pdf",
		"mediaType":        "application/pdf",
		"byteLength":       len(pdfBytes),
	})
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer user-tok")
	rec := httptest.NewRecorder()
	pubHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("enqueue status=%d body=%s", rec.Code, rec.Body.String())
	}
	var enqueued map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &enqueued)
	artifactID, _ := enqueued["artifactId"].(string)
	if len(artifactID) != 64 {
		t.Fatalf("expected 64-char artifactId, got %q", artifactID)
	}

	unauthClaim := httptest.NewRequest(http.MethodPost, "/claim", strings.NewReader(`{"workerId":"worker-1"}`))
	unauthRec := httptest.NewRecorder()
	workerHandler.ServeHTTP(unauthRec, unauthClaim)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without worker tenant, got %d", unauthRec.Code)
	}

	withWorker := func(r *http.Request) *http.Request {
		return r.WithContext(middleware.WithBoundTenant(r.Context(), middleware.BoundTenant{
			Kind:  "platform",
			Actor: "artifact-worker",
		}))
	}

	claimReq := withWorker(httptest.NewRequest(http.MethodPost, "/claim", strings.NewReader(`{"workerId":"worker-1"}`)))
	claimRec := httptest.NewRecorder()
	workerHandler.ServeHTTP(claimRec, claimReq)
	if claimRec.Code != http.StatusOK {
		t.Fatalf("claim status=%d body=%s", claimRec.Code, claimRec.Body.String())
	}
	var claimed ArtifactClaim
	_ = json.Unmarshal(claimRec.Body.Bytes(), &claimed)
	if claimed.Job.Attempt != 1 || claimed.LeaseToken == "" {
		t.Fatalf("unexpected claim: %+v", claimed)
	}

	leaseReq := withWorker(httptest.NewRequest(http.MethodPost, "/"+artifactID+"/lease", nil))
	leaseReq.Header.Set("X-Artifact-Worker-Id", "worker-1")
	leaseReq.Header.Set("X-Artifact-Lease", claimed.LeaseToken)
	leaseRec := httptest.NewRecorder()
	workerHandler.ServeHTTP(leaseRec, leaseReq)
	if leaseRec.Code != http.StatusOK {
		t.Fatalf("lease renew status=%d body=%s", leaseRec.Code, leaseRec.Body.String())
	}

	srcReq := withWorker(httptest.NewRequest(http.MethodGet, "/"+artifactID+"/source", nil))
	srcReq.Header.Set("X-Artifact-Worker-Id", "worker-1")
	srcReq.Header.Set("X-Artifact-Lease", claimed.LeaseToken)
	srcRec := httptest.NewRecorder()
	workerHandler.ServeHTTP(srcRec, srcReq)
	if srcRec.Code != http.StatusOK || !bytes.Equal(srcRec.Body.Bytes(), pdfBytes) {
		t.Fatalf("source fetch failed status=%d", srcRec.Code)
	}

	verifyBody, _ := json.Marshal(map[string]any{"sha256": shaHex(pdfBytes), "byteLength": len(pdfBytes)})
	verifyReq := withWorker(httptest.NewRequest(http.MethodPost, "/"+artifactID+"/source/verify", bytes.NewReader(verifyBody)))
	verifyReq.Header.Set("X-Artifact-Worker-Id", "worker-1")
	verifyReq.Header.Set("X-Artifact-Lease", claimed.LeaseToken)
	verifyRec := httptest.NewRecorder()
	workerHandler.ServeHTTP(verifyRec, verifyReq)
	if verifyRec.Code != http.StatusOK {
		t.Fatalf("source verify status=%d body=%s", verifyRec.Code, verifyRec.Body.String())
	}

	mdBytes := []byte("# Hello\nWorld")
	mdReq := withWorker(httptest.NewRequest(http.MethodPut, "/"+artifactID+"/outputs/markdown", bytes.NewReader(mdBytes)))
	mdReq.Header.Set("X-Artifact-Worker-Id", "worker-1")
	mdReq.Header.Set("X-Artifact-Lease", claimed.LeaseToken)
	mdReq.Header.Set("X-Content-Sha256", shaHex(mdBytes))
	mdRec := httptest.NewRecorder()
	workerHandler.ServeHTTP(mdRec, mdReq)
	if mdRec.Code != http.StatusCreated {
		t.Fatalf("markdown put status=%d body=%s", mdRec.Code, mdRec.Body.String())
	}

	webpBytes := []byte("RIFF\x10\x00\x00\x00WEBPVP8 ")
	pageReq := withWorker(httptest.NewRequest(http.MethodPut, "/"+artifactID+"/outputs/pages/1", bytes.NewReader(webpBytes)))
	pageReq.Header.Set("X-Artifact-Worker-Id", "worker-1")
	pageReq.Header.Set("X-Artifact-Lease", claimed.LeaseToken)
	pageReq.Header.Set("X-Content-Sha256", shaHex(webpBytes))
	pageRec := httptest.NewRecorder()
	workerHandler.ServeHTTP(pageRec, pageReq)
	if pageRec.Code != http.StatusCreated {
		t.Fatalf("page put status=%d body=%s", pageRec.Code, pageRec.Body.String())
	}

	compBody := `{"outcome":"ready","pageCount":1,"converter":{"name":"pdf2md","version":"1.0.0"}}`
	compReq := withWorker(httptest.NewRequest(http.MethodPost, "/"+artifactID+"/complete", strings.NewReader(compBody)))
	compReq.Header.Set("X-Artifact-Worker-Id", "worker-1")
	compReq.Header.Set("X-Artifact-Lease", claimed.LeaseToken)
	compRec := httptest.NewRecorder()
	workerHandler.ServeHTTP(compRec, compReq)
	if compRec.Code != http.StatusOK {
		t.Fatalf("complete status=%d body=%s", compRec.Code, compRec.Body.String())
	}

	getMD := httptest.NewRequest(http.MethodGet, "/"+artifactID+"/markdown", nil)
	getMD.Header.Set("Authorization", "Bearer user-tok")
	getMDRec := httptest.NewRecorder()
	pubHandler.ServeHTTP(getMDRec, getMD)
	if getMDRec.Code != http.StatusOK || !bytes.Equal(getMDRec.Body.Bytes(), mdBytes) {
		t.Fatalf("get markdown status=%d body=%q", getMDRec.Code, getMDRec.Body.String())
	}

	getPage := httptest.NewRequest(http.MethodGet, "/"+artifactID+"/pages/1", nil)
	getPage.Header.Set("Authorization", "Bearer user-tok")
	getPageRec := httptest.NewRecorder()
	pubHandler.ServeHTTP(getPageRec, getPage)
	if getPageRec.Code != http.StatusOK || !bytes.Equal(getPageRec.Body.Bytes(), webpBytes) {
		t.Fatalf("get page status=%d", getPageRec.Code)
	}
}

func TestArtifactWorkerFailAndExpiredAttemptsExhausted(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	store := NewMemoryArtifactJobStore()
	reg := NewRegistry(store, RegistryOptions{
		Now:         func() time.Time { return now },
		MaxAttempts: 1,
		LeaseTTL:    time.Minute,
	})
	req := ArtifactRequest{
		MattermostFileID: strings.Repeat("b", 26),
		ChannelID:        strings.Repeat("c", 26),
		SourcePostID:     strings.Repeat("d", 26),
		RunRootPostID:    strings.Repeat("e", 26),
		Filename:         "doc.pdf",
		MediaType:        "application/pdf",
		ByteLength:       100,
	}
	job, err := reg.Enqueue(context.Background(), req, ArtifactOwnership{
		OwnerUID:          "u-1",
		WorkspaceSlug:     "acme",
		WorkspaceOwnerUID: "u-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := reg.ClaimNext(context.Background(), "worker-1")
	if err != nil || claim == nil {
		t.Fatalf("claim failed: %v", err)
	}
	now = now.Add(2 * time.Minute)
	nextClaim, err := reg.ClaimNext(context.Background(), "worker-2")
	if err != nil {
		t.Fatal(err)
	}
	if nextClaim != nil {
		t.Fatalf("expected nil claim after max attempts exhausted")
	}
	updated, _ := reg.Get(context.Background(), job.ArtifactID)
	if updated == nil || updated.Status != "failed" || updated.Failure == nil || updated.Failure.Code != "attempts_exhausted" {
		t.Fatalf("expected attempts_exhausted failure, got %+v", updated)
	}
}
