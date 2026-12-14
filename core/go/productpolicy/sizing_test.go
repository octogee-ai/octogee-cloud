package productpolicy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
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
