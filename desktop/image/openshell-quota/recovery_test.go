package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUncertainCreateSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending.json")
	data, _ := json.Marshal(fixture("123", "A"))
	calls := 0
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			var got pending
			b, err := os.ReadFile(path)
			if err != nil || json.Unmarshal(b, &got) != nil || got != (pending{"A", "s-123"}) {
				t.Fatalf("missing identity before create %v %s", err, b)
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	// Rebuild the handler each time, as after a quota process restart.
	run := func(method, path, body string, want int) {
		t.Helper()
		h := handler(dir, upstream, func([]byte) error { return nil })
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("got %d wanted %d", w.Code, want)
		}
	}
	const create = "/v1.47/containers/create"
	run("POST", create, string(data), 502)
	run("POST", create, string(data), 503)
	run("POST", create, `{"Labels":{"openshell.ai/isolation-role":"supervisor","openshell.ai/managed-by":"openshell"}}`, 201)
	run("DELETE", "/containers/fixture", "", 201)
	run("POST", create, string(data), 503)
	if calls != 3 {
		t.Fatal("unexpected calls", calls)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	run("POST", create, string(data), 201)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("completed reservation remained")
	}
}

func TestReservationFailures(t *testing.T) {
	dir := t.TempDir()
	data, _ := json.Marshal(fixture("123", "A"))
	run := func(dir string, code int) {
		t.Helper()
		h := handler(dir, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if code == 503 {
				t.Fatal("create forwarded without reservation")
			}
			w.WriteHeader(code)
		}), func([]byte) error { return nil })
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/containers/create", strings.NewReader(string(data))))
		if w.Code != code {
			t.Fatalf("got %d want %d", w.Code, code)
		}
	}
	for _, code := range []int{400, 404, 409, 201} {
		run(dir, code)
	}
	run(filepath.Join(dir, "absent"), 503)
	if err := os.WriteFile(filepath.Join(dir, "pending.json"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	run(dir, 503)
}
