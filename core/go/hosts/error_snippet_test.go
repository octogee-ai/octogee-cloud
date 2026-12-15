package hosts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChatHostErrorCutsTheBodyAtTwoHundredCharactersOnACodePoint(t *testing.T) {
	body := "a" + strings.Repeat("é", 200)
	var logged []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	mm := NewMattermostChatHost(ChatHostConfig{BaseURL: server.URL, AdminToken: "admin-token", Log: func(s string) { logged = append(logged, s) }})
	want := "a" + strings.Repeat("é", 199)

	_, err := mm.RevokeTokens(t.Context(), "user-1", "agent")
	if err == nil || !strings.HasSuffix(err.Error(), " 500 "+want) {
		t.Fatalf("RevokeTokens err has %d bytes, want the body cut to %d bytes", len(errString(err)), len(want))
	}
	logged = nil
	_, _ = mm.FindUser(t.Context(), "alice")
	if len(logged) == 0 || !strings.HasSuffix(logged[0], ": "+want) {
		t.Fatalf("lenient request logged %q", logged)
	}
}

func TestGitHostErrorCutsTheMessageAtTwoHundredCharactersOnACodePoint(t *testing.T) {
	message := "a" + strings.Repeat("é", 200)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
	}))
	t.Cleanup(server.Close)
	gitea, err := NewGiteaGitHost(GitHostConfig{APIBaseURL: server.URL + "/api/v1", Token: func() string { return "admin-token" }})
	if err != nil {
		t.Fatal(err)
	}
	_, err = gitea.ListKeys(t.Context(), "alice")
	if want := " 500 a" + strings.Repeat("é", 199); err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("ListKeys err has %d bytes, want it to end with %d bytes of message", len(errString(err)), len(want))
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
