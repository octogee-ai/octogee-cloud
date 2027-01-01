package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func TestConfigRWLockConcurrencyAndCancellation(t *testing.T) {
	var lock configRWLock

	if err := lock.rlock(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if err := lock.rlock(t.Context(), false); err != nil {
		t.Fatal(err)
	}

	writerCtx, cancelWriter := context.WithCancel(t.Context())
	writerErr := make(chan error, 1)
	go func() {
		writerErr <- lock.lock(writerCtx)
	}()

	time.Sleep(25 * time.Millisecond)

	queuedReaderDone := make(chan error, 1)
	go func() {
		queuedReaderDone <- lock.rlock(t.Context(), false)
	}()

	select {
	case err := <-queuedReaderDone:
		t.Fatalf("reader bypassed queued writer: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	cancelWriter()
	select {
	case err := <-writerErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled writer returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled writer did not unblock")
	}

	select {
	case err := <-queuedReaderDone:
		if err != nil {
			t.Fatalf("queued reader failed after writer cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued reader did not wake after writer cancellation")
	}

	lock.runlock()
	lock.runlock()
	lock.runlock()

	if err := lock.lock(t.Context()); err != nil {
		t.Fatalf("writer could not acquire idle lock: %v", err)
	}
	lock.unlock()
}

// A cheap, read-only eligibility check should wait for the active restore
// and see its result. It must not queue behind every unrelated restore.
func TestSharedEligibilityBetweenRestores(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "openclaw.json")
	sha := strings.Repeat("a", 40)
	m := &MigrationHTTPState{
		GatewayID: "shared-dst", OpenClawDir: dir,
		Lifecycle: &LifecycleService{}, Runtime: NewRuntimeTracker(),
		LookupEnv: func(k string) string {
			if k == "POD_UID" {
				return "pod"
			}
			return ""
		},
	}
	p, err := m.configPreflight(&SignedMigrationEnvelope{Slug: "bob", MigrationID: "mig-bob", Parsed: map[string]any{
		"gatewayId": m.GatewayID, "uid": "uid-bob", "targetOpenClawSourceSha": sha,
		"sharedEligibility": map[string]any{"targetPodUid": "pod"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		reading := false
		finish := make(chan struct{})
		p.installed = func(string) (string, error) {
			reading = true
			<-finish
			return sha, nil
		}
		ctx := t.Context()
		if err := m.lockConfig(ctx); err != nil {
			t.Fatal(err)
		}
		writer := make(chan error, 1)
		go func() { writer <- m.lockConfig(ctx) }()
		synctest.Wait()
		check := func(ctx context.Context, request configPreflight) <-chan error {
			out := make(chan error, 1)
			go func() { _, err := request.run(ctx); out <- err }()
			synctest.Wait()
			return out
		}
		ordinary := make(chan error, 1)
		go func() {
			err := m.Lifecycle.configLock.rlock(ctx, false)
			if err == nil {
				m.runlockConfig()
			}
			ordinary <- err
		}()
		synctest.Wait()
		first := check(ctx, p)
		if reading || len(first) != 0 {
			t.Error("eligibility overlapped an active write")
		}
		if err := os.WriteFile(path, []byte(`{"agents":{"entries":{"octogee-alice-coach":{}}}}`), 0600); err != nil {
			t.Error(err)
		}
		m.unlockConfig()
		synctest.Wait()
		if !reading || len(writer) != 0 {
			t.Error("expected eligibility between the two writers")
		}
		third := make(chan error, 1)
		go func() { third <- m.lockConfig(ctx) }()
		synctest.Wait()
		// A later reader must allow the second writer to run, then
		// join the next group of reads before the third writer.
		late := p
		late.installed = func(string) (string, error) { return sha, nil }
		lateDone := check(ctx, late)
		if len(lateDone) != 0 {
			t.Error("late reader overtook waiting writer")
		}
		close(finish)
		synctest.Wait()
		if err := <-writer; err != nil {
			t.Fatal(err)
		}
		if len(ordinary) != 0 {
			t.Error("ordinary reader overtook the second writer")
		}
		canceled, cancel := context.WithCancel(ctx)
		// Cancel the middle of three reads queued during this write.
		before := check(ctx, late)
		second := check(canceled, late)
		after := check(ctx, late)
		cancel()
		synctest.Wait()
		if err := <-second; err != context.Canceled {
			t.Errorf("cancellation returned %v", err)
		}
		// The second writer has now mounted Bob. A later eligibility
		// check must see the newly occupied roster.
		if err := os.WriteFile(path, []byte(`{"agents":{"entries":{"octogee-bob-coach":{}}}}`), 0600); err != nil {
			t.Error(err)
		}
		m.unlockConfig()
		if err := <-first; err != nil {
			t.Errorf("valid eligibility failed: %v", err)
		}
		if err := <-ordinary; err != nil {
			t.Errorf("ordinary reader failed: %v", err)
		}
		synctest.Wait()
		for _, result := range []<-chan error{lateDone, before, after} {
			select {
			case err := <-result:
				if !errors.Is(err, errPreflight) {
					t.Errorf("expected rejection after roster change, got %v", err)
				}
			default:
				t.Error("eligibility missed its turn before the third writer")
			}
		}
		if err := <-third; err != nil {
			t.Fatal(err)
		}
		m.unlockConfig()
	})
}

func TestEligibilityAfterCanceledWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lock configRWLock
		if err := lock.rlock(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		writer := make(chan error, 1)
		go func() { writer <- lock.lock(ctx) }()
		synctest.Wait()
		reader := make(chan error, 1)
		go func() { reader <- lock.rlock(t.Context(), true) }()
		synctest.Wait()
		if len(reader) != 0 {
			t.Error("eligibility bypassed queued writer")
		}
		// A new writer behind the eligibility read must not take the
		// canceled writer's place ahead of it.
		later := make(chan error, 1)
		go func() { later <- lock.lock(t.Context()) }()
		synctest.Wait()
		cancel()
		if err := <-writer; err != context.Canceled {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(reader) == 0 {
			t.Error("reader stranded after writer cancellation")
		}
		lock.runlock()
		synctest.Wait()
		if len(later) != 0 {
			t.Error("later writer overtook the queued eligibility read")
			lock.unlock()
			<-reader
			lock.runlock()
			return
		}
		if err := <-reader; err != nil {
			t.Fatal(err)
		}
		lock.runlock()
		if err := <-later; err != nil {
			t.Fatal(err)
		}
		lock.unlock()
	})
}

func TestSharedConfigPreflightsRunConcurrently(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "openclaw.json")
	if err := os.WriteFile(cfgPath, []byte(`{"agents":{"entries":{"octogee-unmatched-route":{}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	rev := strings.Repeat("b", 40)
	pod := "pod-shared-dst"
	m := &MigrationHTTPState{
		GatewayID:   "shared-dst",
		OpenClawDir: dir,
		Lifecycle:   &LifecycleService{},
		Runtime:     NewRuntimeTracker(),
		LookupEnv: func(k string) string {
			if k == "POD_UID" {
				return pod
			}
			return ""
		},
	}

	entered := make(chan string, 2)
	release := make(chan struct{})
	makePreflight := func(slug, uid string) configPreflight {
		p, err := m.configPreflight(&SignedMigrationEnvelope{
			Slug:        slug,
			MigrationID: "mig-" + slug,
			Parsed: map[string]any{
				"gatewayId":                  "shared-dst",
				"uid":                        uid,
				"expectedSystemConfigCommit": rev,
				"targetOpenClawSourceSha":    sha,
				"plannedShared": map[string]any{
					"targetPodUid":  pod,
					"targetRelease": map[string]any{"openclawSourceSha": sha},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		p.installed = func(string) (string, error) { return sha, nil }
		p.authority = func(context.Context, string, map[string]any) (fleetbroker.ConfigPreflightAuthority, error) {
			return fleetbroker.ConfigPreflightAuthority{
				ConfigRevision: rev,
				AgentIDs:       []string{"octogee-" + slug + "-coach"},
				Desired:        map[string]any{},
			}, nil
		}
		p.validate = func(context.Context, string, map[string]any, map[string]any, []string, bool, func(string) string) ([]sysconfig.ConfigProjectionOmission, error) {
			entered <- slug
			<-release
			return []sysconfig.ConfigProjectionOmission{}, nil
		}
		return p
	}

	p1 := makePreflight("alice", "u-alice")
	p2 := makePreflight("bob", "u-bob")
	errs := make(chan error, 2)
	go func() { _, err := p1.run(t.Context()); errs <- err }()
	go func() { _, err := p2.run(t.Context()); errs <- err }()

	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent shared preflights did not overlap")
		}
	}
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("preflight failed: %v", err)
		}
	}
}

type parallelStoreFixture struct {
	runtimerestore.AnchorOps
	mu              sync.Mutex
	agents          map[string]fleetbroker.AgentAnchor
	sources         []fleetbroker.AgentAnchor
	observed        fleetbroker.AgentAnchorsResponse
	receipt         *fleetbroker.ReportAgentAnchorsInput
	verifyEntered   chan string
	verifyRelease   chan struct{}
	transferEntered chan string
	transferRelease chan struct{}
	transferred     map[string]bool
}

func (f *parallelStoreFixture) ReadPostgresAgentAnchor(_ context.Context, path string) (*runtimerestore.PostgresAnchor, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	for id, a := range f.agents {
		if strings.Contains(path, "/agents/"+id+"/") {
			return &runtimerestore.PostgresAnchor{StoreID: a.StoreID, Schema: a.Schema}, nil
		}
	}
	return nil, nil
}

func (f *parallelStoreFixture) QueryPostgresStore(_ context.Context, a runtimerestore.PostgresAnchor, query string) ([]map[string]any, error) {
	if strings.Contains(query, "session_transcript_archives") {
		return []map[string]any{{"archive_name": archiveFixtureName, "archive_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("history")))}}, nil
	}
	for id, row := range f.agents {
		if row.StoreID == a.StoreID {
			return []map[string]any{{"store_id": a.StoreID, "agent_id": id}}, nil
		}
	}
	return nil, errFreshStore
}

func (f *parallelStoreFixture) QueryWithValues(_ context.Context, a runtimerestore.PostgresAnchor, query string, _ ...string) ([]map[string]any, error) {
	if strings.Contains(query, "pg_namespace") {
		if f.verifyEntered != nil {
			f.verifyEntered <- a.Schema
			<-f.verifyRelease
		}
		return []map[string]any{{"own": true}}, nil
	}
	return []map[string]any{{"data": base64.StdEncoding.EncodeToString([]byte("history"))}}, nil
}

func (f *parallelStoreFixture) TransferTranscripts(_ context.Context, source, destination fleetbroker.AgentAnchor) error {
	if source.AgentID != destination.AgentID {
		return errFreshStore
	}
	f.transferEntered <- source.AgentID
	<-f.transferRelease
	f.mu.Lock()
	f.transferred[source.AgentID] = true
	f.mu.Unlock()
	return nil
}

func (f *parallelStoreFixture) ReadAgentAnchors(_ context.Context, _ fleetbroker.ReadAgentAnchorsInput) (fleetbroker.AgentAnchorsResponse, error) {
	return f.observed, nil
}

func (f *parallelStoreFixture) ReportAgentAnchors(_ context.Context, in fleetbroker.ReportAgentAnchorsInput) error {
	f.mu.Lock()
	f.receipt = &in
	f.mu.Unlock()
	return nil
}

func TestFreshStoresParallelVerifyAndTransfer(t *testing.T) {
	a1 := "octogee-alice-coach"
	a2 := "octogee-alice-proj-harbor-coach"
	src1 := fleetbroker.AgentAnchor{AgentID: a1, StoreID: "11111111-1111-4111-8111-111111111111", Schema: "src_1"}
	src2 := fleetbroker.AgentAnchor{AgentID: a2, StoreID: "11111111-1111-4111-8111-222222222222", Schema: "src_2"}
	dst1 := fleetbroker.AgentAnchor{AgentID: a1, StoreID: "22222222-2222-4222-8222-111111111111", Schema: "dst_1"}
	dst2 := fleetbroker.AgentAnchor{AgentID: a2, StoreID: "22222222-2222-4222-8222-222222222222", Schema: "dst_2"}
	fps := append(fingerprints(src1.StoreID, src1.Schema), fingerprints(src2.StoreID, src2.Schema)...)

	f := &parallelStoreFixture{
		agents:          map[string]fleetbroker.AgentAnchor{a1: dst1, a2: dst2},
		sources:         []fleetbroker.AgentAnchor{src1, src2},
		verifyEntered:   make(chan string, 4),
		verifyRelease:   make(chan struct{}),
		transferEntered: make(chan string, 2),
		transferRelease: make(chan struct{}),
		transferred:     map[string]bool{},
		observed: fleetbroker.AgentAnchorsResponse{
			FreshRuntimeStoreState:   "new",
			Anchors:                  []fleetbroker.AgentAnchor{},
			TranscriptSources:        []fleetbroker.AgentAnchor{src1, src2},
			SourceAnchorFingerprints: fps,
		},
	}
	root := t.TempDir()
	s := freshStores{
		root:      root,
		authority: dispatchFixture(),
		ids:       []string{a1, a2},
		isolated:  false,
		broker:    f,
		ops:       f,
		current:   func() error { return nil },
	}
	if err := s.prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a1, a2} {
		path := runtimerestore.AgentStorePath(root, id)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("initialized"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	reportErr := make(chan error, 1)
	go func() {
		reportErr <- s.report(t.Context())
	}()

	for range 2 {
		select {
		case <-f.verifyEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("freshStores.verify did not run agents concurrently")
		}
	}
	close(f.verifyRelease)

	for range 2 {
		select {
		case <-f.transferEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("freshStores.report did not transfer transcripts concurrently")
		}
	}
	close(f.transferRelease)

	if err := <-reportErr; err != nil {
		t.Fatalf("report failed: %v", err)
	}
	if !f.transferred[a1] || !f.transferred[a2] || f.receipt == nil || len(f.receipt.Anchors) != 2 {
		t.Fatalf("unexpected receipt=%v transferred=%v", f.receipt, f.transferred)
	}
}

type batchDetachTestRPC struct {
	GatewayRPCClient
	manyCalls   [][]string
	singleCalls []string
	manyErr     error
	singleErrs  map[string]error
}

func (r *batchDetachTestRPC) AgentsDetachMany(_ context.Context, ids []string) error {
	r.manyCalls = append(r.manyCalls, slices.Clone(ids))
	return r.manyErr
}

func (r *batchDetachTestRPC) AgentsDetach(_ context.Context, id string) error {
	r.singleCalls = append(r.singleCalls, id)
	return r.singleErrs[id]
}

func TestDetachAgentsBatchedChunksAndNotFoundFallback(t *testing.T) {
	t.Run("chunks multi-agent list into batches of eight", func(t *testing.T) {
		rpc := &batchDetachTestRPC{}
		ids := []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8", "a9", "a10"}
		if err := detachAgentsBatched(t.Context(), rpc, ids); err != nil {
			t.Fatal(err)
		}
		if len(rpc.manyCalls) != 2 || len(rpc.manyCalls[0]) != 8 || len(rpc.manyCalls[1]) != 2 || len(rpc.singleCalls) != 0 {
			t.Fatalf("unexpected calls many=%v single=%v", rpc.manyCalls, rpc.singleCalls)
		}
	})

	t.Run("falls back per agent when batch reports not found", func(t *testing.T) {
		notFound := &OpenclawWireError{Code: "rpc-error", Message: `agent "a2" not found`}
		rpc := &batchDetachTestRPC{
			manyErr:    notFound,
			singleErrs: map[string]error{"a2": notFound},
		}
		if err := detachAgentsBatched(t.Context(), rpc, []string{"a1", "a2"}); err != nil {
			t.Fatal(err)
		}
		if len(rpc.manyCalls) != 1 || !slices.Equal(rpc.singleCalls, []string{"a1", "a2"}) {
			t.Fatalf("unexpected fallback many=%v single=%v", rpc.manyCalls, rpc.singleCalls)
		}
	})
}

func TestSharedRestoreDispatchedOverlapsAcrossSlugs(t *testing.T) {
	entered := make(chan string, 2)
	release := make(chan struct{})
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		uid, _ := body["uid"].(string)
		if seen.Add(1) <= 2 {
			entered <- uid
			<-release
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	root := t.TempDir()
	token := filepath.Join(root, "token")
	if err := os.WriteFile(token, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(key string) string {
		return map[string]string{
			"POD_UID":                               "pod-shared",
			"OCTOGEE_API_URL":                       srv.URL,
			"FLEET_BROKER_URL":                      srv.URL,
			"OCTOGEE_API_SA_TOKEN_PATH":             token,
			"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": token,
		}[key]
	}
	rt := NewRuntimeTracker()
	rpc := &eraseRPC{root: root}
	l := NewLifecycleService("shared-dst", "shared", root, false, "", NewProvisionerBroker("shared-dst", "rev", env, srv.Client()), rpc, rt, env, func(string) {})
	m := NewMigrationHTTPState("shared-dst", "", root, l, rpc, rt, nil, nil, nil, nil, nil, env, func(string) {})

	dispatchFor := func(uid, slug string) freshDispatch {
		a := dispatchFixture()
		a.UID = uid
		a.Slug = slug
		a.GatewayID = "shared-dst"
		a.MigrationID = "mig-" + slug
		return freshDispatch{authority: a, workspace: map[string]string{"workspace": strings.Repeat("a", 40)}}
	}

	done := make(chan error, 2)
	go func() { _, err := m.restoreDispatched(t.Context(), dispatchFor("u-alice", "alice")); done <- err }()
	go func() { _, err := m.restoreDispatched(t.Context(), dispatchFor("u-bob", "bob")); done <- err }()

	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("shared restoreDispatched serialized different slugs instead of overlapping")
		}
	}
	close(release)
	for range 2 {
		if err := <-done; err == nil {
			t.Fatal("expected broker 404 to fail restore")
		}
	}
	if rt.ActiveProvisioning() != 0 {
		t.Fatalf("ActiveProvisioning leaked: %d", rt.ActiveProvisioning())
	}
}
