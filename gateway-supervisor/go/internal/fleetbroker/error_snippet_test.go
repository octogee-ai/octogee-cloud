package fleetbroker

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBrokerErrorSnippetIsCutAtThreeHundredCharactersOnACodePoint(t *testing.T) {
	credPath := filepath.Join(t.TempDir(), "cred")
	if err := os.WriteFile(credPath, []byte("cred-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "a" + strings.Repeat("é", 300)
	pl := newPipeListener()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(body))
	})}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()
	env := map[string]string{"FLEET_BROKER_URL": "http://pipe", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": credPath}
	client := NewClient("gw-alice", "", ClientOptions{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}},
	})
	_, err := client.UIDForSlug(context.Background(), "alice")
	if err == nil || !strings.HasSuffix(err.Error(), " 500 a"+strings.Repeat("é", 299)) {
		t.Fatalf("UIDForSlug err = %q", err)
	}
}
