package prestopflush

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResponse(status int, body any, headers map[string]string) *http.Response {
	raw, _ := json.Marshal(body)
	h := http.Header{}
	h.Set("content-type", "application/json")
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}
}

type fakeSessionReader struct {
	mu      sync.Mutex
	calls   int
	running int
}

func (f *fakeSessionReader) ReadAgentSessions(_ context.Context, _ string, _ string) ([]AgentSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls <= f.running {
		return []AgentSession{{Key: "k1", SessionID: "s1", Status: "running"}}, nil
	}
	return []AgentSession{{Key: "k1", SessionID: "s1", Status: "idle"}}, nil
}

type fakeAnchorOps struct {
	mu      sync.Mutex
	anchors map[string]runtimerestore.PostgresAnchor
}

func (f *fakeAnchorOps) ReadPostgresAgentAnchor(_ context.Context, file string) (*runtimerestore.PostgresAnchor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.anchors[file]; ok {
		cp := a
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeAnchorOps) WriteAnchorTempFile(_ context.Context, _ string, _ runtimerestore.PostgresAnchor) error {
	return nil
}

func (f *fakeAnchorOps) QueryPostgresStore(_ context.Context, anchor runtimerestore.PostgresAnchor, sql string) ([]map[string]any, error) {
	if strings.Contains(sql, "openclaw_schema_meta") {
		return []map[string]any{{"store_id": anchor.StoreID}}, nil
	}
	if strings.Contains(sql, "schema_meta") {
		return []map[string]any{{"agent_id": "octogee-alice-coach"}}, nil
	}
	return nil, nil
}

func (f *fakeAnchorOps) SQLiteHasJournalTable(_ context.Context, _ string) (bool, error) {
	return true, nil
}

func TestCheckpointDetachedProjectRequiresConfirmedRemoval(t *testing.T) {
	const coach = "octogee-alice-coach"
	const project = "octogee-alice-proj-gone-coach"
	const stateID = "11111111-aaaa-bbbb-cccc-dddddddddddd"
	const coachID = "22222222-aaaa-bbbb-cccc-dddddddddddd"
	const projectID = "33333333-aaaa-bbbb-cccc-dddddddddddd"
	root := t.TempDir()
	ops := &fakeAnchorOps{anchors: map[string]runtimerestore.PostgresAnchor{
		runtimerestore.LocalStateStorePath(root):     {StoreID: stateID, Schema: "state"},
		runtimerestore.AgentStorePath(root, coach):   {StoreID: coachID, Schema: "coach"},
		runtimerestore.AgentStorePath(root, project): {StoreID: projectID, Schema: "proj"},
	}}
	token := filepath.Join(root, "token")
	if err := os.WriteFile(token, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"deleted", "unproven", "missing coach", "identity conflict"} {
		t.Run(scenario, func(t *testing.T) {
			reported := false
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if len(body["configuredAgentIds"].([]any)) != 2 {
					t.Fatal("missing checkpoint roster")
				}
				if r.URL.Path == "/internal/fleet/agent-anchors/report" {
					reported = len(body["anchors"].([]any)) == 2 && body["supportsRemovedProjectAgentIds"] == true
					return jsonResponse(204, nil, nil), nil
				}
				if !reported || r.URL.Path != "/internal/fleet/agent-anchors/read" {
					t.Fatal("read before complete report")
				}
				read := fleetbroker.AgentAnchorsResponse{
					State:                  &fleetbroker.GatewayStateAnchor{StoreID: stateID, Schema: "state"},
					Anchors:                []fleetbroker.AgentAnchor{{AgentID: coach, StoreID: coachID, Schema: "coach"}},
					RemovedProjectAgentIDs: []string{project},
				}
				switch scenario {
				case "unproven":
					read.RemovedProjectAgentIDs = nil
				case "missing coach":
					read.Anchors = nil
					read.RemovedProjectAgentIDs = append(read.RemovedProjectAgentIDs, coach)
				case "identity conflict":
					read.Anchors = append(read.Anchors, fleetbroker.AgentAnchor{AgentID: project, StoreID: coachID, Schema: "proj"})
				}
				return jsonResponse(200, read, nil), nil
			})
			broker := fleetbroker.NewClient("gw", "gw", fleetbroker.ClientOptions{HTTPClient: &http.Client{Transport: transport}, LookupEnv: func(k string) string {
				switch k {
				case "FLEET_BROKER_URL":
					return "http://broker.local"
				case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
					return token
				}
				return ""
			}})
			err := CheckpointUserStoreAnchors(t.Context(), CheckpointUserAnchorsDeps{Slug: "alice", StateDir: root, Ops: ops, Broker: broker,
				Config:      map[string]any{"agents": map[string]any{"entries": map[string]any{coach: map[string]any{}, project: map[string]any{}}}},
				VerifyAgent: func(context.Context, fleetbroker.AgentAnchor) error { return nil },
				VerifyState: func(context.Context, fleetbroker.GatewayStateAnchor) error { return nil },
			})
			if !reported || (err == nil) != (scenario == "deleted") {
				t.Fatalf("checkpoint result %v, reported %t", err, reported)
			}
		})
	}
}

func TestRunGatewayPreStopFlushAttemptsLaterStepsAfterAFailure(t *testing.T) {
	var blobsSynced atomic.Bool
	res := RunGatewayPreStopFlush(context.Background(), GatewayPreStopFlushDeps{
		GatewayID:       "gw-1",
		GatewayClass:    "isolated",
		QuiesceSessions: func(context.Context) error { return nil },
		FlushFiles:      func(context.Context) error { return errors.New("disk full") },
		SyncBlobs: func(context.Context) error {
			blobsSynced.Store(true)
			return nil
		},
		SyncSystemConfig: func(context.Context) (string, error) {
			return strings.Repeat("a", 40), nil
		},
	})
	if res.OK {
		t.Fatal("expected res.OK=false when customer-files failed")
	}
	if !blobsSynced.Load() {
		t.Fatal("blob-sync must still run after customer-files failed")
	}
	var names []string
	for _, step := range res.Steps {
		names = append(names, step.Name)
	}
	if got := strings.Join(names, ","); got != "session-quiesce,customer-files,blob-sync,system-config,runtime-state" {
		t.Fatalf("unexpected steps %s", got)
	}
}

func TestQuiesceUserSessionsPolling(t *testing.T) {
	reader := &fakeSessionReader{running: 2}
	nowVal := int64(1000)
	res, err := QuiesceUserSessions(context.Background(), "alice", QuiesceOptions{
		Timeout:  5 * time.Second,
		StateDir: t.TempDir(),
		Reader:   reader,
		Now:      func() time.Time { return time.UnixMilli(nowVal) },
		Wait: func(_ context.Context, d time.Duration) error {
			nowVal += d.Milliseconds()
			return nil
		},
	})
	if err != nil || !res.Drained || res.RunningCount != 0 {
		t.Fatalf("expected drained after retries, got res=%+v err=%v", res, err)
	}

	stuck := &fakeSessionReader{running: 100}
	nowVal = 1000
	res2, err := QuiesceUserSessions(context.Background(), "alice", QuiesceOptions{
		Timeout:  2 * time.Second,
		StateDir: t.TempDir(),
		Reader:   stuck,
		Now:      func() time.Time { return time.UnixMilli(nowVal) },
		Wait: func(_ context.Context, d time.Duration) error {
			nowVal += d.Milliseconds()
			return nil
		},
	})
	if err != nil || res2.Drained || res2.RunningCount != 1 {
		t.Fatalf("expected timeout nondrained count=1, got res=%+v err=%v", res2, err)
	}
}

func TestBlobSyncAndFullPreStopFlushEndToEnd(t *testing.T) {
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	if err := os.MkdirAll(filepath.Join(openclawDir, "customers", "alice", ".blobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(openclawDir, "customer-keys", "alice"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(openclawDir, "customer-keys", "alice", "id_ed25519.pub"), []byte("ssh-ed25519 AAAA alice\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	claim, _ := json.Marshal(map[string]any{
		"schemaVersion":    1,
		"gatewayId":        "gw-alice",
		"ownerUid":         "uid-alice",
		"builderSlug":      "alice",
		"leaseId":          nil,
		"generation":       nil,
		"claimedAt":        float64(1700000000000),
		"overlayAppliedAt": nil,
	})
	if err := os.WriteFile(filepath.Join(openclawDir, "builder-claim.json"), claim, 0o600); err != nil {
		t.Fatal(err)
	}
	cfgBytes := []byte(`{"agents":{"entries":{"octogee-alice-coach":{}}}}`)
	if err := os.WriteFile(filepath.Join(openclawDir, "openclaw.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(openclawDir, "customers", "alice", ".blobs", "photo.png"), []byte("png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	tokenPath := filepath.Join(root, "sa-token")
	if err := os.WriteFile(tokenPath, []byte("sa-tok-1"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var prestopPhases []string
	var uploadedBlob []byte
	var writtenManifest string
	var manifestWrites int
	var keyReleaseCalls int

	stateStoreID := "11111111-1111-4111-8111-111111111111"
	agentStoreID := "22222222-2222-4222-8222-222222222222"

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var bodyBytes []byte
		if r.Body != nil {
			bodyBytes, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/internal/fleet/prestop-flush":
			var ev fleetbroker.PreStopFlushEvent
			_ = json.Unmarshal(bodyBytes, &ev)
			prestopPhases = append(prestopPhases, ev.Phase)
			return jsonResponse(204, nil, nil), nil
		case r.URL.Path == "/internal/fleet/blob/manifest/read-url":
			return jsonResponse(200, map[string]any{"url": "https://storage.local/manifest", "method": "GET", "storage": "gcs"}, nil), nil
		case r.URL.Host == "storage.local" && r.URL.Path == "/manifest" && r.Method == "GET":
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		case r.URL.Path == "/internal/fleet/blob/upload-url":
			return jsonResponse(200, map[string]any{"url": "https://storage.local/upload/photo.png", "method": "PUT", "requiredHeaders": map[string]string{}}, nil), nil
		case r.URL.Host == "storage.local" && r.URL.Path == "/upload/photo.png":
			uploadedBlob = bodyBytes
			return jsonResponse(200, map[string]any{}, nil), nil
		case r.URL.Path == "/internal/fleet/blob/manifest/write-url":
			return jsonResponse(200, map[string]any{"url": "https://storage.local/manifest", "method": "PUT", "requiredHeaders": map[string]string{}}, nil), nil
		case r.URL.Host == "storage.local" && r.URL.Path == "/manifest" && r.Method == "PUT":
			manifestWrites++
			if manifestWrites == 1 {
				return jsonResponse(412, nil, nil), nil
			}
			writtenManifest = string(bodyBytes)
			return jsonResponse(200, map[string]any{}, nil), nil
		case r.URL.Path == "/internal/fleet/agent-anchors/report":
			return jsonResponse(204, nil, nil), nil
		case r.URL.Path == "/internal/fleet/agent-anchors/read":
			return jsonResponse(200, map[string]any{
				"state":     map[string]any{"storeId": stateStoreID, "schema": "octogee_state_1"},
				"anchors":   []any{map[string]any{"agentId": "octogee-alice-coach", "storeId": agentStoreID, "schema": "octogee_agent_1"}},
				"auxiliary": []any{},
			}, nil), nil
		case r.URL.Path == "/internal/fleet/git-key/release":
			keyReleaseCalls++
			return jsonResponse(200, map[string]any{"status": "released"}, nil), nil
		default:
			return jsonResponse(404, map[string]any{"error": "unexpected path " + r.URL.String()}, nil), nil
		}
	})

	lookup := func(k string) string {
		switch k {
		case "OPENCLAW_DIR", "OPENCLAW_STATE_DIR":
			return openclawDir
		case "OPENCLAW_CONFIG_PATH":
			return filepath.Join(openclawDir, "openclaw.json")
		case "GATEWAY_CLASS":
			return "isolated"
		case "GATEWAY_ID":
			return "gw-alice"
		case "POD_UID":
			return "pod-uid-9"
		case "GATEWAY_EPHEMERAL_HOME":
			return "true"
		case "FLEET_BROKER_URL":
			return "http://broker.local"
		case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
			return tokenPath
		default:
			return ""
		}
	}

	httpClient := &http.Client{Transport: rt}
	broker := fleetbroker.NewClient("gw-alice", "rev-1", fleetbroker.ClientOptions{
		LookupEnv:  lookup,
		HTTPClient: httpClient,
	})
	anchorOps := &fakeAnchorOps{
		anchors: map[string]runtimerestore.PostgresAnchor{
			runtimerestore.LocalStateStorePath(openclawDir):                   {StoreID: stateStoreID, Schema: "octogee_state_1"},
			runtimerestore.AgentStorePath(openclawDir, "octogee-alice-coach"): {StoreID: agentStoreID, Schema: "octogee_agent_1"},
		},
	}

	var syncedPaths []string
	var schedChecked atomic.Bool
	commitSHA := strings.Repeat("c", 40)

	res, err := RunFullFlush(context.Background(), FullFlushOptions{
		LookupEnv:     lookup,
		Broker:        broker,
		SessionReader: &fakeSessionReader{running: 0},
		AnchorOps:     anchorOps,
		CheckpointSched: func(_ context.Context, slug, gw string) error {
			if slug != "alice" || gw != "gw-alice" {
				t.Fatalf("unexpected sched checkpointer args: %s %s", slug, gw)
			}
			schedChecked.Store(true)
			return nil
		},
		PersistProjects: func(_ context.Context, slug string) error {
			if slug != "alice" {
				t.Fatalf("unexpected slug %s", slug)
			}
			return nil
		},
		SyncPath: func(_ context.Context, p string) error {
			syncedPaths = append(syncedPaths, p)
			return nil
		},
		BlobStoreForSlug: func(string) BlobStore {
			return NewBrokeredBlobStore(broker, rt)
		},
		SyncSystemConfig: func(slug string, _ sysconfig.SyncOptions) (sysconfig.SyncResult, error) {
			return sysconfig.SyncResult{Committed: true, Pushed: true, AcceptedCommit: commitSHA}, nil
		},
		Log: func(string) {},
	})
	if err != nil {
		t.Fatalf("RunFullFlush failed: %v", err)
	}
	if !res.OK || res.SystemConfigCommit != commitSHA {
		t.Fatalf("unexpected prestop result: %+v", res)
	}
	markerBytes, mErr := os.ReadFile(filepath.Join(openclawDir, "prestop-started"))
	if mErr != nil || strings.TrimSpace(string(markerBytes)) != "pod-uid-9" {
		t.Fatalf("expected prestop-started marker with pod-uid-9, got %q err=%v", string(markerBytes), mErr)
	}
	if !schedChecked.Load() || string(uploadedBlob) != "png-bytes" || !strings.Contains(writtenManifest, "photo.png") {
		t.Fatalf("expected schedule checkpoint & blob upload & manifest write; sched=%v blob=%q manifest=%q", schedChecked.Load(), string(uploadedBlob), writtenManifest)
	}
	if keyReleaseCalls != 0 || len(prestopPhases) != 2 || prestopPhases[0] != "started" || prestopPhases[1] != "completed" {
		t.Fatalf("unexpected phases/key release: phases=%v keyReleaseCalls=%d", prestopPhases, keyReleaseCalls)
	}
	if len(syncedPaths) == 0 {
		t.Fatal("expected at least one filesystem sync path")
	}
}

func TestBlobDownloadCleanupAndProjectPersistence(t *testing.T) {
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	blobsDir := filepath.Join(openclawDir, "customers", "alice", ".blobs")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobsDir, "stale.png"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobsDir, ".sync-state.json"), []byte(`["stale.png"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	claim, _ := json.Marshal(map[string]any{
		"schemaVersion": 1, "gatewayId": "gw-alice", "ownerUid": "uid-alice", "builderSlug": "alice",
		"leaseId": nil, "generation": nil, "claimedAt": float64(1700000000000), "overlayAppliedAt": nil,
	})
	if err := os.WriteFile(filepath.Join(openclawDir, "builder-claim.json"), claim, 0o600); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(root, "sa-token")
	if err := os.WriteFile(tokenPath, []byte("sa-tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{
		"docs/pic.png": {
			Type:       "blob",
			GCSPath:    "customers/alice/docs/pic.png",
			Size:       5,
			MimeType:   "image/png",
			UploadedAt: "2026-07-15T12:00:00.000Z",
		},
	}
	manifestStr, _ := SerializeManifest(manifest)
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/internal/fleet/blob/manifest/read-url":
			return jsonResponse(200, map[string]any{"url": "https://s3.local/manifest", "method": "GET", "storage": "s3"}, nil), nil
		case r.URL.Host == "s3.local" && r.URL.Path == "/manifest":
			return &http.Response{StatusCode: 200, Header: http.Header{"Etag": []string{`"etag-1"`}}, Body: io.NopCloser(strings.NewReader(manifestStr))}, nil
		case r.URL.Path == "/internal/fleet/blob/download-url":
			return jsonResponse(200, map[string]any{"url": "https://s3.local/pic.png", "method": "GET", "storage": "s3"}, nil), nil
		case r.URL.Host == "s3.local" && r.URL.Path == "/pic.png":
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("hello"))}, nil
		case r.URL.Path == "/internal/projects/flush":
			return jsonResponse(200, map[string]any{"projects": 2}, nil), nil
		default:
			return jsonResponse(404, map[string]any{"error": r.URL.String()}, nil), nil
		}
	})
	lookup := func(k string) string {
		switch k {
		case "OPENCLAW_DIR":
			return openclawDir
		case "GATEWAY_ID":
			return "gw-alice"
		case "FLEET_BROKER_URL":
			return "http://broker.local"
		case "OCTOGEE_API_SA_TOKEN_PATH":
			return tokenPath
		default:
			return ""
		}
	}
	broker := fleetbroker.NewClient("gw-alice", "rev-1", fleetbroker.ClientOptions{
		LookupEnv:  lookup,
		HTTPClient: &http.Client{Transport: rt},
	})
	store := NewBrokeredBlobStore(broker, rt)
	if err := BlobSyncForSlug(context.Background(), filepath.Join(openclawDir, "customers"), "alice", store, true, nil); err != nil {
		t.Fatalf("BlobSyncForSlug failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(blobsDir, "docs", "pic.png"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("expected downloaded blob, got %q err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(blobsDir, "stale.png")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale.png deleted, err=%v", err)
	}
	if err := PersistUserProjects(context.Background(), "alice", PersistenceDeps{
		LookupEnv:  lookup,
		HTTPClient: &http.Client{Transport: rt},
	}); err != nil {
		t.Fatalf("PersistUserProjects failed: %v", err)
	}
}
