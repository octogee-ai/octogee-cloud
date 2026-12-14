package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/brokers"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type hashingResponse struct {
	header http.Header
	code   int
	sum    hash.Hash
	n      int64
}

func (h *hashingResponse) Header() http.Header  { return h.header }
func (h *hashingResponse) WriteHeader(code int) { h.code = code }
func (h *hashingResponse) Write(b []byte) (int, error) {
	if h.code == 0 {
		h.code = 200
	}
	h.n += int64(len(b))
	return h.sum.Write(b)
}

type deadlineResponse struct {
	http.ResponseWriter
	read, write *time.Time
}

func (d deadlineResponse) SetReadDeadline(t time.Time) error  { *d.read = t; return nil }
func (d deadlineResponse) SetWriteDeadline(t time.Time) error { *d.write = t; return nil }

func allocatedDuring(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestPostgresAgentExportSnapshotStreams(t *testing.T) {
	s := newTransferStore(t)
	dir := t.TempDir()
	gcs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			final := filepath.Join(dir, strings.ReplaceAll(r.URL.Query().Get("name"), "/", "_"))
			if _, err := os.Stat(final); err == nil && r.URL.Query().Get("ifGenerationMatch") == "0" {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			tmp, err := os.CreateTemp(dir, "upload-")
			if err != nil {
				t.Error(err)
				return
			}
			n, err := io.Copy(tmp, r.Body)
			tmp.Close()
			if err != nil || n != r.ContentLength {
				os.Remove(tmp.Name())
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := os.Rename(tmp.Name(), final); err != nil {
				t.Error(err)
			}
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/b/bucket/o/")
		path := filepath.Join(dir, strings.ReplaceAll(key, "/", "_"))
		info, err := os.Stat(path)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("alt") != "media" {
			fmt.Fprintf(w, `{"generation":"1","size":"%d"}`, info.Size())
			return
		}
		http.ServeFile(w, r, path)
	}))
	defer gcs.Close()
	blobs, err := fleetbroker.NewGCSBlobStore(fleetbroker.GCSClientOptions{Bucket: "bucket", StorageAPIBaseURL: gcs.URL, UploadAPIBaseURL: gcs.URL, HTTPClient: gcs.Client(), TokenProvider: func(context.Context) (string, error) { return "fixture", nil }})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	h := brokers.NewAgentImportBrokerHandler(brokers.AgentImportDeps{DB: s, Store: &agentImportStoreAdapter{store: s}, Blobs: blobs, Now: func() time.Time { return now }, Features: publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider([]publicroutes.FeatureFlagKey{publicroutes.FlagAgentExport}), time.Second, nil)})
	bound := middleware.WithAuthUser(middleware.WithBoundTenant(t.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: transferGateway, OwnerUID: transferUID}), middleware.AuthUser{UID: transferUID, WorkspaceSlug: transferSlug})
	var readDeadline, writeDeadline time.Time
	send := func(w http.ResponseWriter, method, path, contentType string, body io.Reader, size int64) {
		r := httptest.NewRequest(method, path, body).WithContext(bound)
		r.ContentLength = size
		r.Header.Set("Content-Type", contentType)
		readDeadline, writeDeadline = time.Time{}, time.Time{}
		h.ServeHTTP(deadlineResponse{w, &readDeadline, &writeDeadline}, r)
	}
	bounded := func() bool {
		limit := time.Now().Add(10 * time.Minute)
		return readDeadline.After(time.Now()) && readDeadline.Before(limit) && writeDeadline.After(time.Now()) && writeDeadline.Before(limit)
	}
	sendJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		send(w, method, path, "application/json", bytes.NewReader(raw), int64(len(raw)))
		return w
	}
	var source map[string]any
	if err := json.Unmarshal(sendJSON("POST", "/exports/authorize", map[string]any{"agentId": transferAgent}).Body.Bytes(), &source); err != nil {
		t.Fatal(err)
	}
	export := map[string]any{"id": "export-large", "kind": "authored-agent-export", "uid": transferUID, "slug": transferSlug, "gatewayId": transferGateway, "source": source, "destination": map[string]any{"owner": "org", "repo": "sandbox"}, "changes": []any{}, "sourceDigest": "fixture", "assetIdentity": "fixture", "createdAt": now.Format(time.RFC3339)}
	approval, _ := json.Marshal(export)
	export["approvalHash"] = fmt.Sprintf("%x", sha256.Sum256(approval))
	export["updatedAt"], export["status"] = export["createdAt"], "previewed"
	if w := sendJSON("PUT", "/exports/records/export-large", export); w.Code != 204 {
		t.Fatal(w.Code, w.Body.String())
	}
	const snap = "/exports/snapshots/export-large"
	get := func() *hashingResponse {
		w := &hashingResponse{header: http.Header{}, sum: sha256.New()}
		send(w, "GET", snap, "", nil, 0)
		return w
	}

	oversize := httptest.NewRecorder()
	send(oversize, "PUT", snap, "application/octet-stream", iotest.ErrReader(errors.New("oversize body was read")), server.HugeExportBodyBytes+1)
	if oversize.Code != 409 || !strings.Contains(oversize.Body.String(), "export_not_available") {
		t.Fatal("oversize snapshot accepted", oversize.Code, oversize.Body.String())
	}

	payload := make([]byte, 16<<20)
	_, _ = rand.Read(payload)
	size := int64(len(payload))
	interrupted := httptest.NewRecorder()
	send(interrupted, "PUT", snap, "application/octet-stream", io.MultiReader(bytes.NewReader(payload[:size/2]), iotest.ErrReader(io.ErrUnexpectedEOF)), size)
	if interrupted.Code != 409 || get().code != 404 {
		t.Fatal("interrupted snapshot stored", interrupted.Code)
	}

	saved := httptest.NewRecorder()
	putAlloc := allocatedDuring(func() { send(saved, "PUT", snap, "application/octet-stream", bytes.NewReader(payload), size) })
	if saved.Code != 204 {
		t.Fatal(saved.Code, saved.Body.String())
	}
	if !bounded() {
		t.Fatal("snapshot upload has no connection deadline", readDeadline, writeDeadline)
	}
	var read *hashingResponse
	getAlloc := allocatedDuring(func() { read = get() })
	if !bounded() {
		t.Fatal("snapshot download has no connection deadline", readDeadline, writeDeadline)
	}
	if want := sha256.Sum256(payload); read.code != 200 || read.n != size || !bytes.Equal(read.sum.Sum(nil), want[:]) || read.header.Get("Content-Length") != fmt.Sprint(size) {
		t.Fatal("snapshot round trip changed the bytes", read.code, read.n)
	}
	if putAlloc > uint64(size/4) || getAlloc > uint64(size/4) {
		t.Fatalf("snapshot transfer buffered the payload: PUT allocated %d and GET %d bytes for %d", putAlloc, getAlloc, size)
	}
	replay := httptest.NewRecorder()
	send(replay, "PUT", snap, "application/octet-stream", bytes.NewReader(payload), size)
	if replay.Code != 409 {
		t.Fatal("stored snapshot replaced", replay.Code)
	}
}
