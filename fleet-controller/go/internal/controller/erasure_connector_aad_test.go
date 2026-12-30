package controller

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

func TestConnectorGrantAADAndKMSBinding(t *testing.T) {
	ctx := t.Context()
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	enc, err := secretstore.NewRootKeyEncryptor(key)
	if err != nil {
		t.Fatal(err)
	}
	grantCtx, err := secretstore.SecretEncryptionContext("user_secrets", "u1", "connector:google:refresh_token")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Legacy v1 payload still decrypts transparently when grantContext is supplied.
	payloadV1, err := enc.Encrypt(ctx, "legacy-v1-refresh", "")
	if err != nil {
		t.Fatal(err)
	}
	tokV1, err := decryptGrant(ctx, map[string]string{"ENCRYPTION_ROOT_KEY": key}, payloadV1, grantCtx)
	if err != nil || tokV1 != "legacy-v1-refresh" {
		t.Fatalf("v1 decryptGrant: got %q err=%v", tokV1, err)
	}

	// 2. Contextual v2 payload bound to user_secrets:u1:connector:google:refresh_token decrypts (including after root key rotation) and rejects wrong UID.
	payloadV2, err := enc.Encrypt(ctx, "contextual-v2-refresh", grantCtx)
	if err != nil {
		t.Fatal(err)
	}
	nextKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32))
	tokV2, err := decryptGrant(ctx, map[string]string{
		"SECRET_STORE_ROOT_KEY":          nextKey,
		"SECRET_STORE_PREVIOUS_ROOT_KEY": key,
	}, payloadV2, grantCtx)
	if err != nil || tokV2 != "contextual-v2-refresh" {
		t.Fatalf("v2 decryptGrant with rotated key: got %q err=%v", tokV2, err)
	}
	if _, err := decryptGrant(ctx, map[string]string{"ENCRYPTION_ROOT_KEY": key}, payloadV2, "user_secrets:u2:connector:google:refresh_token"); err == nil {
		t.Fatal("expected v2 decryptGrant to reject mismatched UID AAD")
	}

	// 3. Cloud KMS kmsaad:v1: payload forwards additionalAuthenticatedData and rejects missing/wrong AAD.
	const kmsKey = "projects/p1/locations/us-central1/keyRings/r1/cryptoKeys/k1"
	kmsClient := cleanupGoogle{
		client: &http.Client{Transport: erasureTestTransport(func(r *http.Request) (*http.Response, error) {
			var req struct {
				Ciphertext []byte `json:"ciphertext"`
				AAD        []byte `json:"additionalAuthenticatedData"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			if string(req.Ciphertext) != "raw-kms-cipher" || string(req.AAD) != grantCtx {
				return cleanupReply(400, `{"error":"invalid AAD"}`), nil
			}
			plainB64 := base64.StdEncoding.EncodeToString([]byte("kms-bound-grant"))
			return cleanupReply(200, `{"plaintext":"`+plainB64+`"}`), nil
		})},
		tokens: compute.StaticTokenProvider{Token: "fixture"},
	}
	kmsCipher := "kmsaad:v1:" + base64.StdEncoding.EncodeToString([]byte("raw-kms-cipher"))
	kmsTok, err := kmsClient.decryptKMSGrant(ctx, kmsKey, kmsCipher, grantCtx)
	if err != nil || kmsTok != "kms-bound-grant" {
		t.Fatalf("decryptKMSGrant: got %q err=%v", kmsTok, err)
	}
	if _, err := kmsClient.decryptKMSGrant(ctx, kmsKey, kmsCipher, ""); err == nil {
		t.Fatal("expected kmsaad:v1: without grantContext to fail")
	}
	if _, err := kmsClient.decryptKMSGrant(ctx, kmsKey, kmsCipher, "user_secrets:u2:connector:google:refresh_token"); err == nil {
		t.Fatal("expected kmsaad:v1: with wrong UID AAD to fail")
	}

	// 4. Cloud KMS kmsdek:v2: envelope DEK payload decrypts with matching AAD and rejects wrong UID AAD.
	var wrappedDEK []byte
	envelopeClient := cleanupGoogle{
		client: &http.Client{Transport: erasureTestTransport(func(r *http.Request) (*http.Response, error) {
			var req struct {
				Plaintext  []byte `json:"plaintext"`
				Ciphertext []byte `json:"ciphertext"`
				AAD        []byte `json:"additionalAuthenticatedData"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatal(err)
			}
			if string(req.AAD) != "octogee-kms-dek:v2:"+kmsKey {
				return cleanupReply(400, `{"error":"invalid DEK wrap AAD"}`), nil
			}
			switch r.URL.Path {
			case "/v1/" + kmsKey + ":encrypt":
				wrappedDEK = append([]byte("wrapped:"), req.Plaintext...)
				return cleanupReply(200, `{"ciphertext":"`+base64.StdEncoding.EncodeToString(wrappedDEK)+`"}`), nil
			case "/v1/" + kmsKey + ":decrypt":
				if !bytes.HasPrefix(req.Ciphertext, []byte("wrapped:")) {
					return cleanupReply(400, `{"error":"bad wrapped DEK"}`), nil
				}
				rawDEK := bytes.TrimPrefix(req.Ciphertext, []byte("wrapped:"))
				return cleanupReply(200, `{"plaintext":"`+base64.StdEncoding.EncodeToString(rawDEK)+`"}`), nil
			default:
				return cleanupReply(404, `{}`), nil
			}
		})},
		tokens: compute.StaticTokenProvider{Token: "fixture"},
	}
	kmsEnc, err := secretstore.NewCloudKMSEncryptorWithOptions(kmsKey, secretstore.CloudKMSOptions{
		HTTPClient:    envelopeClient.client,
		TokenProvider: envelopeClient.tokens.AccessToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	envelopeCipher, err := kmsEnc.Encrypt(ctx, "kms-envelope-dek-grant", grantCtx)
	if err != nil {
		t.Fatal(err)
	}
	gotEnvelope, err := envelopeClient.decryptKMSGrant(ctx, kmsKey, envelopeCipher, grantCtx)
	if err != nil || gotEnvelope != "kms-envelope-dek-grant" {
		t.Fatalf("decryptKMSGrant(kmsdek:v2): got %q err=%v", gotEnvelope, err)
	}
	if _, err := envelopeClient.decryptKMSGrant(ctx, kmsKey, envelopeCipher, "user_secrets:u2:connector:google:refresh_token"); err == nil {
		t.Fatal("expected kmsdek:v2: with wrong UID AAD to fail")
	}
}
