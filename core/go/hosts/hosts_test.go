package hosts

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGiteaNamingAndSSHKeyNormalization(t *testing.T) {
	if WorkspaceGiteaOrg("alice") != "alice" || GiteaUsername("alice") != "ws-alice" || GiteaGatewayUsername("alice") != "gw-alice" {
		t.Fatalf("unexpected gitea naming")
	}
	title := BuildGatewayKeyTitle("gw-1/pod-0")
	if !IsManagedGatewayKeyTitle(title) || !IsManagedGatewayKeyTitle(GatewayKeyTitle) || IsManagedGatewayKeyTitle("other-key") {
		t.Fatalf("unexpected key title predicate for %q", title)
	}

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	marshaled := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	withComment := "  " + marshaled + "   alice@workstation\n"

	id1, err := PublicKeyIdentity(marshaled)
	if err != nil {
		t.Fatal(err)
	}
	id2, err := PublicKeyIdentity(withComment)
	if err != nil {
		t.Fatal(err)
	}
	if id1 != id2 {
		t.Fatalf("expected normalized identities to match: %q vs %q", id1, id2)
	}
	fp, err := PublicKeyFingerprint(withComment)
	if err != nil || !strings.HasPrefix(fp, "SHA256:") {
		t.Fatalf("unexpected fingerprint: %q err=%v", fp, err)
	}
}

func TestPlaceholderEmail(t *testing.T) {
	email, err := PlaceholderEmail("ws-alice", func(string) string { return "" })
	if err != nil || email != "ws-alice@users.invalid" {
		t.Fatalf("unexpected placeholder email: %q err=%v", email, err)
	}
	if !IsPlaceholderEmail(email, func(string) string { return "" }) {
		t.Fatalf("expected IsPlaceholderEmail to return true")
	}
}

func TestMattermostChatHost(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/api/v4/teams":
			rec.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(rec, `{"id":"team-1","name":"ws-alice"}`)
		case req.Method == http.MethodGet && req.URL.Path == "/api/v4/commands":
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `[{"id":"cmd-1","team_id":"team-1","trigger":"octogee","url":"https://api.example/hook","method":"P","token":"tok-secret"}]`)
		case req.Method == http.MethodPut && req.URL.Path == "/api/v4/users/u1/active":
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `{"status":"OK"}`)
		case req.Method == http.MethodPost && req.URL.Path == "/api/v4/users/u1/sessions/revoke/all":
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `{"status":"OK"}`)
		default:
			rec.WriteHeader(http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	mm := NewMattermostChatHost(ChatHostConfig{
		BaseURL:    "https://mm.example",
		AdminToken: "mm-admin-tok",
		HTTPClient: &http.Client{Transport: rt},
	})
	team, err := mm.EnsureTeam(t.Context(), ChannelTeamSpec{Name: "ws-alice", DisplayName: "Alice", InviteOnly: true})
	if err != nil || team["id"] != "team-1" {
		t.Fatalf("EnsureTeam: team=%v err=%v", team, err)
	}
	res, err := mm.EnsureCommand(t.Context(), ChannelCommandSpec{
		TeamID:  "team-1",
		Trigger: "octogee",
		URL:     "https://api.example/hook",
	})
	if err != nil || res != "present" {
		t.Fatalf("EnsureCommand: res=%q err=%v", res, err)
	}
	ok, err := mm.CommandTokenMatches(t.Context(), "team-1", "octogee", "tok-secret")
	if err != nil || !ok {
		t.Fatalf("CommandTokenMatches expected true: ok=%v err=%v", ok, err)
	}
	if err := mm.BlockSignIn(t.Context(), "u1"); err != nil {
		t.Fatalf("BlockSignIn: %v", err)
	}
}

func TestGiteaGitHostIssueHTTPTokenAndKeys(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubStr := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	var prunedID int64
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/api/v1/users/gw-alice/tokens":
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `[{"id":7,"name":"octogee-http-aabbccddeeff-exp-1000-01020304"}]`)
		case req.Method == http.MethodDelete && req.URL.Path == "/api/v1/users/gw-alice/tokens/7":
			prunedID = 7
			rec.WriteHeader(http.StatusNoContent)
		case req.Method == http.MethodPost && req.URL.Path == "/api/v1/users/gw-alice/tokens":
			rec.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(rec, `{"sha1":"gitea-sha1-token"}`)
		case req.Method == http.MethodPost && req.URL.Path == "/api/v1/admin/users":
			rec.WriteHeader(http.StatusConflict)
		case req.Method == http.MethodGet && req.URL.Path == "/api/v1/users/ws-alice/keys":
			rec.WriteHeader(http.StatusOK)
			b, _ := json.Marshal([]map[string]any{{"id": 1, "title": BuildGatewayKeyTitle("gw-1/pod-0"), "key": pubStr}})
			_, _ = rec.Write(b)
		default:
			rec.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(rec, `{}`)
		}
		return rec.Result(), nil
	})

	gitea, err := NewGiteaGitHost(GitHostConfig{
		APIBaseURL:     "https://git.example/api/v1",
		Token:          func() string { return "admin-tok" },
		AdminBasicAuth: func() *GiteaAdminBasicAuth { return &GiteaAdminBasicAuth{Username: "gitea-admin", Password: "pw"} },
		HTTPClient:     &http.Client{Transport: rt},
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := gitea.IssueHTTPToken(t.Context(), "alice", IssueGiteaHTTPTokenOptions{
		GatewayID: "gw-1",
		Now:       time.UnixMilli(5_000),
	})
	if err != nil || tok.Token != "gitea-sha1-token" || prunedID != 7 {
		t.Fatalf("IssueHTTPToken: tok=%+v pruned=%d err=%v", tok, prunedID, err)
	}
	held, err := gitea.HoldsKey(t.Context(), "alice", pubStr, "gw-1/pod-0")
	if err != nil || !held {
		t.Fatalf("HoldsKey: held=%v err=%v", held, err)
	}
}

func TestGatewaySweepProtectsLiveLegacyAndUnmanagedKeys(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	public := func() string {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key, err := ssh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	}
	live, expired := public(), public()
	old := now.Add(-time.Hour).Format(time.RFC3339)
	keys := []giteaPublicKey{
		{ID: 1, Title: BuildGatewayKeyTitle("gw/pod"), Key: live, CreatedAt: old},
		{ID: 2, Title: GatewayKeyTitle, Key: live + " alias", CreatedAt: old},
		{ID: 3, Title: BuildGatewayKeyTitle("gw/gone"), Key: expired, CreatedAt: old},
		{ID: 4, Title: "personal", Key: expired, CreatedAt: old},
		{ID: 5, Title: GatewayKeyTitle, Key: expired, CreatedAt: now.Format(time.RFC3339)},
		{ID: 6, Title: GatewayKeyTitle, Key: expired},
	}
	var retired []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /admin/users":
			io.WriteString(w, `[{"login":"operator"},{"login":"ws-alice"}]`)
		case "GET /users/ws-alice/keys":
			_ = json.NewEncoder(w).Encode(keys)
		case "DELETE /admin/users/ws-alice/keys/3":
			retired = append(retired, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer api.Close()
	host, err := NewGiteaGitHost(GitHostConfig{APIBaseURL: api.URL, Token: func() string { return "fixture" }})
	if err != nil {
		t.Fatal(err)
	}
	var cursor GatewaySweep
	for i, mode := range []string{"dry-run", "enforce"} {
		n, err := host.SweepGatewayKeys(t.Context(), &cursor, map[string]bool{"gw/pod": true}, now.Add(-10*time.Minute), mode)
		if err != nil || n != 1 || len(retired) != i {
			t.Fatalf("%s: %v %d %v", mode, err, n, retired)
		}
	}
}

func TestGiteaRevokeManagedCollaborator(t *testing.T) {
	for _, tc := range []struct {
		name       string
		permission string
		wantDelete bool
		wantErr    bool
	}{
		{name: "revokes legacy read grant", permission: "read", wantDelete: true},
		{name: "revokes managed write grant", permission: "write", wantDelete: true},
		{name: "preserves admin collaborator", permission: "admin", wantDelete: false},
		{name: "preserves owner collaborator", permission: "owner", wantDelete: false},
		{name: "rejects unknown permission", permission: "none", wantDelete: false, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deleted := false
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /repos/alice/demo":
					io.WriteString(w, `{"id":8,"full_name":"alice/demo"}`)
				case "GET /repos/alice/demo/collaborators/ws-bob":
					w.WriteHeader(http.StatusNoContent)
				case "GET /repos/alice/demo/collaborators/ws-bob/permission":
					_ = json.NewEncoder(w).Encode(map[string]string{"permission": tc.permission})
				case "DELETE /repos/alice/demo/collaborators/ws-bob":
					deleted = true
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer api.Close()
			host, err := NewGiteaGitHost(GitHostConfig{APIBaseURL: api.URL, Token: func() string { return "fixture" }})
			if err != nil {
				t.Fatal(err)
			}
			err = host.RevokeManagedCollaborator(t.Context(), GitRepoRef{Owner: "alice", Repo: "demo"}, "8", "ws-bob")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%t", err, tc.wantErr)
			}
			if deleted != tc.wantDelete {
				t.Fatalf("deleted=%t wantDelete=%t", deleted, tc.wantDelete)
			}
		})
	}
}
