package secretstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	goldenB64Key       = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	goldenPrevB64Key   = "HyAeHRwbGhoZGBcWFRQTEhEQDw4NDAsKCQgHBgUEAwI="
	goldenKeyID        = "630dcd2966c4336691125448bbb25b4ff412a49c732db2c8abc1b8581bd710dd"
	goldenNodeCipherV1 = "aes256gcm:v1:oKGio6SlpqeoqaqriRFJ3h4rDnTIEZH20J8rh506EkworiCFQAHl/ncbs61SgHtm98UxBfNgBLxOh1d3sxoymo0YcU5s/3b7fVf1yGVm"
	goldenNodeCipherV2 = "aes256gcm:v2:oKGio6SlpqeoqaqrAqkEaS9QhJm3YH07tJBs/5Z9Dl4qpWPTTxHouGIU7aYJ1g=="
)

func TestEncryptorGoldenVectorsAndRotation(t *testing.T) {
	ctx := context.Background()

	keyID, err := KeyID(goldenB64Key)
	if err != nil {
		t.Fatalf("KeyID: %v", err)
	}
	if keyID != goldenKeyID {
		t.Fatalf("KeyID mismatch: got %s want %s", keyID, goldenKeyID)
	}

	enc, err := NewRootKeyEncryptor(goldenB64Key)
	if err != nil {
		t.Fatalf("NewRootKeyEncryptor: %v", err)
	}

	plainV1, err := enc.Decrypt(ctx, goldenNodeCipherV1, "")
	if err != nil {
		t.Fatalf("Decrypt golden v1: %v", err)
	}
	wantV1 := `{"name":"db-pass","version":1,"value":"s3cr3t-v1"}`
	if plainV1 != wantV1 {
		t.Fatalf("v1 plaintext mismatch: got %q want %q", plainV1, wantV1)
	}

	openedV1WithCtx, err := enc.Open(ctx, goldenNodeCipherV1, "user_secrets:u1:mattermost")
	if err != nil {
		t.Fatalf("Open golden v1 with ctx: %v", err)
	}
	if !openedV1WithCtx.Stale || openedV1WithCtx.Plaintext != wantV1 {
		t.Fatalf("expected stale=true for v1 opened with ctx, got %+v", openedV1WithCtx)
	}

	secCtx, err := SecretEncryptionContext("user_secrets", "u1", "mattermost")
	if err != nil {
		t.Fatalf("SecretEncryptionContext: %v", err)
	}
	openedV2, err := enc.Open(ctx, goldenNodeCipherV2, secCtx)
	if err != nil {
		t.Fatalf("Open golden v2: %v", err)
	}
	if openedV2.Stale || openedV2.Plaintext != "personal-token-xyz" {
		t.Fatalf("unexpected v2 open: %+v", openedV2)
	}

	if _, err := enc.Open(ctx, goldenNodeCipherV2, ""); err == nil {
		t.Fatalf("expected error opening v2 without context")
	}
	if _, err := enc.Open(ctx, goldenNodeCipherV2, "user_secrets:u1:other"); err == nil {
		t.Fatalf("expected error opening v2 with wrong context")
	}

	goV2, err := enc.Encrypt(ctx, "roundtrip-secret", secCtx)
	if err != nil {
		t.Fatalf("Encrypt v2: %v", err)
	}
	if !strings.HasPrefix(goV2, "aes256gcm:v2:") {
		t.Fatalf("expected v2 prefix, got %q", goV2)
	}
	decGoV2, err := enc.Decrypt(ctx, goV2, secCtx)
	if err != nil || decGoV2 != "roundtrip-secret" {
		t.Fatalf("roundtrip v2 failed: %q err=%v", decGoV2, err)
	}

	rotatedEnc, err := NewRootKeyEncryptor(goldenPrevB64Key, goldenB64Key)
	if err != nil {
		t.Fatalf("NewRootKeyEncryptor rotated: %v", err)
	}
	openedRotated, err := rotatedEnc.Open(ctx, goldenNodeCipherV2, secCtx)
	if err != nil {
		t.Fatalf("Open with previous key: %v", err)
	}
	if !openedRotated.Stale || openedRotated.Plaintext != "personal-token-xyz" {
		t.Fatalf("expected stale=true on previous key, got %+v", openedRotated)
	}
}

func TestKeyRing(t *testing.T) {
	ring, err := NewKeyRing(goldenPrevB64Key, goldenB64Key)
	if err != nil {
		t.Fatalf("NewKeyRing: %v", err)
	}
	if _, err := ring.Encryptor(ring.TargetKeyID()); err != nil {
		t.Fatalf("target encryptor missing: %v", err)
	}
	if _, err := ring.Encryptor(goldenKeyID); err != nil {
		t.Fatalf("previous encryptor missing: %v", err)
	}
	if _, err := ring.Encryptor("deadbeef"); err == nil {
		t.Fatalf("expected error for unknown key id")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGCPSecretManagerStore(t *testing.T) {
	ctx := context.Background()
	var calls []string
	var setIamCalled bool

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.Method+" "+req.URL.Path)
		rec := httptest.NewRecorder()
		switch {
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/secrets"):
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `{"name":"projects/proj-a/secrets/s1"}`)
		case req.Method == http.MethodPatch && strings.HasSuffix(req.URL.Path, "/secrets/s1"):
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `{"name":"projects/proj-a/secrets/s1"}`)
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/secrets/s1:addVersion"):
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `{"name":"projects/proj-a/secrets/s1/versions/3"}`)
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/secrets/s1/versions/latest:access"):
			rec.WriteHeader(http.StatusOK)
			b64 := base64.StdEncoding.EncodeToString([]byte("secret-val"))
			_, _ = io.WriteString(rec, `{"payload":{"data":"`+b64+`"}}`)
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/secrets/missing/versions/1:access"):
			rec.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(rec, `{"error":{"code":404}}`)
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/secrets/gateway-auth-token-gw1:getIamPolicy"):
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `{"bindings":[]}`)
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/secrets/gateway-auth-token-gw1:setIamPolicy"):
			setIamCalled = true
			var body struct {
				Policy struct {
					Bindings []struct {
						Role    string   `json:"role"`
						Members []string `json:"members"`
					} `json:"bindings"`
				} `json:"policy"`
			}
			_ = json.NewDecoder(req.Body).Decode(&body)
			if len(body.Policy.Bindings) != 3 {
				t.Fatalf("expected 3 IAM bindings, got %d", len(body.Policy.Bindings))
			}
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `{}`)
		default:
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `{}`)
		}
		return rec.Result(), nil
	})

	store := NewGCPSecretManagerStore(GCPSecretManagerOptions{
		ProjectID:     "proj-a",
		Location:      "us-central1",
		BaseURL:       "https://secretmanager.example/v1",
		HTTPClient:    &http.Client{Transport: rt},
		TokenProvider: func(context.Context) (string, error) { return "tok-123", nil },
	})

	vn, err := store.WriteSecret(ctx, SecretWrite{
		Name:   "s1",
		Value:  "secret-val",
		Labels: map[string]string{"env": "local"},
	})
	if err != nil || vn != "projects/proj-a/secrets/s1/versions/3" {
		t.Fatalf("WriteSecret: vn=%q err=%v", vn, err)
	}

	val, err := store.ReadSecret(ctx, "s1", "latest")
	if err != nil || val != "secret-val" {
		t.Fatalf("ReadSecret: val=%q err=%v", val, err)
	}

	_, err = store.ReadSecret(ctx, "missing", "1")
	if !IsSecretNotFound(err) {
		t.Fatalf("expected SecretNotFoundError, got %v", err)
	}

	secName, created, err := store.ProvisionGatewayAuthSecret(ctx, "gw1", "gw1@example.iam.gserviceaccount.com")
	if err != nil || !created || !setIamCalled || secName != "projects/proj-a/secrets/gateway-auth-token-gw1" {
		t.Fatalf("ProvisionGatewayAuthSecret: name=%q created=%v iam=%v err=%v", secName, created, setIamCalled, err)
	}
}
