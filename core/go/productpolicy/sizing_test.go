package productpolicy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestProductSizingKeys(t *testing.T) {
	if read, err := SizingKeysFromEnv(nil); read != nil || err != nil {
		t.Fatal("disabled policy configured")
	}
	for _, endpoint := range []string{"file:///fixture", "http://foo@localhost", "https://service/path?arg=1", "https://service/#other", "http:///invalid"} {
		if _, err := SizingKeysFromEnv(map[string]string{"PRODUCT_SIZING_KEYS_URL": endpoint}); err == nil {
			t.Fatalf("accepted %s", endpoint)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("invalid request")
		}
		switch r.Header.Get("Authorization") {
		case "Bearer initial":
			w.Write([]byte(`{"sizingKey":"small-2"}`))
		case "Bearer rotated":
			w.Write([]byte(`{"sizingKey":null}`))
		case "Bearer missing":
			w.Write([]byte(`{}`))
		case "Bearer bad":
			w.Write([]byte(`{"sizingKey":"-private"}`))
		case "Bearer redirect":
			http.Redirect(w, r, "/redirected", 302)
		default:
			w.WriteHeader(403)
		}
	}))
	defer srv.Close()
	path := t.TempDir() + "/fixture"
	read, err := SizingKeysFromEnv(map[string]string{"PRODUCT_SIZING_KEYS_URL": srv.URL, "PRODUCT_MODEL_ACCESS_TOKEN_PATH": path})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := read(t.Context(), "uid"); err == nil {
		t.Fatal("missing projected token accepted")
	}
	for _, tc := range []struct {
		token, want string
		ok          bool
	}{{"initial", "small-2", true}, {"rotated", "", true}, {"missing", "", false}, {"bad", "", false}, {"redirect", "", false}, {"unavailable", "", false}} {
		if err := os.WriteFile(path, []byte(tc.token+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := read(t.Context(), "uid"); got != tc.want || (err == nil) != tc.ok {
			t.Errorf("%s: got %q %v", tc.token, got, err)
		}
	}
}

func TestProductPolicyRetriesStaleKeepAliveConnection(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 2 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("response writer is not hijackable")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		_, _ = w.Write([]byte(`{"flags":{"release-builder-gateway":true}}`))
	}))
	defer srv.Close()

	path := t.TempDir() + "/token"
	if err := os.WriteFile(path, []byte("projected-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	lookup, err := FeatureFlagsFromEnv(map[string]string{
		"PRODUCT_FEATURE_FLAGS_URL":       srv.URL,
		"PRODUCT_MODEL_ACCESS_TOKEN_PATH": path,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lookup(t.Context(), map[string]any{"keys": []string{"release-builder-gateway"}}); err != nil {
		t.Fatalf("warm-up lookup failed: %v", err)
	}
	raw, err := lookup(t.Context(), map[string]any{"keys": []string{"release-builder-gateway"}})
	if err != nil {
		t.Fatalf("expected retry after closed keep-alive connection, got error: %v", err)
	}
	if string(raw) != `{"flags":{"release-builder-gateway":true}}` {
		t.Fatalf("unexpected response: %s", string(raw))
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("expected 3 attempts (warm-up, closed conn, retry), got %d", got)
	}
}

func TestProductPolicyDoesNotRetryTimeout(t *testing.T) {
	var attempts atomic.Int32
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	path := t.TempDir() + "/token"
	if err := os.WriteFile(path, []byte("projected-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	lookup, err := callback(map[string]string{
		"PRODUCT_FEATURE_FLAGS_URL":       srv.URL,
		"PRODUCT_MODEL_ACCESS_TOKEN_PATH": path,
	}, "PRODUCT_FEATURE_FLAGS_URL", 80*time.Millisecond, 4096)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := lookup(t.Context(), map[string]any{"keys": []string{"release-builder-gateway"}}); err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("stalled lookup exceeded single timeout budget: %v", elapsed)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("expected 1 attempt on timeout, got %d", got)
	}
}
