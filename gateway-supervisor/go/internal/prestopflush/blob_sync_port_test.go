package prestopflush

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

func TestBlobSyncPlansTransfersAndDeletesFromManifestAndPriorSyncState(t *testing.T) {
	const maxSize = 100
	blob := func(size int64, uploadedAt string) ManifestEntry {
		return ManifestEntry{Type: "blob", Size: size, UploadedAt: uploadedAt}
	}
	manifest := Manifest{
		"new.png":       blob(10, "2026-07-15T12:00:00.000Z"),
		"outdated.png":  blob(10, "2026-07-15T12:00:00.000Z"),
		"current.png":   blob(10, "2026-07-15T12:00:00.000Z"),
		"huge.bin":      blob(maxSize+1, "2026-07-15T12:00:00.000Z"),
		"kept.png":      blob(10, "2026-07-15T12:00:00.000Z"),
		"notes/doc.txt": {Type: "file", Size: 10, UploadedAt: "2026-07-15T12:00:00.000Z"},
	}
	uploaded := int64(1784116800000)
	local := []LocalBlobFile{
		{Path: "outdated.png", Size: 10, MtimeMs: uploaded - 1},
		{Path: "current.png", Size: 10, MtimeMs: uploaded},
		{Path: "kept.png", Size: 10, MtimeMs: uploaded},
		{Path: "removed-remotely.png", Size: 10, MtimeMs: uploaded},
		{Path: "fresh-local.png", Size: 10, MtimeMs: uploaded},
		{Path: "fresh-at-limit.bin", Size: maxSize, MtimeMs: uploaded},
		{Path: "fresh-too-big.bin", Size: maxSize + 1, MtimeMs: uploaded},
	}
	prev := []string{"kept.png", "removed-remotely.png", "already-gone.png"}

	got := ComputeBlobSyncActions(manifest, local, prev, maxSize)

	var downloads []string
	for _, d := range got.ToDownload {
		downloads = append(downloads, d.Path)
	}
	if want := []string{"new.png", "outdated.png"}; !reflect.DeepEqual(downloads, want) {
		t.Errorf("downloads %v, want %v", downloads, want)
	}
	if want := []SkippedBlob{{Path: "huge.bin", Size: maxSize + 1}}; !reflect.DeepEqual(got.SkippedDownload, want) {
		t.Errorf("skipped downloads %v", got.SkippedDownload)
	}
	if want := []string{"fresh-local.png", "fresh-at-limit.bin"}; !reflect.DeepEqual(got.ToUpload, want) {
		t.Errorf("uploads %v, want %v", got.ToUpload, want)
	}
	if want := []SkippedBlob{{Path: "fresh-too-big.bin", Size: maxSize + 1}}; !reflect.DeepEqual(got.SkippedUpload, want) {
		t.Errorf("skipped uploads %v", got.SkippedUpload)
	}
	if want := []string{"removed-remotely.png"}; !reflect.DeepEqual(got.ToDelete, want) {
		t.Errorf("deletes %v, want %v", got.ToDelete, want)
	}
}

type signedStorage struct {
	mu       sync.Mutex
	broker   []string
	storage  []*http.Request
	bodies   []string
	signed   map[string]any
	respond  func(r *http.Request) *http.Response
	tokenDir string
}

func newSignedStorage(t *testing.T, signed map[string]any, respond func(*http.Request) *http.Response) (*BrokeredBlobStore, *signedStorage) {
	t.Helper()
	s := &signedStorage{signed: signed, respond: respond, tokenDir: t.TempDir()}
	tokenPath := filepath.Join(s.tokenDir, "token")
	if err := os.WriteFile(tokenPath, []byte("sa"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw := ""
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			raw = string(b)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.URL.Host == "broker.local" {
			s.broker = append(s.broker, r.URL.Path+" "+raw)
			return jsonResponse(http.StatusOK, s.signed, nil), nil
		}
		s.storage = append(s.storage, r)
		s.bodies = append(s.bodies, raw)
		return s.respond(r), nil
	})
	lookup := func(k string) string {
		return map[string]string{"FLEET_BROKER_URL": "http://broker.local", "OCTOGEE_API_SA_TOKEN_PATH": tokenPath}[k]
	}
	broker := fleetbroker.NewClient("gw-alice", "rev-1", fleetbroker.ClientOptions{LookupEnv: lookup, HTTPClient: &http.Client{Transport: rt}})
	return NewBrokeredBlobStore(broker, rt), s
}

func storageResponse(status int, body string, header http.Header) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func TestBrokeredBlobUploadSendsOnlyARegularFileWithTheSignedHeaders(t *testing.T) {
	store, s := newSignedStorage(t, map[string]any{
		"url": "https://storage.local/upload", "method": "PUT", "requiredHeaders": map[string]string{"x-goog-content-length-range": "0,5"},
	}, func(*http.Request) *http.Response { return storageResponse(http.StatusOK, "", nil) })
	dir := t.TempDir()
	src := filepath.Join(dir, "pic.png")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Upload(context.Background(), "alice", "docs/pic.png", "", src, "image/png", 5); err != nil {
		t.Fatal(err)
	}
	if len(s.storage) != 1 || s.bodies[0] != "hello" || s.storage[0].Header.Get("content-type") != "image/png" ||
		s.storage[0].Header.Get("x-goog-content-length-range") != "0,5" {
		t.Fatalf("storage requests %+v bodies %q", s.storage, s.bodies)
	}

	link := filepath.Join(dir, "link.png")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(dir, "hard.png")
	if err := os.Link(src, hard); err != nil {
		t.Fatal(err)
	}
	for _, linked := range []string{link, hard} {
		if err := store.Upload(context.Background(), "alice", "docs/linked.png", "", linked, "image/png", 5); err == nil {
			t.Errorf("uploaded linked source %s", linked)
		}
	}
	if len(s.storage) != 1 || len(s.broker) != 1 {
		t.Fatalf("a linked upload reached the broker or storage: broker=%v storage=%d", s.broker, len(s.storage))
	}
}

func TestBrokeredBlobDownloadKeepsTheExistingFileUnlessTheBodyMatchesTheManifestSize(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"larger than the manifest", http.StatusOK, "hello world", "exceeds manifest size"},
		{"shorter than the manifest", http.StatusOK, "hel", "does not match manifest size"},
		{"storage refuses", http.StatusForbidden, "AccessDenied", "403 AccessDenied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := newSignedStorage(t, map[string]any{"url": "https://storage.local/pic", "method": "GET"},
				func(*http.Request) *http.Response { return storageResponse(tc.status, tc.body, nil) })
			dest := filepath.Join(t.TempDir(), "pic.png")
			if err := os.WriteFile(dest, []byte("prior"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := store.Download(context.Background(), "alice", "docs/pic.png", "", dest, 5)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err=%v, want %q", err, tc.wantErr)
			}
			if got, _ := os.ReadFile(dest); string(got) != "prior" {
				t.Fatalf("existing file became %q", got)
			}
			entries, _ := os.ReadDir(filepath.Dir(dest))
			if len(entries) != 1 {
				t.Fatalf("download left staging behind: %v", entries)
			}
		})
	}
}

func TestBrokeredBlobUploadFailureCarriesTheStorageStatusAndText(t *testing.T) {
	store, _ := newSignedStorage(t, map[string]any{"url": "https://storage.local/upload", "method": "PUT"},
		func(*http.Request) *http.Response {
			return storageResponse(http.StatusForbidden, "SignatureDoesNotMatch", nil)
		})
	src := filepath.Join(t.TempDir(), "pic.png")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Upload(context.Background(), "alice", "pic.png", "", src, "image/png", 5); err == nil || !strings.Contains(err.Error(), "403 SignatureDoesNotMatch") {
		t.Fatalf("err=%v", err)
	}
}

func TestBrokeredManifestReadsCarryTheirGenerationOrFail(t *testing.T) {
	for _, tc := range []struct {
		name     string
		storage  string
		header   http.Header
		status   int
		wantGen  string
		wantNil  bool
		wantFail bool
	}{
		{"GCS generation header", "", http.Header{"X-Goog-Generation": {"1717"}}, http.StatusOK, "1717", false, false},
		{"S3 ETag", "s3", http.Header{"Etag": {`"etag-1"`}}, http.StatusOK, `"etag-1"`, false, false},
		{"no generation", "", http.Header{}, http.StatusOK, "", false, true},
		{"S3 without an ETag", "s3", http.Header{"X-Goog-Generation": {"1"}}, http.StatusOK, "", false, true},
		{"absent manifest", "", http.Header{}, http.StatusNotFound, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := newSignedStorage(t, map[string]any{"url": "https://storage.local/manifest", "method": "GET", "storage": tc.storage},
				func(*http.Request) *http.Response { return storageResponse(tc.status, "{}", tc.header) })
			got, err := store.ManifestFor("alice").Read(context.Background(), "customers/alice/.manifest.json")
			switch {
			case tc.wantFail:
				if err == nil {
					t.Fatalf("read without a generation succeeded: %+v", got)
				}
			case tc.wantNil:
				if err != nil || got != nil {
					t.Fatalf("got %+v err=%v", got, err)
				}
			default:
				if err != nil || got.Generation != tc.wantGen {
					t.Fatalf("got %+v err=%v", got, err)
				}
			}
		})
	}
}

func TestBrokeredManifestWritesSendTheSignedPreconditionAndReportConflicts(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		wantConflict bool
	}{
		{"accepted", http.StatusOK, false},
		{"precondition failed", http.StatusPreconditionFailed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, s := newSignedStorage(t, map[string]any{
				"url": "https://storage.local/manifest?X-Goog-Signature=sig", "method": "PUT", "storage": "s3",
				"requiredHeaders": map[string]string{"If-Match": `"etag-1"`},
			}, func(*http.Request) *http.Response { return storageResponse(tc.status, "", nil) })
			err := store.ManifestFor("alice").Write(context.Background(), "customers/alice/.manifest.json", "{}", `"etag-1"`)
			var conflict *ManifestGenerationConflictError
			if errors.As(err, &conflict) != tc.wantConflict || !tc.wantConflict && err != nil {
				t.Fatalf("err=%v", err)
			}
			if len(s.broker) != 1 || !strings.Contains(s.broker[0], `"ifGenerationMatch":"\"etag-1\""`) || !strings.Contains(s.broker[0], `"size":2`) {
				t.Fatalf("broker %v", s.broker)
			}
			if len(s.storage) != 1 || s.storage[0].Header.Get("If-Match") != `"etag-1"` || s.bodies[0] != "{}" {
				t.Fatalf("storage %+v", s.storage)
			}
		})
	}
}

type concurrentUploadBlobStore struct {
	active        atomic.Int32
	maxConcurrent atomic.Int32
	uploaded      atomic.Int32
	failName      string
	release       chan struct{}
	twoInFlight   chan struct{}
	onceTwo       sync.Once
}

func (c *concurrentUploadBlobStore) ManifestFor(string) ManifestStore { return nil }

func (c *concurrentUploadBlobStore) Download(context.Context, string, string, string, string, int64) error {
	return nil
}

func (c *concurrentUploadBlobStore) Upload(_ context.Context, _, relPath, _, _, _ string, _ int64) error {
	cur := c.active.Add(1)
	for {
		prev := c.maxConcurrent.Load()
		if cur <= prev || c.maxConcurrent.CompareAndSwap(prev, cur) {
			break
		}
	}
	if cur >= 2 {
		c.onceTwo.Do(func() { close(c.twoInFlight) })
	}
	select {
	case <-c.release:
	case <-time.After(2 * time.Second):
	}
	c.active.Add(-1)
	if relPath == c.failName {
		return errors.New("upload rejected")
	}
	c.uploaded.Add(1)
	return nil
}

func TestRunUploadsParallelizesWithBoundedConcurrency(t *testing.T) {
	blobsDir := t.TempDir()
	queue := make([]string, 0, 15)
	for i := 0; i < 15; i++ {
		name := filepath.Join("dir", string(rune('a'+i))+".png")
		full := filepath.Join(blobsDir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("payload"), 0o600); err != nil {
			t.Fatal(err)
		}
		queue = append(queue, filepath.ToSlash(name))
	}

	store := &concurrentUploadBlobStore{
		failName:    "dir/c.png",
		release:     make(chan struct{}),
		twoInFlight: make(chan struct{}),
	}
	go func() {
		select {
		case <-store.twoInFlight:
		case <-time.After(2 * time.Second):
		}
		close(store.release)
	}()

	count, failures, recorded := runUploads(context.Background(), "alice", blobsDir, queue, store, func(string) {})
	if count != 14 || len(recorded) != 14 || len(failures) != 1 {
		t.Fatalf("count=%d recorded=%d failures=%v", count, len(recorded), failures)
	}
	if peak := store.maxConcurrent.Load(); peak < 2 || peak > blobSyncMaxConcurrent {
		t.Fatalf("expected bounded concurrency in [2,%d], got %d", blobSyncMaxConcurrent, peak)
	}
}
