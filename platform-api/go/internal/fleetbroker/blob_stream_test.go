package fleetbroker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
)

func TestBlobStreamsRoundTripWithoutPartialObjects(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := "s3:" + strings.TrimPrefix(r.URL.Path, "/exports/")
		if r.Method == http.MethodPost {
			key = "gcs:" + r.URL.Query().Get("name")
		} else if strings.HasPrefix(r.URL.Path, "/b/bucket/o/") {
			key = "gcs:" + strings.TrimPrefix(r.URL.Path, "/b/bucket/o/")
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			data, ok := objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
			return
		}
		if r.ContentLength < 0 {
			w.WriteHeader(http.StatusLengthRequired)
			return
		}
		data, err := io.ReadAll(r.Body)
		sum := sha256.Sum256(data)
		if hash := r.Header.Get("X-Amz-Content-Sha256"); err != nil || int64(len(data)) != r.ContentLength || hash != "" && hash != "UNSIGNED-PAYLOAD" && hash != hex.EncodeToString(sum[:]) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, exists := objects[key]; exists && (r.URL.Query().Get("ifGenerationMatch") == "0" || r.Header.Get("If-None-Match") == "*") {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		objects[key] = data
	}))
	defer remote.Close()
	gcs, err := NewGCSBlobStore(GCSClientOptions{Bucket: "bucket", StorageAPIBaseURL: remote.URL, UploadAPIBaseURL: remote.URL, HTTPClient: remote.Client(), TokenProvider: func(context.Context) (string, error) { return "fixture", nil }})
	if err != nil {
		t.Fatal(err)
	}
	s3, err := NewS3BlobStore(S3BlobStoreOptions{Endpoint: remote.URL, Bucket: "exports", WorkspaceBucket: "workspace", HTTPClient: remote.Client()})
	if err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 4<<20)
	_, _ = rand.Read(payload)
	size := int64(len(payload))
	for name, store := range map[string]BlobStreamStore{"gcs": gcs, "s3": s3} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if _, _, err := store.OpenStream(ctx, "agent-imports/u1/x/export.json"); !errors.Is(err, ErrBlobNotFound) {
				t.Fatal(err)
			}
			broken := io.MultiReader(bytes.NewReader(payload[:size/2]), iotest.ErrReader(errors.New("source closed")))
			if err := store.SaveStream(ctx, "agent-imports/u1/x/export.json", broken, size, "application/json", "0"); err == nil {
				t.Fatal("interrupted upload reported success")
			}
			if _, _, err := store.OpenStream(ctx, "agent-imports/u1/x/export.json"); !errors.Is(err, ErrBlobNotFound) {
				t.Fatal("interrupted upload left an object", err)
			}
			if err := store.SaveStream(ctx, "agent-imports/u1/x/export.json", iotest.HalfReader(bytes.NewReader(payload)), size, "application/json", "0"); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveStream(ctx, "agent-imports/u1/x/export.json", bytes.NewReader(payload), size, "application/json", "0"); !errors.Is(err, ErrBlobPreconditionFailed) {
				t.Fatal("existing object overwritten", err)
			}
			body, n, err := store.OpenStream(ctx, "agent-imports/u1/x/export.json")
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			got, err := io.ReadAll(body)
			if err != nil || n != size || !bytes.Equal(got, payload) {
				t.Fatal("round trip changed the object", err, n, len(got))
			}
		})
	}
}
