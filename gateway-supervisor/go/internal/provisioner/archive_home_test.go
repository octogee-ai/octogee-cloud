package provisioner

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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/homearchive"
)

func TestArchiveHomeEndpointAuthAndRoundTrip(t *testing.T) {
	homeDir := t.TempDir()
	openclawDir := filepath.Join(homeDir, ".openclaw")
	if err := os.MkdirAll(filepath.Join(openclawDir, "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "notes.txt"), []byte("hello warm pool"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(openclawDir, "secrets", "ephemeral-token"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(openclawDir, "prestop-finished"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(homeDir, ".cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".cache", "tmp.bin"), []byte("cache"), 0o600); err != nil {
		t.Fatal(err)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(pub)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	var uploaded []byte
	var gotPutURL string
	uploadClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPut {
				return &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			gotPutURL = r.URL.String()
			data, readErr := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if readErr != nil {
				return nil, readErr
			}
			uploaded = data
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
	}

	handler := NewHTTPHandler(ServerOptions{
		GatewayID:          "gw-snap-1",
		OpenClawDir:        openclawDir,
		PublicKey:          pubPEM,
		InternalServiceKey: "internal-secret",
		LookupEnv: func(k string) string {
			if k == "HOME" {
				return homeDir
			}
			return ""
		},
		SleepLifecycle: &SleepLifecycleOptions{
			HTTPClient: uploadClient,
		},
	})

	reqPayload := `{"putUrl":"https://storage.googleapis.com/bucket/gw-snap-1.tar.zst?sig=abc","gatewayId":"gw-snap-1","epoch":42}`

	// 1. Unsigned request must be rejected with 401.
	unsignedReq := httptest.NewRequest(http.MethodPost, ArchiveHomePath, strings.NewReader(reqPayload))
	unsignedRec := httptest.NewRecorder()
	handler.ServeHTTP(unsignedRec, unsignedReq)
	if unsignedRec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned status = %d, want 401", unsignedRec.Code)
	}

	// 2. Bad signature must be rejected with 401.
	badSigReq := httptest.NewRequest(http.MethodPost, ArchiveHomePath, strings.NewReader(reqPayload))
	badSigReq.Header.Set(SignatureHeader, SignFleetHTTPRequest(priv, FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    ArchiveHomePath,
		JobID:   ArchiveHomeJobID(99, "gw-snap-1"), // wrong epoch
		RawBody: reqPayload,
	}, time.Now().UnixMilli()))
	badSigRec := httptest.NewRecorder()
	handler.ServeHTTP(badSigRec, badSigReq)
	if badSigRec.Code != http.StatusUnauthorized {
		t.Fatalf("bad sig status = %d, want 401", badSigRec.Code)
	}

	// 3. Mismatched gatewayId must be rejected with 400.
	wrongGWPayload := `{"putUrl":"https://storage.googleapis.com/bucket/x.tar.zst","gatewayId":"gw-other","epoch":42}`
	wrongGWReq := httptest.NewRequest(http.MethodPost, ArchiveHomePath, strings.NewReader(wrongGWPayload))
	wrongGWReq.Header.Set(SignatureHeader, SignFleetHTTPRequest(priv, FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    ArchiveHomePath,
		JobID:   ArchiveHomeJobID(42, "gw-other"),
		RawBody: wrongGWPayload,
	}, time.Now().UnixMilli()))
	wrongGWRec := httptest.NewRecorder()
	handler.ServeHTTP(wrongGWRec, wrongGWReq)
	if wrongGWRec.Code != http.StatusBadRequest {
		t.Fatalf("wrong gateway status = %d, want 400", wrongGWRec.Code)
	}

	// 4. Properly signed request streams tar.zst and returns ok + sizeBytes + sha256.
	signedReq := httptest.NewRequest(http.MethodPost, ArchiveHomePath, strings.NewReader(reqPayload))
	signedReq.Header.Set(SignatureHeader, SignFleetHTTPRequest(priv, FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    ArchiveHomePath,
		JobID:   ArchiveHomeJobID(42, "gw-snap-1"),
		RawBody: reqPayload,
	}, time.Now().UnixMilli()))
	signedRec := httptest.NewRecorder()
	handler.ServeHTTP(signedRec, signedReq)
	if signedRec.Code != http.StatusOK {
		t.Fatalf("signed archive-home status = %d, body = %s", signedRec.Code, signedRec.Body.String())
	}

	var resp ArchiveHomeResponse
	if err := json.Unmarshal(signedRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.OK || resp.SizeBytes != int64(len(uploaded)) || resp.SizeBytes == 0 {
		t.Fatalf("unexpected response: %+v uploadedLen=%d", resp, len(uploaded))
	}
	sum := sha256.Sum256(uploaded)
	if resp.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha256 mismatch: got %q want %q", resp.SHA256, hex.EncodeToString(sum[:]))
	}
	if gotPutURL != "https://storage.googleapis.com/bucket/gw-snap-1.tar.zst?sig=abc" {
		t.Fatalf("unexpected putUrl: %q", gotPutURL)
	}

	// Verify the uploaded tar.zst extracts cleanly with expected exclusions.
	dst := t.TempDir()
	if err := homearchive.ExtractHomeArchive(context.Background(), bytes.NewReader(uploaded), dst); err != nil {
		t.Fatalf("extract uploaded archive: %v", err)
	}
	gotNotes, err := os.ReadFile(filepath.Join(dst, "notes.txt"))
	if err != nil || string(gotNotes) != "hello warm pool" {
		t.Fatalf("restored notes.txt = %q, err=%v", string(gotNotes), err)
	}
	if _, err := os.Lstat(filepath.Join(dst, ".openclaw", "secrets", "ephemeral-token")); !os.IsNotExist(err) {
		t.Fatal("expected .openclaw/secrets/ephemeral-token excluded")
	}
	if _, err := os.Lstat(filepath.Join(dst, ".openclaw", "prestop-finished")); !os.IsNotExist(err) {
		t.Fatal("expected .openclaw/prestop-finished excluded")
	}
	if _, err := os.Lstat(filepath.Join(dst, ".cache", "tmp.bin")); !os.IsNotExist(err) {
		t.Fatal("expected .cache/tmp.bin excluded")
	}
}

func TestArchiveHomeTrailingSlashAndEpochValidation(t *testing.T) {
	gotHome := resolveArchiveHomeDir(ServerOptions{OpenClawDir: "/home/node/.openclaw/"}, func(string) string { return "" })
	if gotHome != "/home/node" {
		t.Fatalf("resolveArchiveHomeDir trailing slash = %q, want /home/node", gotHome)
	}

	homeDir := t.TempDir()
	openclawDir := filepath.Join(homeDir, ".openclaw")
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "data.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	uploadClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
	}
	handler := NewHTTPHandler(ServerOptions{
		GatewayID:          "gw-epoch-1",
		OpenClawDir:        openclawDir,
		InternalServiceKey: "internal-secret",
		LookupEnv: func(k string) string {
			if k == "HOME" {
				return homeDir
			}
			return ""
		},
		SleepLifecycle: &SleepLifecycleOptions{HTTPClient: uploadClient},
	})

	for _, body := range []string{
		`{"putUrl":"https://storage.googleapis.com/bucket/x.tar.zst","gatewayId":"gw-epoch-1"}`,
		`{"putUrl":"https://storage.googleapis.com/bucket/x.tar.zst","gatewayId":"gw-epoch-1","epoch":null}`,
		`{"putUrl":"https://storage.googleapis.com/bucket/x.tar.zst","gatewayId":"gw-epoch-1","epoch":-1}`,
	} {
		req := httptest.NewRequest(http.MethodPost, ArchiveHomePath, strings.NewReader(body))
		req.Header.Set(InternalServiceKeyHeader, "internal-secret")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body=%s status=%d, want 400", body, rec.Code)
		}
	}

	zeroReq := httptest.NewRequest(http.MethodPost, ArchiveHomePath, strings.NewReader(`{"putUrl":"https://storage.googleapis.com/bucket/x.tar.zst","gatewayId":"gw-epoch-1","epoch":0}`))
	zeroReq.Header.Set(InternalServiceKeyHeader, "internal-secret")
	zeroRec := httptest.NewRecorder()
	handler.ServeHTTP(zeroRec, zeroReq)
	if zeroRec.Code != http.StatusOK {
		t.Fatalf("explicit epoch 0 status=%d body=%s, want 200", zeroRec.Code, zeroRec.Body.String())
	}
}
