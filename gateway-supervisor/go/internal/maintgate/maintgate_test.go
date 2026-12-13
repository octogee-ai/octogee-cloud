package maintgate

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testEd25519Pair(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	return string(pemBytes), priv
}

func signTestRequest(priv ed25519.PrivateKey, jobID, raw string) string {
	sig := ed25519.Sign(priv, []byte(jobID+"\n"+raw))
	return base64.RawURLEncoding.EncodeToString(sig)
}

func TestWaitForInstalledSharedMaintenanceGate(t *testing.T) {
	pubPEM, priv := testEd25519Pair(t)
	scope := StartupScope{
		Namespace:     "fixture-ns",
		GatewayID:     "fixture-shared",
		PodUID:        "fixture-pod",
		AttemptID:     "fixture-attempt",
		BuildID:       strings.Repeat("d", 40),
		ArtifactSetID: strings.Repeat("d", 64),
	}
	archive := strings.Repeat("b", 64)

	dir := t.TempDir()
	files := StartupFiles{
		Enrollment:         filepath.Join(dir, "enrollment.json"),
		Completion:         filepath.Join(dir, "completed.json"),
		ProjectedToken:     filepath.Join(dir, "projected"),
		EnrollmentOwnerUID: uint32(os.Getuid()),
	}
	env := map[string]string{
		"GATEWAY_CLASS": "shared",
		"K8S_NAMESPACE": scope.Namespace,
		"GATEWAY_ID":    scope.GatewayID,
	}
	held := 0
	holdFn := func(_ context.Context, _ Enrollment, _ string) error {
		held++
		return nil
	}

	// Missing enrollment -> no hold
	if err := WaitForInstalledSharedMaintenanceGate(context.Background(), func(k string) string { return env[k] }, files, holdFn, nil); err != nil || held != 0 {
		t.Fatalf("missing enrollment: err=%v held=%d", err, held)
	}

	// Write valid enrollment
	enrollDoc, _ := json.Marshal(map[string]any{
		"version":                 1,
		"environment":             "test",
		"enrolledIssuerPublicKey": pubPEM,
		"namespace":               scope.Namespace,
		"gatewayId":               scope.GatewayID,
		"podUid":                  scope.PodUID,
		"attemptId":               scope.AttemptID,
		"buildId":                 scope.BuildID,
		"artifactSetId":           scope.ArtifactSetID,
	})
	if err := os.WriteFile(files.Enrollment, enrollDoc, 0o644); err != nil {
		t.Fatal(err)
	}

	// Bad mode 0666 fails
	if err := os.Chmod(files.Enrollment, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := WaitForInstalledSharedMaintenanceGate(context.Background(), func(k string) string { return env[k] }, files, holdFn, nil); err == nil {
		t.Fatal("expected error for mode 0666")
	}
	_ = os.Chmod(files.Enrollment, 0o644)

	// Without completion receipt -> holds
	if err := WaitForInstalledSharedMaintenanceGate(context.Background(), func(k string) string { return env[k] }, files, holdFn, nil); err != nil || held != 1 {
		t.Fatalf("expected hold=1, err=%v held=%d", err, held)
	}

	// With valid completion receipt and matching pod UID -> skips hold
	rawComp, _ := json.Marshal(map[string]any{
		"scope":                 scope,
		"restoredArchiveSha256": archive,
		"images": map[string]string{
			"gateway":      "sha256:" + strings.Repeat("1", 64),
			"gateway-edge": "sha256:" + strings.Repeat("2", 64),
		},
		"publication": map[string]any{
			"release":     7,
			"payloadHash": archive,
			"publishedAt": time.Now().UnixMilli() - 100,
		},
	})
	compProof, _ := json.Marshal(Proof{
		Raw:       string(rawComp),
		Signature: signTestRequest(priv, completionPurpose(scope), string(rawComp)),
	})
	if err := os.WriteFile(files.Completion, compProof, 0o600); err != nil {
		t.Fatal(err)
	}
	claims, _ := json.Marshal(map[string]any{
		"aud":           []string{"octogee-api-gateway-credentials"},
		"kubernetes.io": map[string]any{"namespace": scope.Namespace, "pod": map[string]any{"uid": scope.PodUID}},
	})
	tok := "unused." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
	if err := os.WriteFile(files.ProjectedToken, []byte(tok), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WaitForInstalledSharedMaintenanceGate(context.Background(), func(k string) string { return env[k] }, files, holdFn, nil); err != nil || held != 1 {
		t.Fatalf("expected skip hold on valid completion, err=%v held=%d", err, held)
	}
}

func TestAllowSharedMaintenanceLaunch(t *testing.T) {
	pubPEM, priv := testEd25519Pair(t)
	now := time.Now().UnixMilli()
	req := Request{
		Enrollment: Enrollment{
			StartupScope: StartupScope{
				Namespace:     "fixture-ns",
				GatewayID:     "fixture-shared",
				PodUID:        "fixture-pod",
				AttemptID:     "fixture-attempt",
				BuildID:       strings.Repeat("d", 40),
				ArtifactSetID: strings.Repeat("d", 64),
			},
			Role: "gateway",
		},
		Nonce: strings.Repeat("a", 64),
	}
	raw, _ := json.Marshal(map[string]any{
		"request":               req,
		"restoredArchiveSha256": strings.Repeat("b", 64),
		"observedImageId":       "sha256:" + strings.Repeat("d", 64),
		"expiresAt":             now + 10_000,
	})
	proof := Proof{
		Raw:       string(raw),
		Signature: signTestRequest(priv, signaturePurpose(req), string(raw)),
	}
	if !AllowSharedMaintenanceLaunch(req, proof, pubPEM, now) {
		t.Fatal("expected valid launch proof accepted")
	}
	if AllowSharedMaintenanceLaunch(req, proof, pubPEM, now+20_000) {
		t.Fatal("expected expired launch proof rejected")
	}
}
