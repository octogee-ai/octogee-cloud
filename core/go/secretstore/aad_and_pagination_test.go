package secretstore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGCPSecretManagerPaginationAndIAMConflictRetry(t *testing.T) {
	ctx := context.Background()
	var destroyed, disabled []string
	iamGetCount := 0
	iamSetCount := 0

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/secrets/paged/versions/latest:access"):
			b64 := base64.StdEncoding.EncodeToString([]byte("keep-val"))
			_, _ = io.WriteString(rec, `{"payload":{"data":"`+b64+`"}}`)
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/secrets/paged/versions"):
			switch req.URL.Query().Get("pageToken") {
			case "":
				_, _ = io.WriteString(rec, `{"versions":[{"name":"projects/proj-a/secrets/paged/versions/1","state":"ENABLED"},{"name":"projects/proj-a/secrets/paged/versions/2","state":"ENABLED"}],"nextPageToken":"p2"}`)
			case "p2":
				_, _ = io.WriteString(rec, `{"versions":[{"name":"projects/proj-a/secrets/paged/versions/101","state":"ENABLED"},{"name":"projects/proj-a/secrets/paged/versions/102","state":"ENABLED"}],"nextPageToken":"p3"}`)
			case "p3":
				_, _ = io.WriteString(rec, `{"versions":[{"name":"projects/proj-a/secrets/paged/versions/103","state":"ENABLED"}]}`)
			default:
				t.Fatalf("unexpected pageToken %q", req.URL.Query().Get("pageToken"))
			}
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, ":destroy"):
			destroyed = append(destroyed, strings.TrimSuffix(req.URL.Path, ":destroy"))
			_, _ = io.WriteString(rec, `{}`)
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, ":disable"):
			disabled = append(disabled, strings.TrimSuffix(req.URL.Path, ":disable"))
			_, _ = io.WriteString(rec, `{}`)
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/secrets"):
			rec.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(rec, `{"error":{"code":409}}`)
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, ":getIamPolicy"):
			if req.URL.Query().Get("options.requestedPolicyVersion") != "3" {
				t.Fatalf("missing requestedPolicyVersion=3: %s", req.URL.RawQuery)
			}
			iamGetCount++
			_, _ = io.WriteString(rec, `{"version":3,"etag":"etag-v`+string(rune('0'+iamGetCount))+`","bindings":[{"role":"roles/secretmanager.secretAccessor","members":["serviceAccount:cond@example.iam.gserviceaccount.com"],"condition":{"title":"temp","expression":"true"}}]}`)
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, ":setIamPolicy"):
			iamSetCount++
			var payload map[string]any
			_ = json.NewDecoder(req.Body).Decode(&payload)
			pol, _ := payload["policy"].(map[string]any)
			if pol["version"] != float64(3) {
				t.Fatalf("expected setIamPolicy version=3, got %v", pol["version"])
			}
			if iamSetCount == 1 {
				rec.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(rec, `{"error":{"code":409,"message":"etag mismatch"}}`)
				return rec.Result(), nil
			}
			if iamSetCount == 2 {
				rec.WriteHeader(http.StatusPreconditionFailed)
				_, _ = io.WriteString(rec, `{"error":{"code":412,"message":"precondition failed"}}`)
				return rec.Result(), nil
			}
			bindings, _ := pol["bindings"].([]any)
			if len(bindings) != 4 {
				t.Fatalf("expected conditional binding preserved alongside 3 unconditional bindings, got %+v", bindings)
			}
			_, _ = io.WriteString(rec, `{}`)
		default:
			_, _ = io.WriteString(rec, `{}`)
		}
		return rec.Result(), nil
	})

	store := NewGCPSecretManagerStore(GCPSecretManagerOptions{
		ProjectID:     "proj-a",
		BaseURL:       "https://secretmanager.example/v1",
		HTTPClient:    &http.Client{Transport: rt},
		TokenProvider: func(context.Context) (string, error) { return "tok", nil },
	})

	res, err := store.AddSecretVersionKeepingLatest(ctx, "paged", "keep-val")
	if err != nil {
		t.Fatalf("AddSecretVersionKeepingLatest: %v", err)
	}
	if res.Destroyed != 4 || len(destroyed) != 4 {
		t.Fatalf("expected 4 superseded versions destroyed across 3 pages (keeping v103), got res=%+v destroyed=%v", res, destroyed)
	}
	for _, d := range destroyed {
		if strings.HasSuffix(d, "/versions/103") {
			t.Fatalf("newest version 103 across pages must not be destroyed: %v", destroyed)
		}
	}

	disCount, err := store.ArchiveSecret(ctx, "paged")
	if err != nil || disCount != 5 || len(disabled) != 5 {
		t.Fatalf("expected ArchiveSecret to disable all 5 versions across 3 pages, got count=%d disabled=%v err=%v", disCount, disabled, err)
	}

	_, created, err := store.ProvisionGatewayAuthSecret(ctx, "gw-race", "gw-race@example.iam.gserviceaccount.com")
	if err != nil || created || iamSetCount != 3 || iamGetCount != 3 {
		t.Fatalf("expected ProvisionGatewayAuthSecret to retry 409 & 412 ETag conflicts: created=%v get=%d set=%d err=%v", created, iamGetCount, iamSetCount, err)
	}
}

func TestPostgresSecretRowBindsPerRecordAADWithV1Fallback(t *testing.T) {
	ctx := context.Background()
	testRootKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	ring, err := NewKeyRing(testRootKey)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := ring.Encryptor(ring.TargetKeyID())
	if err != nil {
		t.Fatal(err)
	}

	ct, err := sealSecretValue(ctx, enc, "byok-alice-openai", 2, "fixture-val-v2")
	if err != nil {
		t.Fatalf("sealSecretValue: %v", err)
	}
	if !strings.HasPrefix(ct, "aes256gcm:v2:") {
		t.Fatalf("expected sealSecretValue to bind AAD with aes256gcm:v2: envelope, got %q", ct)
	}

	// Opening with matching (name, version) succeeds.
	got, err := openSecretRow(ctx, ring, versionRow{
		name:       "byok-alice-openai",
		version:    2,
		keyID:      ring.TargetKeyID(),
		ciphertext: ct,
		enabled:    true,
	})
	if err != nil || got != "fixture-val-v2" {
		t.Fatalf("openSecretRow matching AAD: got=%q err=%v", got, err)
	}

	// Direct decrypt without runtime_secrets AAD or with swapped secret/version fails AEAD tag check.
	if _, err := enc.Decrypt(ctx, ct, ""); err == nil {
		t.Fatal("expected AAD-bound ciphertext to reject empty AAD")
	}
	if _, err := openSecretRow(ctx, ring, versionRow{
		name:       "byok-bob-openai",
		version:    2,
		keyID:      ring.TargetKeyID(),
		ciphertext: ct,
		enabled:    true,
	}); err == nil {
		t.Fatal("expected AAD-bound ciphertext to reject swapped secret name")
	}

	// Legacy v1 ciphertext (no per-record AAD) still opens transparently via fallback.
	v1Payload, err := enc.Encrypt(ctx, `{"name":"legacy-item","version":1,"value":"fixture-v1"}`, "")
	if err != nil {
		t.Fatalf("Encrypt legacy v1: %v", err)
	}
	gotV1, err := openSecretRow(ctx, ring, versionRow{
		name:       "legacy-item",
		version:    1,
		keyID:      ring.TargetKeyID(),
		ciphertext: v1Payload,
		enabled:    true,
	})
	if err != nil || gotV1 != "fixture-v1" {
		t.Fatalf("expected transparent v1 fallback in openSecretRow, got=%q err=%v", gotV1, err)
	}
}
