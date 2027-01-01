package fleetbroker

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

var signerKey = sync.OnceValues(func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) })

var signedAt = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

// splitSignature returns the URL up to its signature, and the signature.
func splitSignature(t *testing.T, signed *BlobSignedURL, parameter string) (string, []byte) {
	t.Helper()
	unsigned, signature, found := strings.Cut(signed.URL, "&"+parameter+"=")
	raw, err := hex.DecodeString(signature)
	if !found || err != nil {
		t.Fatalf("no hex %s in %s: %v", parameter, signed.URL, err)
	}
	return unsigned, raw
}

func hexSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func TestGCSSignedURLsSignTheRequestTheyAuthorize(t *testing.T) {
	key, err := signerKey()
	if err != nil {
		t.Fatal(err)
	}
	const email = "signer@example.iam.gserviceaccount.com"
	sign := func(text []byte) ([]byte, error) {
		digest := sha256.Sum256(text)
		return rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	}
	iam := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		var body struct{ Payload []byte }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		if r.Method != http.MethodPost || r.URL.String() != "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/"+email+":signBlob" || r.Header.Get("Authorization") != "Bearer access-tok" {
			return nil, errors.New("unexpected signBlob request")
		}
		signature, err := sign(body.Payload)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"signedBlob":"` + base64.StdEncoding.EncodeToString(signature) + `"}`))}, nil
	})}
	stores := map[string]GCSClientOptions{
		"private key": {PrivateKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))},
		"IAM":         {HTTPClient: iam, TokenProvider: func(context.Context) (string, error) { return "access-tok", nil }},
	}
	length := int64(42)
	const prefix = "X-Goog-Algorithm=GOOG4-RSA-SHA256&X-Goog-Credential=signer%40example.iam.gserviceaccount.com%2F20261213%2Fauto%2Fstorage%2Fgoog4_request&X-Goog-Date=20261213T120000Z&X-Goog-Expires="
	for name, options := range stores {
		options.Bucket, options.ServiceAccount, options.Now = "octogee-blobs", email, func() time.Time { return signedAt }
		store, err := NewGCSBlobStore(options)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name                 string
			input                BlobSignedURLInput
			lifetime             time.Duration
			method, path, query  string
			headers, headerNames string
		}{
			{
				"guarded write",
				BlobSignedURLInput{Action: "write", GCSPath: "customers/alice/workspace/a b+c.png", ContentType: "image/png", ContentMD5: "1B2M2Y8AsgTpgAmY7PhCfg==", ContentLength: &length, IfGenerationMatch: "0"},
				5 * time.Minute, "PUT", "/octogee-blobs/customers/alice/workspace/a%20b%2Bc.png",
				prefix + "300&X-Goog-SignedHeaders=content-length%3Bcontent-md5%3Bcontent-type%3Bhost%3Bx-goog-if-generation-match",
				"content-length:42\ncontent-md5:1B2M2Y8AsgTpgAmY7PhCfg==\ncontent-type:image/png\nhost:storage.googleapis.com\nx-goog-if-generation-match:0\n",
				"content-length;content-md5;content-type;host;x-goog-if-generation-match",
			},
			{
				"read of one generation", BlobSignedURLInput{Action: "read", GCSPath: "customers/alice/readme.md", Generation: "17"},
				time.Second, "GET", "/octogee-blobs/customers/alice/readme.md", prefix + "1&X-Goog-SignedHeaders=host&generation=17",
				"host:storage.googleapis.com\n", "host",
			},
			{
				"already expired", BlobSignedURLInput{Action: "read", GCSPath: "a"},
				0, "GET", "/octogee-blobs/a", prefix + "1&X-Goog-SignedHeaders=host", "host:storage.googleapis.com\n", "host",
			},
			{
				"longest lifetime", BlobSignedURLInput{Action: "read", GCSPath: "a"},
				7 * 24 * time.Hour, "GET", "/octogee-blobs/a", prefix + "604800&X-Goog-SignedHeaders=host", "host:storage.googleapis.com\n", "host",
			},
			{
				"longer than the longest lifetime", BlobSignedURLInput{Action: "read", GCSPath: "a"},
				7*24*time.Hour + time.Second, "GET", "/octogee-blobs/a", prefix + "604800&X-Goog-SignedHeaders=host", "host:storage.googleapis.com\n", "host",
			},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				signed, err := store.SignedURL(t.Context(), tc.input, signedAt.Add(tc.lifetime))
				if err != nil {
					t.Fatal(err)
				}
				unsigned, signature := splitSignature(t, signed, "X-Goog-Signature")
				if want := "https://storage.googleapis.com" + tc.path + "?" + tc.query; unsigned != want || signed.Method != tc.method {
					t.Fatalf("signed %s %s\n    want %s %s", signed.Method, unsigned, tc.method, want)
				}
				request := tc.method + "\n" + tc.path + "\n" + tc.query + "\n" + tc.headers + "\n" + tc.headerNames + "\nUNSIGNED-PAYLOAD"
				digest := sha256.Sum256([]byte("GOOG4-RSA-SHA256\n20261213T120000Z\n20261213/auto/storage/goog4_request\n" + hexSHA256(request)))
				if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature); err != nil {
					t.Fatal("signature covers another request:", err)
				}
			})
		}
	}
}

func TestS3SignedURLsSignTheRequestTheyAuthorize(t *testing.T) {
	store, err := NewS3BlobStore(S3BlobStoreOptions{
		Endpoint: "http://minio:9000", Bucket: "platform-blobs", WorkspaceBucket: "workspace-blobs", Region: "us-east-1",
		AccessKeyID: "minioadmin", SecretAccessKey: "miniosecret", Now: func() time.Time { return signedAt },
	})
	if err != nil {
		t.Fatal(err)
	}
	length := int64(42)
	const prefix = "X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=minioadmin%2F20261213%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261213T120000Z&X-Amz-Expires=300&X-Amz-SignedHeaders="
	for _, tc := range []struct {
		name                 string
		input                BlobSignedURLInput
		method, path, query  string
		headers, headerNames string
	}{
		{
			"first write", BlobSignedURLInput{Action: "write", GCSPath: "customers/alice/workspace/a b.png", ContentType: "image/png", ContentMD5: "1B2M2Y8AsgTpgAmY7PhCfg==", ContentLength: &length, IfGenerationMatch: "0"},
			"PUT", "/workspace-blobs/customers/alice/workspace/a%20b.png", prefix + "content-length%3Bcontent-md5%3Bcontent-type%3Bhost%3Bif-none-match",
			"content-length:42\ncontent-md5:1B2M2Y8AsgTpgAmY7PhCfg==\ncontent-type:image/png\nhost:minio:9000\nif-none-match:*\n",
			"content-length;content-md5;content-type;host;if-none-match",
		},
		{
			"replacement", BlobSignedURLInput{Action: "write", GCSPath: "exports/a.json", IfGenerationMatch: "v7"},
			"PUT", "/platform-blobs/exports/a.json", prefix + "host%3Bif-match", "host:minio:9000\nif-match:v7\n", "host;if-match",
		},
		{
			"read of one version", BlobSignedURLInput{Action: "read", GCSPath: "customers/alice/workspace/notes.md", Generation: "v7"},
			"GET", "/workspace-blobs/customers/alice/workspace/notes.md", prefix + "host&versionId=v7", "host:minio:9000\n", "host",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signed, err := store.SignedURL(t.Context(), tc.input, signedAt.Add(5*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			unsigned, signature := splitSignature(t, signed, "X-Amz-Signature")
			if want := "http://minio:9000" + tc.path + "?" + tc.query; unsigned != want || signed.Method != tc.method {
				t.Fatalf("signed %s %s\n    want %s %s", signed.Method, unsigned, tc.method, want)
			}
			request := tc.method + "\n" + tc.path + "\n" + tc.query + "\n" + tc.headers + "\n" + tc.headerNames + "\nUNSIGNED-PAYLOAD"
			want := []byte("AWS4miniosecret")
			for _, part := range []string{"20261213", "us-east-1", "s3", "aws4_request", "AWS4-HMAC-SHA256\n20261213T120000Z\n20261213/us-east-1/s3/aws4_request\n" + hexSHA256(request)} {
				mac := hmac.New(sha256.New, want)
				mac.Write([]byte(part))
				want = mac.Sum(nil)
			}
			if !hmac.Equal(signature, want) {
				t.Fatal("signature covers another request")
			}
		})
	}
}
