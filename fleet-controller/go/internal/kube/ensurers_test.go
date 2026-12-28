package kube

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeSecretAPI struct {
	mu            sync.Mutex
	secrets       map[string]map[string]any
	nextUID       int
	postCount     int
	deleteCount   int
	lastDelOpts   map[string]any
	onFirstGet    func(path string) (overrideNotFound bool)
	onBeforePost  func(path string)
	onBeforeDel   func(path string)
	onBeforeDelRT func(path string)
	nextRVCounter int
}

func newFakeSecretAPI() *fakeSecretAPI {
	return &fakeSecretAPI{secrets: map[string]map[string]any{}}
}

func (f *fakeSecretAPI) roundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodDelete && f.onBeforeDelRT != nil {
		f.onBeforeDelRT(r.URL.Path)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		if f.onFirstGet != nil && f.onFirstGet(r.URL.Path) {
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}
		if doc, ok := f.secrets[r.URL.Path]; ok {
			rec.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(rec).Encode(doc)
			return rec.Result(), nil
		}
		rec.WriteHeader(http.StatusNotFound)
		return rec.Result(), nil

	case http.MethodPost:
		f.postCount++
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		meta, _ := body["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		path := r.URL.Path + "/" + name
		if f.onBeforePost != nil {
			f.onBeforePost(path)
		}
		if _, exists := f.secrets[path]; exists {
			rec.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(rec).Encode(map[string]any{
				"kind":    "Status",
				"status":  "Failure",
				"reason":  "AlreadyExists",
				"message": fmt.Sprintf("secrets %q already exists", name),
			})
			return rec.Result(), nil
		}
		f.nextUID++
		meta["uid"] = fmt.Sprintf("secret-uid-%d", f.nextUID)
		meta["resourceVersion"] = fmt.Sprintf("%d", f.nextUID*10)
		f.secrets[path] = body
		rec.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(rec).Encode(body)
		return rec.Result(), nil

	case http.MethodPatch:
		existing, ok := f.secrets[r.URL.Path]
		if !ok {
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}
		var patch map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &patch)
		exMeta, _ := existing["metadata"].(map[string]any)
		pMeta, _ := patch["metadata"].(map[string]any)
		if wantUID, _ := pMeta["uid"].(string); wantUID != "" && exMeta["uid"] != wantUID {
			rec.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": "Conflict"})
			return rec.Result(), nil
		}
		if wantRV, _ := pMeta["resourceVersion"].(string); wantRV != "" && exMeta["resourceVersion"] != wantRV {
			rec.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": "Conflict"})
			return rec.Result(), nil
		}
		if pAnn, _ := pMeta["annotations"].(map[string]any); pAnn != nil {
			exAnn, _ := exMeta["annotations"].(map[string]any)
			if exAnn == nil {
				exAnn = map[string]any{}
			}
			for k, v := range pAnn {
				if v == nil {
					delete(exAnn, k)
				} else {
					exAnn[k] = v
				}
			}
			exMeta["annotations"] = exAnn
		}
		f.nextRVCounter++
		exMeta["resourceVersion"] = fmt.Sprintf("patch-%d", f.nextRVCounter)
		rec.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(rec).Encode(existing)
		return rec.Result(), nil

	case http.MethodDelete:
		f.deleteCount++
		if f.onBeforeDel != nil {
			f.onBeforeDel(r.URL.Path)
		}
		var opts map[string]any
		raw, _ := io.ReadAll(r.Body)
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &opts)
		}
		f.lastDelOpts = opts
		existing, ok := f.secrets[r.URL.Path]
		if !ok {
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}
		if pre, _ := opts["preconditions"].(map[string]any); pre != nil {
			meta, _ := existing["metadata"].(map[string]any)
			if wantUID, _ := pre["uid"].(string); wantUID != "" {
				gotUID, _ := meta["uid"].(string)
				if gotUID != wantUID {
					rec.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(rec).Encode(map[string]any{
						"kind":    "Status",
						"status":  "Failure",
						"reason":  "Conflict",
						"message": fmt.Sprintf("UID precondition failed: want %s got %s", wantUID, gotUID),
					})
					return rec.Result(), nil
				}
			}
			if wantRV, _ := pre["resourceVersion"].(string); wantRV != "" {
				gotRV, _ := meta["resourceVersion"].(string)
				if gotRV != wantRV {
					rec.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(rec).Encode(map[string]any{
						"kind":    "Status",
						"status":  "Failure",
						"reason":  "Conflict",
						"message": fmt.Sprintf("resourceVersion precondition failed: want %s got %s", wantRV, gotRV),
					})
					return rec.Result(), nil
				}
			}
		}
		delete(f.secrets, r.URL.Path)
		rec.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(rec).Encode(map[string]any{"kind": "Status", "status": "Success"})
		return rec.Result(), nil

	default:
		rec.WriteHeader(http.StatusMethodNotAllowed)
		return rec.Result(), nil
	}
}

func (f *fakeSecretAPI) ensurer(t *testing.T) *AuthSecretEnsurer {
	t.Helper()
	tr, err := NewRoundTripperTransport("https://kubernetes.default.svc", "tok", stubRoundTripper(f.roundTrip), nil)
	if err != nil {
		t.Fatal(err)
	}
	return &AuthSecretEnsurer{Client: NewClient("gw-ns", tr)}
}

func makeECDSAPEM(t *testing.T) string {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestEnsureGatewayTurnCapabilitySecretRejectsCrossGatewayCollisions(t *testing.T) {
	ctx := context.Background()
	const ns = "gw-ns"

	t.Run("custom secret name collision on initial read", func(t *testing.T) {
		api := newFakeSecretAPI()
		ens := api.ensurer(t)

		pub1, kid1, err := ens.EnsureGatewayTurnCapabilitySecretNamed(ctx, ns, "gw-1", "shared-custom-turn")
		if err != nil || pub1 == "" || kid1 == "" {
			t.Fatalf("gw-1 create failed: pub=%q kid=%q err=%v", pub1, kid1, err)
		}
		postsBefore := api.postCount

		pub2, kid2, err := ens.EnsureGatewayTurnCapabilitySecretNamed(ctx, ns, "gw-2", "shared-custom-turn")
		if err == nil || pub2 != "" || kid2 != "" {
			t.Fatalf("expected ownership mismatch refusal for gw-2, got pub=%q kid=%q err=%v", pub2, kid2, err)
		}
		if !strings.Contains(err.Error(), "gw-1") || !strings.Contains(err.Error(), "gw-2") {
			t.Fatalf("expected error naming both gateways, got: %v", err)
		}
		if api.postCount != postsBefore {
			t.Fatalf("must not attempt Create on ownership collision: postCount %d -> %d", postsBefore, api.postCount)
		}
	})

	t.Run("another gateway default secret name collision on initial read", func(t *testing.T) {
		api := newFakeSecretAPI()
		ens := api.ensurer(t)

		if _, _, err := ens.EnsureGatewayTurnCapabilitySecret(ctx, ns, "gw-1"); err != nil {
			t.Fatalf("gw-1 default create failed: %v", err)
		}
		postsBefore := api.postCount

		_, _, err := ens.EnsureGatewayTurnCapabilitySecretNamed(ctx, ns, "gw-2", DefaultGatewayTurnCapabilitySecretName("gw-1"))
		if err == nil {
			t.Fatal("expected refusal when gw-2 requests gw-1's default secret name")
		}
		if !strings.Contains(err.Error(), "owned by gateway \"gw-1\"") {
			t.Fatalf("unexpected error: %v", err)
		}
		if api.postCount != postsBefore {
			t.Fatalf("must not attempt Create on default-name collision: postCount %d -> %d", postsBefore, api.postCount)
		}
	})

	t.Run("existing secret missing ownership label is rejected", func(t *testing.T) {
		api := newFakeSecretAPI()
		ens := api.ensurer(t)
		// Create a valid secret for gw-1, then strip its ownership label.
		if _, _, err := ens.EnsureGatewayTurnCapabilitySecretNamed(ctx, ns, "gw-1", "unlabeled-secret"); err != nil {
			t.Fatal(err)
		}
		doc := api.secrets["/api/v1/namespaces/"+ns+"/secrets/unlabeled-secret"]
		delete(doc["metadata"].(map[string]any), "labels")
		postsBefore := api.postCount

		_, _, err := ens.EnsureGatewayTurnCapabilitySecretNamed(ctx, ns, "gw-1", "unlabeled-secret")
		if err == nil {
			t.Fatal("expected refusal when ownership label is missing")
		}
		if !strings.Contains(err.Error(), "missing \"octogee.io/gateway-id\" ownership label") {
			t.Fatalf("unexpected error: %v", err)
		}
		if api.postCount != postsBefore {
			t.Fatalf("must not attempt Create when label is missing")
		}
	})

	t.Run("cross-gateway collision on AlreadyExists conflict reread", func(t *testing.T) {
		api := newFakeSecretAPI()
		ens := api.ensurer(t)

		// Pre-create the secret for gw-1 so it exists when gw-2 races to create it.
		if _, _, err := ens.EnsureGatewayTurnCapabilitySecretNamed(ctx, ns, "gw-1", "raced-turn-secret"); err != nil {
			t.Fatal(err)
		}
		// Force gw-2's initial GET to observe 404, so gw-2 tries POST -> 409 AlreadyExists -> re-reads GET.
		initialMissed := false
		api.onFirstGet = func(path string) bool {
			if !initialMissed && strings.HasSuffix(path, "/raced-turn-secret") {
				initialMissed = true
				return true
			}
			return false
		}

		_, _, err := ens.EnsureGatewayTurnCapabilitySecretNamed(ctx, ns, "gw-2", "raced-turn-secret")
		if err == nil {
			t.Fatal("expected ownership mismatch error on AlreadyExists conflict reread")
		}
		if IsAlreadyExistsError(err) {
			t.Fatalf("expected descriptive ownership error, not raw AlreadyExists: %v", err)
		}
		if !strings.Contains(err.Error(), "owned by gateway \"gw-1\"") {
			t.Fatalf("unexpected error on conflict reread: %v", err)
		}
	})

	t.Run("same-gateway AlreadyExists conflict reread succeeds with Created=false", func(t *testing.T) {
		api := newFakeSecretAPI()
		ens := api.ensurer(t)

		first, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, "gw-1", "raced-same-gw")
		if err != nil || !first.Created || first.UID == "" {
			t.Fatalf("first ensure failed: %+v, %v", first, err)
		}
		initialMissed := false
		api.onFirstGet = func(path string) bool {
			if !initialMissed && strings.HasSuffix(path, "/raced-same-gw") {
				initialMissed = true
				return true
			}
			return false
		}

		second, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, "gw-1", "raced-same-gw")
		if err != nil {
			t.Fatalf("same-gateway conflict reread failed: %v", err)
		}
		if second.Created {
			t.Fatal("expected Created=false when winning secret was created by another caller")
		}
		if second.PublicKeyPEM != first.PublicKeyPEM || second.KeyID != first.KeyID || second.UID != first.UID {
			t.Fatalf("conflict reread returned different key/UID: got %+v want %+v", second, first)
		}
	})
}

func TestEnsureGatewayTurnCapabilitySecretRejectsMalformedExistingSecret(t *testing.T) {
	ctx := context.Background()
	const ns = "gw-ns"

	cases := []struct {
		name    string
		data    map[string]any
		wantSub string
	}{
		{
			name:    "missing private-key entry",
			data:    map[string]any{"public-key": base64.StdEncoding.EncodeToString([]byte("unused"))},
			wantSub: "missing private-key entry",
		},
		{
			name:    "invalid base64 private-key",
			data:    map[string]any{"private-key": "!!!not-base64!!!"},
			wantSub: "invalid base64 private-key",
		},
		{
			name:    "corrupt PEM private-key",
			data:    map[string]any{"private-key": base64.StdEncoding.EncodeToString([]byte("not a pem block"))},
			wantSub: "invalid Ed25519 private-key PEM",
		},
		{
			name:    "non-Ed25519 ECDSA private-key PEM",
			data:    map[string]any{"private-key": base64.StdEncoding.EncodeToString([]byte(makeECDSAPEM(t)))},
			wantSub: "invalid Ed25519 private-key PEM",
		},
	}

	for _, tc := range cases {
		t.Run("initial_read/"+tc.name, func(t *testing.T) {
			api := newFakeSecretAPI()
			ens := api.ensurer(t)
			secretName := "malformed-secret"
			api.secrets["/api/v1/namespaces/"+ns+"/secrets/"+secretName] = map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata": map[string]any{
					"name":      secretName,
					"namespace": ns,
					"uid":       "bad-uid-1",
					"labels": map[string]any{
						gatewayIDLabelKey: "gw-1",
					},
				},
				"type": "Opaque",
				"data": tc.data,
			}

			_, _, err := ens.EnsureGatewayTurnCapabilitySecretNamed(ctx, ns, "gw-1", secretName)
			if err == nil {
				t.Fatal("expected error for malformed existing secret")
			}
			if IsAlreadyExistsError(err) {
				t.Fatalf("must not fall through to Create and return AlreadyExists: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
			}
			if api.postCount != 0 {
				t.Fatalf("must not call Create when existing secret is malformed, got %d POST(s)", api.postCount)
			}
		})

		t.Run("conflict_reread/"+tc.name, func(t *testing.T) {
			api := newFakeSecretAPI()
			ens := api.ensurer(t)
			secretName := "malformed-raced-secret"
			api.secrets["/api/v1/namespaces/"+ns+"/secrets/"+secretName] = map[string]any{
				"apiVersion": "v1",
				"kind":       "Secret",
				"metadata": map[string]any{
					"name":      secretName,
					"namespace": ns,
					"uid":       "bad-uid-2",
					"labels": map[string]any{
						gatewayIDLabelKey: "gw-1",
					},
				},
				"type": "Opaque",
				"data": tc.data,
			}
			initialMissed := false
			api.onFirstGet = func(path string) bool {
				if !initialMissed && strings.HasSuffix(path, "/"+secretName) {
					initialMissed = true
					return true
				}
				return false
			}

			_, _, err := ens.EnsureGatewayTurnCapabilitySecretNamed(ctx, ns, "gw-1", secretName)
			if err == nil {
				t.Fatal("expected descriptive error on conflict reread of malformed secret")
			}
			if IsAlreadyExistsError(err) {
				t.Fatalf("expected descriptive error on conflict reread, not raw AlreadyExists: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestDeleteTurnCapabilitySecretPreconditionedHonorsUIDAndRV(t *testing.T) {
	ctx := context.Background()
	const ns = "gw-ns"
	api := newFakeSecretAPI()
	ens := api.ensurer(t)

	res, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, "gw-1", "")
	if err != nil || !res.Created || res.UID == "" || res.ResourceVersion == "" {
		t.Fatalf("ensure failed: %+v, %v", res, err)
	}
	secretName := DefaultGatewayTurnCapabilitySecretName("gw-1")
	secretPath := "/api/v1/namespaces/" + ns + "/secrets/" + secretName

	// Mismatched UID must return nil and leave the Secret intact.
	if err := ens.DeleteTurnCapabilitySecretPreconditioned(ctx, ns, secretName, "stale-other-uid", res.ResourceVersion); err != nil {
		t.Fatalf("mismatched UID delete returned error: %v", err)
	}
	if _, exists := api.secrets[secretPath]; !exists {
		t.Fatal("UID mismatch must not delete a newer Secret")
	}

	// Mismatched resourceVersion (e.g. in-place key rotation on same UID) must return nil and leave Secret intact.
	api.secrets[secretPath]["metadata"].(map[string]any)["resourceVersion"] = "999"
	if err := ens.DeleteTurnCapabilitySecretPreconditioned(ctx, ns, secretName, res.UID, res.ResourceVersion); err != nil {
		t.Fatalf("mismatched resourceVersion delete returned error: %v", err)
	}
	if _, exists := api.secrets[secretPath]; !exists {
		t.Fatal("resourceVersion mismatch must not delete an in-place rotated Secret")
	}

	// Missing resourceVersion must be a safe no-op (never issues an un-preconditioned delete).
	beforeDeletes := api.deleteCount
	if err := ens.DeleteTurnCapabilitySecretPreconditioned(ctx, ns, secretName, res.UID, ""); err != nil {
		t.Fatalf("empty resourceVersion delete returned error: %v", err)
	}
	if api.deleteCount != beforeDeletes {
		t.Fatalf("expected no DELETE request when resourceVersion is empty, got %d", api.deleteCount-beforeDeletes)
	}

	// Matching UID and resourceVersion deletes the Secret with both preconditions set.
	if err := ens.DeleteTurnCapabilitySecretPreconditioned(ctx, ns, secretName, res.UID, "999"); err != nil {
		t.Fatalf("matching UID+RV delete failed: %v", err)
	}
	if _, exists := api.secrets[secretPath]; exists {
		t.Fatal("expected matching UID+RV delete to remove Secret")
	}
	pre, _ := api.lastDelOpts["preconditions"].(map[string]any)
	if pre["uid"] != res.UID || pre["resourceVersion"] != "999" {
		t.Fatalf("expected DeleteOptions preconditions uid=%q resourceVersion=999, got %#v", res.UID, api.lastDelOpts)
	}

	// Deleting an already-absent Secret is a benign no-op.
	if err := ens.DeleteTurnCapabilitySecretPreconditioned(ctx, ns, secretName, res.UID, "999"); err != nil {
		t.Fatalf("deleting missing secret should be benign: %v", err)
	}
}

func TestEnsureSecretsRejectsTerminatingSecretsOnInitialReadAndConflictReread(t *testing.T) {
	ctx := context.Background()
	const ns = "gw-ns"

	t.Run("turn capability secret terminating on initial read and conflict reread", func(t *testing.T) {
		api := newFakeSecretAPI()
		ens := api.ensurer(t)
		res, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, "gw-term", "")
		if err != nil || !res.Created {
			t.Fatalf("seed turn secret failed: %+v, %v", res, err)
		}
		secretName := DefaultGatewayTurnCapabilitySecretName("gw-term")
		secretPath := "/api/v1/namespaces/" + ns + "/secrets/" + secretName
		api.secrets[secretPath]["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-27T00:00:00Z"

		// Initial read sees deletionTimestamp -> must reject with retryable error.
		if _, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, "gw-term", ""); err == nil || !strings.Contains(err.Error(), "terminating") {
			t.Fatalf("expected terminating error on initial read, got %v", err)
		}

		// Conflict reread sees deletionTimestamp -> must reject with retryable error.
		missed := false
		api.onFirstGet = func(path string) bool {
			if !missed && path == secretPath {
				missed = true
				return true
			}
			return false
		}
		if _, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, "gw-term", ""); err == nil || !strings.Contains(err.Error(), "terminating") {
			t.Fatalf("expected terminating error on conflict reread, got %v", err)
		}
	})

	t.Run("auth secret terminating on initial read and conflict reread", func(t *testing.T) {
		api := newFakeSecretAPI()
		ens := api.ensurer(t)
		res, err := ens.EnsureGatewayAuthSecretWithResult(ctx, ns, "gw-term-auth", "", "")
		if err != nil || !res.Created || res.UID == "" || res.ResourceVersion == "" {
			t.Fatalf("seed auth secret failed: %+v, %v", res, err)
		}
		secretName := DefaultGatewayAuthSecretName("gw-term-auth")
		secretPath := "/api/v1/namespaces/" + ns + "/secrets/" + secretName
		api.secrets[secretPath]["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-27T00:00:00Z"

		if _, err := ens.EnsureGatewayAuthSecretWithResult(ctx, ns, "gw-term-auth", "", ""); err == nil || !strings.Contains(err.Error(), "terminating") {
			t.Fatalf("expected terminating error on auth initial read, got %v", err)
		}

		missed := false
		api.onFirstGet = func(path string) bool {
			if !missed && path == secretPath {
				missed = true
				return true
			}
			return false
		}
		if _, err := ens.EnsureGatewayAuthSecretWithResult(ctx, ns, "gw-term-auth", "", ""); err == nil || !strings.Contains(err.Error(), "terminating") {
			t.Fatalf("expected terminating error on auth conflict reread, got %v", err)
		}
	})
}

func TestDeleteOwnedGatewaySecretConflictRetryAndOwnershipLoss(t *testing.T) {
	ctx := context.Background()
	const (
		ns         = "gw-ns"
		gatewayID  = "gw-owned"
		secretName = "custom-owned-secret"
	)
	secretPath := "/api/v1/namespaces/" + ns + "/secrets/" + secretName

	t.Run("retries on 409 resourceVersion bump while same UID and owner still match", func(t *testing.T) {
		api := newFakeSecretAPI()
		ens := api.ensurer(t)
		res, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, gatewayID, secretName)
		if err != nil || !res.Created || !res.ProvisioningUnregistered {
			t.Fatalf("seed secret failed: %+v, %v", res, err)
		}
		// Verify provisioning-unregistered annotation and secret-role label are set on create.
		meta := api.secrets[secretPath]["metadata"].(map[string]any)
		labels := meta["labels"].(map[string]any)
		if labels[gatewaySecretRoleLabelKey] != turnCapabilitySecretRole {
			t.Fatalf("expected label %s=%s, got %v", gatewaySecretRoleLabelKey, turnCapabilitySecretRole, labels)
		}
		bumps := 1
		api.onBeforeDel = func(path string) {
			if path == secretPath && bumps > 0 {
				bumps--
				api.secrets[secretPath]["metadata"].(map[string]any)["resourceVersion"] = "bumped-rv-2"
			}
		}
		if err := ens.Client.DeleteOwnedGatewaySecret(ctx, ns, secretName, gatewayID); err != nil {
			t.Fatalf("DeleteOwnedGatewaySecret after transient RV bump err = %v", err)
		}
		if _, exists := api.secrets[secretPath]; exists {
			t.Fatal("expected owned Secret to be deleted after conflict retry")
		}
		if api.deleteCount != 2 {
			t.Fatalf("expected 2 delete attempts (initial 409 + retry), got %d", api.deleteCount)
		}
	})

	t.Run("fails closed when 409 persists across bounded retries while Secret stays owned by gateway", func(t *testing.T) {
		api := newFakeSecretAPI()
		ens := api.ensurer(t)
		if _, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, gatewayID, secretName); err != nil {
			t.Fatal(err)
		}
		bumpSeq := 0
		api.onBeforeDel = func(path string) {
			if path == secretPath {
				bumpSeq++
				api.secrets[secretPath]["metadata"].(map[string]any)["resourceVersion"] = fmt.Sprintf("always-conflict-%d", bumpSeq)
			}
		}
		if err := ens.Client.DeleteOwnedGatewaySecret(ctx, ns, secretName, gatewayID); err == nil {
			t.Fatal("expected DeleteOwnedGatewaySecret to return error after exhausting conflict retries")
		}
		if api.deleteCount != maxOwnedSecretDeleteAttempts {
			t.Fatalf("expected %d delete attempts, got %d", maxOwnedSecretDeleteAttempts, api.deleteCount)
		}
		if _, exists := api.secrets[secretPath]; !exists {
			t.Fatal("Secret should still exist after all conflicted deletes")
		}
	})

	t.Run("returns nil and preserves replacement when 409 is caused by UID, owner, or adoption change", func(t *testing.T) {
		for _, mode := range []string{"uid-changed", "owner-changed", "adoption-stamped", "unregistered-cleared"} {
			t.Run(mode, func(t *testing.T) {
				api := newFakeSecretAPI()
				ens := api.ensurer(t)
				if _, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, gatewayID, secretName); err != nil {
					t.Fatal(err)
				}
				api.onBeforeDel = func(path string) {
					if path == secretPath {
						m := api.secrets[secretPath]["metadata"].(map[string]any)
						m["resourceVersion"] = "replacement-rv"
						switch mode {
						case "uid-changed":
							m["uid"] = "replacement-uid-99"
						case "owner-changed":
							m["labels"].(map[string]any)[gatewayIDLabelKey] = "gw-other"
						case "adoption-stamped":
							ann, _ := m["annotations"].(map[string]any)
							if ann == nil {
								ann = map[string]any{}
							}
							ann[ProvisioningAdoptedRevisionAnnotKey] = "rev-replacement#1"
							m["annotations"] = ann
						case "unregistered-cleared":
							if ann, _ := m["annotations"].(map[string]any); ann != nil {
								delete(ann, ProvisioningUnregisteredAnnotKey)
							}
						}
					}
				}
				if err := ens.Client.DeleteOwnedGatewaySecret(ctx, ns, secretName, gatewayID); err != nil {
					t.Fatalf("%s: expected nil on confirmed ownership loss/adoption, got %v", mode, err)
				}
				if _, exists := api.secrets[secretPath]; !exists {
					t.Fatalf("%s: adopted/replacement Secret must remain intact", mode)
				}
				if api.deleteCount != 1 {
					t.Fatalf("%s: expected 1 delete attempt before detecting %s, got %d", mode, mode, api.deleteCount)
				}
			})
		}
	})

	t.Run("preserves already-registered Secret when concurrent stamp+clear or clear runs before first DELETE", func(t *testing.T) {
		for _, mode := range []string{"stamp-then-clear", "clear-only"} {
			t.Run(mode, func(t *testing.T) {
				api := newFakeSecretAPI()
				ens := api.ensurer(t)
				res, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, gatewayID, secretName)
				if err != nil {
					t.Fatal(err)
				}
				// Start from an already-registered Secret with NO unregistered,
				// adopted-revision, or committed-nonce annotations.
				m := api.secrets[secretPath]["metadata"].(map[string]any)
				delete(m, "annotations")
				m["resourceVersion"] = "registered-rv-1"

				ran := false
				api.onBeforeDelRT = func(path string) {
					if path != secretPath || ran {
						return
					}
					ran = true
					rv := "registered-rv-1"
					if mode == "stamp-then-clear" {
						stampedRV, stampErr := ens.StampSecretProvisioningAdoption(ctx, ns, secretName, res.UID, rv, "rev-new#1")
						if stampErr != nil {
							t.Errorf("StampSecretProvisioningAdoption: %v", stampErr)
							return
						}
						rv = stampedRV
					}
					if _, clearErr := ens.ClearSecretProvisioningUnregistered(ctx, ns, secretName, res.UID, rv); clearErr != nil {
						t.Errorf("ClearSecretProvisioningUnregistered: %v", clearErr)
					}
				}
				if err := ens.Client.DeleteOwnedGatewaySecret(ctx, ns, secretName, gatewayID); err != nil {
					t.Fatalf("%s: expected nil after concurrent adoption/commit, got %v", mode, err)
				}
				if _, exists := api.secrets[secretPath]; !exists {
					t.Fatalf("%s: already-registered Secret concurrently adopted/committed must remain intact", mode)
				}
				if api.deleteCount != 1 {
					t.Fatalf("%s: expected 1 delete attempt before detecting durable adoption/commit marker, got %d", mode, api.deleteCount)
				}
			})
		}
	})
}

func TestSecretProvisioningAdoptionStampAndClear(t *testing.T) {
	ctx := context.Background()
	const ns = "gw-ns"
	api := newFakeSecretAPI()
	ens := api.ensurer(t)

	res, err := ens.EnsureGatewayTurnCapabilitySecretWithResult(ctx, ns, "gw-adopt", "")
	if err != nil || !res.Created || !res.ProvisioningUnregistered {
		t.Fatalf("Ensure failed: %+v, %v", res, err)
	}
	secretName := DefaultGatewayTurnCapabilitySecretName("gw-adopt")
	secretPath := "/api/v1/namespaces/" + ns + "/secrets/" + secretName

	// Stamp bumps resourceVersion while preserving provisioning-unregistered="true".
	stampedRV, err := ens.StampSecretProvisioningAdoption(ctx, ns, secretName, res.UID, res.ResourceVersion, "rev-2#1")
	if err != nil || stampedRV == "" || stampedRV == res.ResourceVersion {
		t.Fatalf("StampSecretProvisioningAdoption = (%q, %v), want bumped RV != %q", stampedRV, err, res.ResourceVersion)
	}
	cur, found, err := ens.ReadGatewayTurnCapabilitySecret(ctx, ns, "gw-adopt", secretName)
	if err != nil || !found || !cur.ProvisioningUnregistered || cur.ResourceVersion != stampedRV {
		t.Fatalf("Read after stamp = (%+v, found=%v, err=%v)", cur, found, err)
	}

	// Clear removes provisioning-unregistered, preserves adopted-revision, and stamps a durable commit nonce.
	clearedRV, err := ens.ClearSecretProvisioningUnregistered(ctx, ns, secretName, cur.UID, cur.ResourceVersion)
	if err != nil || clearedRV == "" || clearedRV == stampedRV {
		t.Fatalf("ClearSecretProvisioningUnregistered = (%q, %v), want bumped RV != %q", clearedRV, err, stampedRV)
	}
	curAfter, found, err := ens.ReadGatewayTurnCapabilitySecret(ctx, ns, "gw-adopt", secretName)
	if err != nil || !found || curAfter.ProvisioningUnregistered || curAfter.ResourceVersion != clearedRV {
		t.Fatalf("Read after clear = (%+v, found=%v, err=%v)", curAfter, found, err)
	}
	if gotAdopted := objectAnnotation(api.secrets[secretPath], ProvisioningAdoptedRevisionAnnotKey); gotAdopted != "rev-2#1" {
		t.Fatalf("expected %s=rev-2#1 preserved after clear, got %q", ProvisioningAdoptedRevisionAnnotKey, gotAdopted)
	}
	if gotNonce := objectAnnotation(api.secrets[secretPath], ProvisioningCommittedNonceAnnotKey); gotNonce == "" {
		t.Fatalf("expected non-empty %s stamped on clear", ProvisioningCommittedNonceAnnotKey)
	}
}
