package ephemeralwriter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClaimEphemeralWriter(t *testing.T) {
	dir := t.TempDir()
	credFile := filepath.Join(dir, "cred")
	saFile := filepath.Join(dir, "sa")
	if err := os.WriteFile(credFile, []byte("cred-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saFile, []byte("sa-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"GATEWAY_ID":                            "gw-1",
		"FLEET_BROKER_URL":                      "http://127.0.0.1:3001",
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": credFile,
		"OCTOGEE_API_SA_TOKEN_PATH":             saFile,
		"INTERNAL_SERVICE_KEY":                  "svc-key",
	}

	var seenURL, seenCred, seenSA, seenInternal string
	var seenBody map[string]string
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seenURL = r.URL.String()
			seenCred = r.Header.Get(GatewayCredentialTokenHeader)
			seenSA = r.Header.Get(K8sSATokenHeader)
			seenInternal = r.Header.Get(InternalServiceKeyHeader)
			_ = json.NewDecoder(r.Body).Decode(&seenBody)
			return &http.Response{
				StatusCode: 204,
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}),
	}

	if err := Claim(context.Background(), func(k string) string { return env[k] }, client); err != nil {
		t.Fatal(err)
	}
	if seenURL != "http://127.0.0.1:3001/internal/fleet/ephemeral-writer/claim" ||
		seenCred != "cred-tok" || seenSA != "sa-tok" || seenInternal != "svc-key" ||
		seenBody["gatewayId"] != "gw-1" {
		t.Fatalf("unexpected request: url=%s cred=%s sa=%s internal=%s body=%+v", seenURL, seenCred, seenSA, seenInternal, seenBody)
	}

	env["GATEWAY_ID"] = " "
	if err := Claim(context.Background(), func(k string) string { return env[k] }, client); err == nil {
		t.Fatal("expected error when GATEWAY_ID is empty")
	}

	env["GATEWAY_ID"] = "gw-1"
	clientErr := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 500,
				Body:       io.NopCloser(strings.NewReader("internal error")),
			}, nil
		}),
	}
	if err := Claim(context.Background(), func(k string) string { return env[k] }, clientErr); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected 500 error, got %v", err)
	}
}
