package fleethttpauth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"testing"
)

const (
	signedAtMs = int64(1_750_000_000_000)
	claimPath  = "/internal/lifecycle/claim"
	claimBody  = `{"gatewayId":"gw-1"}`
)

func claimRequest() FleetHTTPRequest {
	return FleetHTTPRequest{Method: "POST", Path: claimPath, JobID: ClaimJobID("gw-1"), RawBody: claimBody}
}

func spkiPEM(t *testing.T, pub any) ([]byte, string) {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return der, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestVerifyFleetHTTPRequestCoversEveryFieldAndBothEndsOfTheWindow(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, key := spkiPEM(t, pub)
	_, otherKey := spkiPEM(t, otherPub)
	header := SignFleetHTTPRequest(priv, claimRequest(), signedAtMs)
	timestamp, signature, _ := strings.Cut(header, ".")

	for _, tc := range []struct {
		name   string
		change func(*FleetHTTPRequest)
		key    string
		header string
		ageMs  int64
		want   bool
	}{
		{name: "as signed", want: true},
		{name: "method in lower case", change: func(r *FleetHTTPRequest) { r.Method = "post" }, want: true},
		{name: "oldest accepted", ageMs: 60_000, want: true},
		{name: "one millisecond too old", ageMs: 60_001},
		{name: "furthest accepted future", ageMs: -60_000, want: true},
		{name: "one millisecond too far in the future", ageMs: -60_001},
		{name: "another method", change: func(r *FleetHTTPRequest) { r.Method = "DELETE" }},
		{name: "another path", change: func(r *FleetHTTPRequest) { r.Path = "/internal/lifecycle/claim-edge" }},
		{name: "another job", change: func(r *FleetHTTPRequest) { r.JobID = ClaimJobID("gw-2") }},
		{name: "another body", change: func(r *FleetHTTPRequest) { r.RawBody = `{"gatewayId":"gw-2"}` }},
		{name: "another key", key: otherKey},
		{name: "no key", key: " "},
		{name: "timestamp moved without signing again", header: "1750000000001." + signature},
		{name: "no timestamp", header: "." + signature},
		{name: "timestamp with a sign", header: "+" + timestamp + "." + signature},
		{name: "no signature", header: timestamp + "."},
		{name: "no separator", header: timestamp + signature},
		{name: "short signature", header: timestamp + "." + signature[:len(signature)-4]},
		{name: "signature with padding", header: header + "=="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, useKey, useHeader := claimRequest(), key, header
			if tc.change != nil {
				tc.change(&req)
			}
			if tc.key != "" {
				useKey = tc.key
			}
			if tc.header != "" {
				useHeader = tc.header
			}
			if got := VerifyFleetHTTPRequest(useKey, req, useHeader, signedAtMs+tc.ageMs); got != tc.want {
				t.Fatalf("verified = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestVerifyFleetHTTPRequestRefusesAmbiguousSignedRequests(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, key := spkiPEM(t, pub)
	for name, change := range map[string]func(*FleetHTTPRequest){
		"blank method":       func(r *FleetHTTPRequest) { r.Method = " " },
		"blank job":          func(r *FleetHTTPRequest) { r.JobID = " " },
		"relative path":      func(r *FleetHTTPRequest) { r.Path = "internal" },
		"line end in method": func(r *FleetHTTPRequest) { r.Method = "POST\n/other" },
		"line end in path":   func(r *FleetHTTPRequest) { r.Path = "/a\n1" },
		"line end in job":    func(r *FleetHTTPRequest) { r.JobID = "claim\r@gw-1" },
	} {
		t.Run(name, func(t *testing.T) {
			req := claimRequest()
			change(&req)
			if VerifyFleetHTTPRequest(key, req, SignFleetHTTPRequest(priv, req, signedAtMs), signedAtMs) {
				t.Fatal("accepted")
			}
		})
	}
}

func TestVerifyFleetHTTPRequestReadsEveryKeyForm(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, pemText := spkiPEM(t, pub)
	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, ecdsaPEM := spkiPEM(t, &ecdsaKey.PublicKey)
	header := SignFleetHTTPRequest(priv, claimRequest(), signedAtMs)
	for _, tc := range []struct {
		name, key string
		want      bool
	}{
		{"PEM", pemText, true},
		{"PEM on one line", strings.ReplaceAll(pemText, "\n", `\n`), true},
		{"PEM in base64", base64.StdEncoding.EncodeToString([]byte(pemText)), true},
		{"raw key in base64url", base64.RawURLEncoding.EncodeToString(pub), true},
		{"DER in base64", base64.StdEncoding.EncodeToString(der), true},
		{"another kind of key", ecdsaPEM, false},
		{"raw key cut short", base64.RawURLEncoding.EncodeToString(pub[:31]), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := VerifyFleetHTTPRequest(tc.key, claimRequest(), header, signedAtMs); got != tc.want {
				t.Fatalf("verified = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestVerifyFleetHTTPRequestAnyJobIDAcceptsOnlyAListedJob(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, key := spkiPEM(t, pub)
	header := SignFleetHTTPRequest(priv, claimRequest(), signedAtMs)
	for _, tc := range []struct {
		name string
		jobs []string
		want bool
	}{
		{"second of two", []string{"claim-rev-1@gw-1", "claim@gw-1"}, true},
		{"after a blank one", []string{"", "claim@gw-1"}, true},
		{"not listed", []string{"claim-rev-1@gw-1", "claim@gw-2"}, false},
		{"none", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, job := range []string{"", claimRequest().JobID} {
				req := claimRequest()
				req.JobID = job
				if got := VerifyFleetHTTPRequestAnyJobID(key, req, tc.jobs, header, signedAtMs); got != tc.want {
					t.Errorf("request naming job %q: verified = %v, want %v", job, got, tc.want)
				}
			}
		})
	}
}

func TestSignedPayloadBytes(t *testing.T) {
	got := CanonicalHTTPPayload(FleetHTTPRequest{Method: "post", Path: "/fleet-state/gw-1", JobID: ArchiveHomeJobID(7, "gw-1"), RawBody: "{}\n"}, signedAtMs)
	if want := "octogee-fleet-http-v1\nPOST\n/fleet-state/gw-1\n1750000000000\narchive-home-7@gw-1\n{}\n"; got != want {
		t.Fatalf("payload = %q, want %q", got, want)
	}
}
