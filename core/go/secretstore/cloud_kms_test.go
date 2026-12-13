package secretstore

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCloudKMSContract(t *testing.T) {
	const name = "projects/example-test/locations/global/keyRings/platform/cryptoKeys/user-secrets"
	for _, test := range []struct {
		label, aad, openAAD, cipher string
		stale                       bool
	}{
		{"legacy", "", "", "YWJj", false},
		{"rekey", "", "user_secrets:uid:id", "YWJj", true},
		{"contextual", "user_secrets:uid:id", "user_secrets:uid:id", "kmsaad:v1:YWJj", false},
	} {
		t.Run(test.label, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string][]byte
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer fixture" || string(request["additionalAuthenticatedData"]) != test.aad {
					t.Error("incorrect KMS contract")
				}
				switch r.URL.Path {
				case "/v1/" + name + ":encrypt":
					if string(request["plaintext"]) != "test" {
						t.Error("incorrect plaintext")
					}
					w.Write([]byte(`{"ciphertext":"YWJj"}`))
				case "/v1/" + name + ":decrypt":
					if string(request["ciphertext"]) != "abc" {
						t.Error("incorrect ciphertext")
					}
					w.Write([]byte(`{"plaintext":"dGVzdA=="}`))
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer server.Close()
			e, err := NewCloudKMSEncryptor(name)
			if err != nil {
				t.Fatal(err)
			}
			e.(*cloudKMSEncryptor).client = NewGCPSecretManagerStore(GCPSecretManagerOptions{BaseURL: server.URL + "/v1", TokenProvider: func(context.Context) (string, error) { return "fixture", nil }})
			cipher, err := e.Encrypt(t.Context(), "test", test.aad)
			if err != nil || cipher != test.cipher {
				t.Fatalf("envelope mismatch: %v", err)
			}
			result, err := e.Open(t.Context(), cipher, test.openAAD)
			if err != nil || result.Plaintext != "test" || result.Stale != test.stale {
				t.Fatalf("open mismatch: %v", err)
			}
			for _, bad := range []string{"", "kmsaad:v1:YWJj", "bad!", strings.Repeat("?", 8)} {
				if _, err = e.Decrypt(t.Context(), bad, ""); err == nil {
					t.Error("accepted invalid or unbound ciphertext")
				}
			}
		})
	}
}
