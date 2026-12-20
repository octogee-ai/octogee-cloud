package prestopflush

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

type recordingSessionReader struct {
	mu          sync.Mutex
	agentIDs    []string
	failOnMatch func(agentID string) error
}

func (r *recordingSessionReader) ReadAgentSessions(_ context.Context, _ string, agentID string) ([]AgentSession, error) {
	r.mu.Lock()
	r.agentIDs = append(r.agentIDs, agentID)
	r.mu.Unlock()
	if r.failOnMatch != nil {
		if err := r.failOnMatch(agentID); err != nil {
			return nil, err
		}
	}
	return []AgentSession{{Key: "main", SessionID: "s-1", Status: "idle"}}, nil
}

func (r *recordingSessionReader) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.agentIDs))
	copy(out, r.agentIDs)
	slices.Sort(out)
	return out
}

type sharedFlushFixture struct {
	openclawDir string
	tokenPath   string
	lookup      func(string) string
}

func newSharedFlushFixture(t *testing.T, gatewayClass string, onDiskSlugs []string) sharedFlushFixture {
	t.Helper()
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	for _, slug := range onDiskSlugs {
		blobsDir := filepath.Join(openclawDir, "customers", slug, ".blobs")
		if err := os.MkdirAll(blobsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(blobsDir, "note.png"), []byte("png-"+slug), 0o600); err != nil {
			t.Fatal(err)
		}
		agentDir := filepath.Join(openclawDir, "agents", "octogee-"+slug+"-coach", "agent")
		if err := os.MkdirAll(agentDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "openclaw-agent.sqlite"), []byte("anchor"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tokenPath := filepath.Join(root, "sa-token")
	if err := os.WriteFile(tokenPath, []byte("sa-tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	lookup := func(k string) string {
		switch k {
		case "OPENCLAW_DIR", "OPENCLAW_STATE_DIR":
			return openclawDir
		case "GATEWAY_CLASS":
			return gatewayClass
		case "GATEWAY_ID":
			return "gw-shared-1"
		case "FLEET_BROKER_URL":
			return "http://broker.local"
		case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
			return tokenPath
		default:
			return ""
		}
	}
	return sharedFlushFixture{openclawDir: openclawDir, tokenPath: tokenPath, lookup: lookup}
}

func stepByName(t *testing.T, res fleetbroker.PreStopFlushResult, name string) fleetbroker.PreStopFlushStep {
	t.Helper()
	for _, s := range res.Steps {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("missing step %q in %+v", name, res.Steps)
	return fleetbroker.PreStopFlushStep{}
}

func uniqueSorted(values []string) []string {
	out := slices.Clone(values)
	slices.Sort(out)
	return slices.Compact(out)
}

func TestSharedPreStopFlushFiltersAllStepsToAssignedUsers(t *testing.T) {
	assigned := []string{"alice"}
	leftover := []string{"og-eckert", "pipwinter17x", "residentbuilder", "santaclaus"}
	allOnDisk := append(append([]string{}, assigned...), leftover...)
	fx := newSharedFlushFixture(t, "shared", allOnDisk)

	var (
		assignedCalls atomic.Int32
		mu            sync.Mutex
		blobSlugs     []string
		uploadedSlugs []string
		persisted     []string
		syncedPaths   []string
	)
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
		}
		switch r.URL.Path {
		case "/internal/fleet/prestop-flush":
			return jsonResponse(http.StatusNoContent, nil, nil), nil
		case "/internal/fleet/assigned-users":
			assignedCalls.Add(1)
			users := make([]any, 0, len(assigned))
			for _, slug := range assigned {
				users = append(users, map[string]any{"slug": slug})
			}
			return jsonResponse(http.StatusOK, map[string]any{"users": users}, nil), nil
		case "/internal/fleet/blob/manifest/read-url":
			slug, _ := body["slug"].(string)
			mu.Lock()
			blobSlugs = append(blobSlugs, slug)
			mu.Unlock()
			if !slices.Contains(assigned, slug) {
				return jsonResponse(http.StatusForbidden, map[string]any{
					"error": "tenant-enforcement: workspace slug not assigned to the bound gateway",
				}, nil), nil
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"url": "https://storage.local/" + slug + "/manifest", "method": "GET", "storage": "gcs",
			}, nil), nil
		case "/internal/fleet/blob/upload-url":
			slug, _ := body["slug"].(string)
			return jsonResponse(http.StatusOK, map[string]any{
				"url": "https://storage.local/" + slug + "/upload", "method": "PUT", "requiredHeaders": map[string]string{},
			}, nil), nil
		case "/internal/fleet/blob/manifest/write-url":
			slug, _ := body["slug"].(string)
			return jsonResponse(http.StatusOK, map[string]any{
				"url": "https://storage.local/" + slug + "/manifest", "method": "PUT", "requiredHeaders": map[string]string{},
			}, nil), nil
		default:
			if r.URL.Host == "storage.local" && strings.HasSuffix(r.URL.Path, "/manifest") && r.Method == http.MethodGet {
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			if r.URL.Host == "storage.local" && strings.HasSuffix(r.URL.Path, "/upload") && r.Method == http.MethodPut {
				slug := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")[0]
				mu.Lock()
				uploadedSlugs = append(uploadedSlugs, slug)
				mu.Unlock()
				return jsonResponse(http.StatusOK, map[string]any{}, nil), nil
			}
			if r.URL.Host == "storage.local" && strings.HasSuffix(r.URL.Path, "/manifest") && r.Method == http.MethodPut {
				return jsonResponse(http.StatusOK, map[string]any{}, nil), nil
			}
			return jsonResponse(http.StatusNotFound, map[string]any{"error": "unexpected " + r.URL.String()}, nil), nil
		}
	})

	broker := fleetbroker.NewClient("gw-shared-1", "rev-1", fleetbroker.ClientOptions{
		LookupEnv:  fx.lookup,
		HTTPClient: &http.Client{Transport: rt},
	})
	reader := &recordingSessionReader{
		failOnMatch: func(agentID string) error {
			for _, slug := range leftover {
				if strings.Contains(agentID, slug) {
					return fmt.Errorf("permission denied for schema octogee_agent_%s", slug)
				}
			}
			return nil
		},
	}

	res, err := RunFullFlush(context.Background(), FullFlushOptions{
		LookupEnv:     fx.lookup,
		Broker:        broker,
		SessionReader: reader,
		PersistProjects: func(_ context.Context, slug string) error {
			mu.Lock()
			persisted = append(persisted, slug)
			mu.Unlock()
			return nil
		},
		SyncPath: func(_ context.Context, p string) error {
			mu.Lock()
			syncedPaths = append(syncedPaths, p)
			mu.Unlock()
			return nil
		},
		BlobStoreForSlug: func(string) BlobStore {
			return NewBrokeredBlobStore(broker, rt)
		},
		MarkPreStop: func() error { return nil },
		Log:         func(string) {},
	})
	if err != nil {
		t.Fatalf("RunFullFlush returned unexpected error: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected res.OK=true, got %+v", res)
	}
	for _, name := range []string{"session-quiesce", "customer-files", "blob-sync"} {
		if st := stepByName(t, res, name); st.Status != "done" {
			t.Fatalf("expected %s done, got %+v", name, st)
		}
	}
	if got := assignedCalls.Load(); got != 1 {
		t.Fatalf("expected /internal/fleet/assigned-users to be called once, got %d", got)
	}
	if got := reader.seen(); !reflect.DeepEqual(got, []string{"octogee-alice-coach"}) {
		t.Fatalf("session-quiesce read unexpected agents: %v", got)
	}
	if !reflect.DeepEqual(persisted, []string{"alice"}) {
		t.Fatalf("customer-files persisted unexpected slugs: %v", persisted)
	}
	for _, p := range syncedPaths {
		for _, slug := range leftover {
			if strings.Contains(p, slug) {
				t.Fatalf("customer-files synced leftover user path: %s", p)
			}
		}
	}
	if got := uniqueSorted(blobSlugs); !reflect.DeepEqual(got, []string{"alice"}) {
		t.Fatalf("blob-sync touched unexpected slugs: %v", got)
	}
	if !reflect.DeepEqual(uploadedSlugs, []string{"alice"}) {
		t.Fatalf("blob-sync uploaded unexpected slugs: %v", uploadedSlugs)
	}
}

func TestSharedPreStopFlushWithEmptyAssignedRosterSkipsAllLeftoverDirs(t *testing.T) {
	leftover := []string{"og-eckert", "santaclaus"}
	fx := newSharedFlushFixture(t, "shared", leftover)

	var assignedCalls atomic.Int32
	var blobCalls atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/internal/fleet/prestop-flush":
			return jsonResponse(http.StatusNoContent, nil, nil), nil
		case "/internal/fleet/assigned-users":
			assignedCalls.Add(1)
			return jsonResponse(http.StatusOK, map[string]any{"users": []any{}}, nil), nil
		default:
			if strings.HasPrefix(r.URL.Path, "/internal/fleet/blob/") {
				blobCalls.Add(1)
			}
			return jsonResponse(http.StatusForbidden, map[string]any{"error": "unexpected " + r.URL.Path}, nil), nil
		}
	})
	broker := fleetbroker.NewClient("gw-shared-1", "rev-1", fleetbroker.ClientOptions{
		LookupEnv:  fx.lookup,
		HTTPClient: &http.Client{Transport: rt},
	})
	reader := &recordingSessionReader{}
	var persisted []string

	res, err := RunFullFlush(context.Background(), FullFlushOptions{
		LookupEnv:     fx.lookup,
		Broker:        broker,
		SessionReader: reader,
		PersistProjects: func(_ context.Context, slug string) error {
			persisted = append(persisted, slug)
			return nil
		},
		SyncPath:         func(context.Context, string) error { return nil },
		BlobStoreForSlug: func(string) BlobStore { return NewBrokeredBlobStore(broker, rt) },
		MarkPreStop:      func() error { return nil },
		Log:              func(string) {},
	})
	if err != nil {
		t.Fatalf("RunFullFlush error: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected res.OK=true for empty assigned roster, got %+v", res)
	}
	if got := assignedCalls.Load(); got != 1 {
		t.Fatalf("expected assigned-users called once, got %d", got)
	}
	if len(reader.seen()) != 0 || len(persisted) != 0 || blobCalls.Load() != 0 {
		t.Fatalf("expected leftover dirs untouched: agents=%v persisted=%v blobCalls=%d", reader.seen(), persisted, blobCalls.Load())
	}
}

func TestSharedPreStopFlushFailsSafelyWhenAssignedRosterFails(t *testing.T) {
	fx := newSharedFlushFixture(t, "shared", []string{"alice", "og-eckert"})

	var assignedCalls atomic.Int32
	var blobCalls atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/internal/fleet/prestop-flush":
			return jsonResponse(http.StatusNoContent, nil, nil), nil
		case "/internal/fleet/assigned-users":
			assignedCalls.Add(1)
			return jsonResponse(http.StatusInternalServerError, map[string]any{"error": "broker unavailable"}, nil), nil
		default:
			if strings.HasPrefix(r.URL.Path, "/internal/fleet/blob/") {
				blobCalls.Add(1)
			}
			return jsonResponse(http.StatusInternalServerError, map[string]any{"error": "unexpected " + r.URL.Path}, nil), nil
		}
	})
	broker := fleetbroker.NewClient("gw-shared-1", "rev-1", fleetbroker.ClientOptions{
		LookupEnv:  fx.lookup,
		HTTPClient: &http.Client{Transport: rt},
	})
	reader := &recordingSessionReader{}
	var persisted []string
	var synced []string

	res, err := RunFullFlush(context.Background(), FullFlushOptions{
		LookupEnv:     fx.lookup,
		Broker:        broker,
		SessionReader: reader,
		PersistProjects: func(_ context.Context, slug string) error {
			persisted = append(persisted, slug)
			return nil
		},
		SyncPath: func(_ context.Context, p string) error {
			synced = append(synced, p)
			return nil
		},
		BlobStoreForSlug: func(string) BlobStore { return NewBrokeredBlobStore(broker, rt) },
		MarkPreStop:      func() error { return nil },
		Log:              func(string) {},
	})
	if err != nil {
		t.Fatalf("RunFullFlush returned unexpected fatal error: %v", err)
	}
	if res.OK {
		t.Fatalf("expected res.OK=false when assigned-users roster fails, got %+v", res)
	}
	for _, name := range []string{"session-quiesce", "customer-files", "blob-sync"} {
		st := stepByName(t, res, name)
		if st.Status != "failed" || !strings.Contains(st.Error, "500") {
			t.Fatalf("expected %s failed with roster error, got %+v", name, st)
		}
	}
	if got := assignedCalls.Load(); got != 1 {
		t.Fatalf("expected single assigned-users call on failure, got %d", got)
	}
	if len(reader.seen()) != 0 || len(persisted) != 0 || len(synced) != 0 || blobCalls.Load() != 0 {
		t.Fatalf("must not touch users when roster fails: agents=%v persisted=%v synced=%v blobCalls=%d",
			reader.seen(), persisted, synced, blobCalls.Load())
	}
}

func TestSharedPreStopFlushSkipsMissingAssignedCustomerDirForBlobSync(t *testing.T) {
	fx := newSharedFlushFixture(t, "shared", []string{"og-eckert"})
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/internal/fleet/prestop-flush":
			return jsonResponse(http.StatusNoContent, nil, nil), nil
		case "/internal/fleet/assigned-users":
			return jsonResponse(http.StatusOK, map[string]any{
				"users": []any{map[string]any{"slug": "missing-user"}},
			}, nil), nil
		default:
			return jsonResponse(http.StatusForbidden, map[string]any{"error": "unexpected " + r.URL.Path}, nil), nil
		}
	})
	broker := fleetbroker.NewClient("gw-shared-1", "rev-1", fleetbroker.ClientOptions{
		LookupEnv:  fx.lookup,
		HTTPClient: &http.Client{Transport: rt},
	})
	reader := &recordingSessionReader{}

	res, err := RunFullFlush(context.Background(), FullFlushOptions{
		LookupEnv:        fx.lookup,
		Broker:           broker,
		SessionReader:    reader,
		PersistProjects:  func(context.Context, string) error { return nil },
		SyncPath:         func(context.Context, string) error { return nil },
		BlobStoreForSlug: func(string) BlobStore { return NewBrokeredBlobStore(broker, rt) },
		MarkPreStop:      func() error { return nil },
		Log:              func(string) {},
	})
	if err != nil {
		t.Fatalf("RunFullFlush error: %v", err)
	}
	if st := stepByName(t, res, "blob-sync"); st.Status != "done" {
		t.Fatalf("expected blob-sync done for missing assigned dir, got %+v", st)
	}
	if _, err := os.Lstat(filepath.Join(fx.openclawDir, "customers", "missing-user")); !os.IsNotExist(err) {
		t.Fatalf("blob-sync must not create missing customer directory, stat err=%v", err)
	}
}

func TestUnclaimedNonSharedPreStopFlushStillScansOnDiskUsers(t *testing.T) {
	fx := newSharedFlushFixture(t, "dedicated", []string{"alice"})
	var assignedCalls atomic.Int32
	var blobSlugs []string
	var mu sync.Mutex

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
		}
		switch r.URL.Path {
		case "/internal/fleet/prestop-flush":
			return jsonResponse(http.StatusNoContent, nil, nil), nil
		case "/internal/fleet/assigned-users":
			assignedCalls.Add(1)
			return jsonResponse(http.StatusInternalServerError, map[string]any{"error": "must not be called"}, nil), nil
		case "/internal/fleet/blob/manifest/read-url":
			slug, _ := body["slug"].(string)
			mu.Lock()
			blobSlugs = append(blobSlugs, slug)
			mu.Unlock()
			return jsonResponse(http.StatusOK, map[string]any{
				"url": "https://storage.local/manifest", "method": "GET", "storage": "gcs",
			}, nil), nil
		case "/internal/fleet/blob/upload-url":
			return jsonResponse(http.StatusOK, map[string]any{
				"url": "https://storage.local/upload", "method": "PUT", "requiredHeaders": map[string]string{},
			}, nil), nil
		case "/internal/fleet/blob/manifest/write-url":
			return jsonResponse(http.StatusOK, map[string]any{
				"url": "https://storage.local/manifest", "method": "PUT", "requiredHeaders": map[string]string{},
			}, nil), nil
		default:
			if r.URL.Host == "storage.local" && r.URL.Path == "/manifest" && r.Method == http.MethodGet {
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			if r.URL.Host == "storage.local" {
				return jsonResponse(http.StatusOK, map[string]any{}, nil), nil
			}
			return jsonResponse(http.StatusNotFound, map[string]any{"error": "unexpected " + r.URL.String()}, nil), nil
		}
	})
	broker := fleetbroker.NewClient("gw-dedicated-1", "rev-1", fleetbroker.ClientOptions{
		LookupEnv:  fx.lookup,
		HTTPClient: &http.Client{Transport: rt},
	})
	reader := &recordingSessionReader{}
	var synced []string

	res, err := RunFullFlush(context.Background(), FullFlushOptions{
		LookupEnv:     fx.lookup,
		Broker:        broker,
		SessionReader: reader,
		SyncPath: func(_ context.Context, p string) error {
			synced = append(synced, p)
			return nil
		},
		BlobStoreForSlug: func(string) BlobStore { return NewBrokeredBlobStore(broker, rt) },
		MarkPreStop:      func() error { return nil },
		Log:              func(string) {},
	})
	if err != nil {
		t.Fatalf("RunFullFlush error: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected res.OK=true, got %+v", res)
	}
	if got := assignedCalls.Load(); got != 0 {
		t.Fatalf("non-shared gateway must not call assigned-users, got %d", got)
	}
	if got := reader.seen(); !reflect.DeepEqual(got, []string{"octogee-alice-coach"}) {
		t.Fatalf("expected on-disk agent quiesced, got %v", got)
	}
	if len(synced) == 0 {
		t.Fatal("expected on-disk customer dir synced")
	}
	if got := uniqueSorted(blobSlugs); !reflect.DeepEqual(got, []string{"alice"}) {
		t.Fatalf("expected on-disk blob synced, got %v", got)
	}
}
