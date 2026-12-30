package fleethttpauth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"testing"
)

func TestVerifyFleetHTTPRequest(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	b64PEM := base64.StdEncoding.EncodeToString([]byte(pubPEM))

	nowMs := int64(1_750_000_000_000)
	req := FleetHTTPRequest{
		Method:  "POST",
		Path:    "/internal/lifecycle/claim",
		JobID:   ClaimJobID("gw-1"),
		RawBody: `{"gatewayId":"gw-1"}`,
	}
	sig := SignFleetHTTPRequest(priv, req, nowMs)

	if !VerifyFleetHTTPRequest(pubPEM, req, sig, nowMs) {
		t.Fatal("expected PEM verification to succeed")
	}
	if !VerifyFleetHTTPRequest(b64PEM, req, sig, nowMs+30_000) {
		t.Fatal("expected base64-wrapped PEM verification to succeed within window")
	}
	if VerifyFleetHTTPRequest(pubPEM, req, sig, nowMs+61_000) {
		t.Fatal("expected expired signature to fail")
	}
	tampered := req
	tampered.RawBody = `{"gatewayId":"gw-2"}`
	if VerifyFleetHTTPRequest(pubPEM, tampered, sig, nowMs) {
		t.Fatal("expected tampered body to fail")
	}
	if !VerifyFleetHTTPRequestAnyJobID(pubPEM, FleetHTTPRequest{
		Method:  "POST",
		Path:    "/internal/lifecycle/claim",
		RawBody: req.RawBody,
	}, []string{"claim-rev-1@gw-1", ClaimJobID("gw-1")}, sig, nowMs) {
		t.Fatal("expected VerifyFleetHTTPRequestAnyJobID to match second job ID")
	}
}
