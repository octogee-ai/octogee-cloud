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
	"testing/synctest"
	"time"
)

const blobClientTimeout = 300 * time.Millisecond

// blobStreamStores gives each test its own objects behind both stores, on an in-memory network.
func blobStreamStores(t *testing.T) map[string]BlobStreamStore {
	t.Helper()
	var mu sync.Mutex
	objects := map[string][]byte{}
	remote := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	client := &http.Client{Timeout: blobClientTimeout, Transport: remote.Client().Transport}
	gcs, err := NewGCSBlobStore(GCSClientOptions{Bucket: "bucket", StorageAPIBaseURL: remote.URL, UploadAPIBaseURL: remote.URL, HTTPClient: client, TokenProvider: func(context.Context) (string, error) { return "fixture", nil }})
	if err != nil {
		t.Fatal(err)
	}
	s3, err := NewS3BlobStore(S3BlobStoreOptions{Endpoint: remote.URL, Bucket: "exports", WorkspaceBucket: "workspace", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]BlobStreamStore{"gcs": gcs, "s3": s3}
}

func TestBlobStreamsRoundTripWithoutPartialObjects(t *testing.T) {
	payload := make([]byte, 4<<20)
	_, _ = rand.Read(payload)
	size := int64(len(payload))
	for _, name := range []string{"gcs", "s3"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, store := t.Context(), blobStreamStores(t)[name]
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

				var parts [][]byte
				for i := range 6 {
					parts = append(parts, payload[int64(i)*size/6:int64(i+1)*size/6])
				}
				slow := &pacedReader{parts: parts, pause: blobClientTimeout / 2}
				if err := store.SaveStream(ctx, "agent-imports/u1/slow/export.json", slow, size, "application/json", "0"); err != nil {
					t.Fatal("slow upload cut off by the client timeout", err)
				}
				body, _, err = store.OpenStream(ctx, "agent-imports/u1/slow/export.json")
				if err != nil {
					t.Fatal(err)
				}
				defer body.Close()
				var read bytes.Buffer
				for {
					_, err := io.CopyN(&read, body, size/6+1)
					if err != nil {
						if err != io.EOF {
							t.Fatal("slow download cut off by the client timeout", err)
						}
						break
					}
					time.Sleep(blobClientTimeout / 2)
				}
				if !bytes.Equal(read.Bytes(), payload) {
					t.Fatal("slow round trip changed the object")
				}

				stalled, cancel := context.WithCancel(ctx)
				time.AfterFunc(blobClientTimeout/4, cancel)
				if err := store.SaveStream(stalled, "agent-imports/u1/stalled/export.json", io.MultiReader(bytes.NewReader(payload[:1024]), stalledBody{stalled}), 2048, "application/json", "0"); err == nil {
					t.Fatal("stalled upload outlived its request")
				} else if !errors.Is(err, context.Canceled) {
					t.Fatal("stalled upload failed for another reason", err)
				}
			})
		})
	}
}

type pacedReader struct {
	parts [][]byte
	pause time.Duration
}

func (p *pacedReader) Read(b []byte) (int, error) {
	for len(p.parts) > 0 && len(p.parts[0]) == 0 {
		p.parts = p.parts[1:]
		if len(p.parts) > 0 {
			time.Sleep(p.pause)
		}
	}
	if len(p.parts) == 0 {
		return 0, io.EOF
	}
	n := copy(b, p.parts[0])
	p.parts[0] = p.parts[0][n:]
	return n, nil
}

type stalledBody struct{ ctx context.Context }

func (s stalledBody) Read([]byte) (int, error) {
	<-s.ctx.Done()
	return 0, s.ctx.Err()
}
