package hosts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/giteanaming"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/placeholderemail"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type pipeConnListener struct {
	ch     chan net.Conn
	closed atomic.Bool
}

func newPipeServer(handler http.Handler) (*http.Client, func()) {
	ln := &pipeConnListener{ch: make(chan net.Conn, 64)}
	srv := &http.Server{Handler: handler}
	go func() {
		_ = srv.Serve(ln)
	}()
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				if ln.closed.Load() {
					return nil, net.ErrClosed
				}
				c1, c2 := net.Pipe()
				ln.ch <- c2
				return c1, nil
			},
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("redirects are not allowed")
		},
		Timeout: 5 * time.Second,
	}
	return client, func() {
		ln.closed.Store(true)
		close(ln.ch)
		_ = srv.Close()
	}
}

func (l *pipeConnListener) Accept() (net.Conn, error) {
	c, ok := <-l.ch
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}

func (l *pipeConnListener) Close() error {
	return nil
}

func (l *pipeConnListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "pipe", Net: "unix"}
}

type fakeMMFault struct {
	method string
	pathRe *regexp.Regexp
	status int
	times  int
}

type fakeMMServer struct {
	mu          sync.Mutex
	nextID      int
	users       map[string]map[string]any
	teams       map[string]map[string]any
	teamMembers map[string]map[string]string
	channels    map[string]map[string]any
	chanMembers map[string]map[string]struct{}
	commands    map[string]map[string]any
	tokens      []map[string]any
	avatars     map[string]int
	images      map[string]struct {
		status      int
		contentType string
		bytes       int
	}
	faults []fakeMMFault
}

func newFakeMMServer() *fakeMMServer {
	return &fakeMMServer{
		users:       make(map[string]map[string]any),
		teams:       make(map[string]map[string]any),
		teamMembers: make(map[string]map[string]string),
		channels:    make(map[string]map[string]any),
		chanMembers: make(map[string]map[string]struct{}),
		commands:    make(map[string]map[string]any),
		avatars:     make(map[string]int),
		images: make(map[string]struct {
			status      int
			contentType string
			bytes       int
		}),
	}
}

func (s *fakeMMServer) id(prefix string) string {
	s.nextID++
	return fmt.Sprintf("%s%d", prefix, s.nextID)
}

func (s *fakeMMServer) fail(method, pattern string, status, times int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, fakeMMFault{method: method, pathRe: regexp.MustCompile(pattern), status: status, times: times})
}

func writeJSONResp(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *fakeMMServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host == "images.invalid" {
		s.mu.Lock()
		src, ok := s.images["https://"+r.Host+r.URL.RequestURI()]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", src.contentType)
		w.WriteHeader(src.status)
		n := src.bytes
		if n == 0 {
			n = 3
		}
		_, _ = w.Write(make([]byte, n))
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/api/v4")
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.faults {
		f := &s.faults[i]
		if f.times > 0 && f.method == r.Method && f.pathRe.MatchString(path) {
			f.times--
			if f.status == 0 {
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, _ := hj.Hijack()
					if conn != nil {
						_ = conn.Close()
					}
				}
				return
			}
			writeJSONResp(w, f.status, map[string]any{"id": "fake.injected", "message": "injected", "status_code": f.status})
			return
		}
	}

	var body map[string]any
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
	}
	if body == nil {
		body = map[string]any{}
	}

	switch {
	case r.Method == "POST" && path == "/users":
		uname, _ := body["username"].(string)
		email, _ := body["email"].(string)
		for _, u := range s.users {
			if u["username"] == uname {
				writeJSONResp(w, 400, map[string]any{"id": "app.user.save.username_exists.app_error"})
				return
			}
			if u["email"] == email {
				writeJSONResp(w, 400, map[string]any{"id": "app.user.save.email_exists.app_error"})
				return
			}
		}
		id := s.id("user")
		u := map[string]any{
			"id": id, "username": uname, "email": email,
			"first_name": body["first_name"], "last_name": body["last_name"], "nickname": body["nickname"],
			"delete_at": float64(0), "is_bot": false,
		}
		s.users[id] = u
		writeJSONResp(w, 201, u)
	case r.Method == "POST" && path == "/bots":
		uname, _ := body["username"].(string)
		for _, u := range s.users {
			if u["username"] == uname {
				writeJSONResp(w, 400, map[string]any{"id": "app.user.save.username_exists.app_error"})
				return
			}
		}
		id := s.id("user")
		s.users[id] = map[string]any{
			"id": id, "username": uname, "email": uname + "@bots.invalid",
			"first_name": body["display_name"], "delete_at": float64(0), "is_bot": true,
		}
		writeJSONResp(w, 201, map[string]any{"user_id": id, "username": uname})
	case r.Method == "GET" && strings.HasPrefix(path, "/users/username/"):
		uname, _ := url.PathUnescape(strings.TrimPrefix(path, "/users/username/"))
		for _, u := range s.users {
			if u["username"] == uname {
				writeJSONResp(w, 200, u)
				return
			}
		}
		writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
	case r.Method == "GET" && strings.HasPrefix(path, "/users/email/"):
		email, _ := url.PathUnescape(strings.TrimPrefix(path, "/users/email/"))
		for _, u := range s.users {
			if u["email"] == email {
				writeJSONResp(w, 200, u)
				return
			}
		}
		writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
	case r.Method == "PUT" && strings.HasSuffix(path, "/active"):
		uid := strings.TrimSuffix(strings.TrimPrefix(path, "/users/"), "/active")
		u, ok := s.users[uid]
		if !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		if body["active"] == true {
			u["delete_at"] = float64(0)
		}
		writeJSONResp(w, 200, map[string]any{"status": "OK"})
	case r.Method == "PUT" && strings.HasSuffix(path, "/patch"):
		uid := strings.TrimSuffix(strings.TrimPrefix(path, "/users/"), "/patch")
		u, ok := s.users[uid]
		if !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		for k, v := range body {
			u[k] = v
		}
		writeJSONResp(w, 200, u)
	case r.Method == "POST" && strings.HasSuffix(path, "/image"):
		uid := strings.TrimSuffix(strings.TrimPrefix(path, "/users/"), "/image")
		if _, ok := s.users[uid]; !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		s.avatars[uid]++
		writeJSONResp(w, 200, map[string]any{"status": "OK"})
	case r.Method == "POST" && strings.HasSuffix(path, "/tokens"):
		uid := strings.TrimSuffix(strings.TrimPrefix(path, "/users/"), "/tokens")
		if _, ok := s.users[uid]; !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		tok := s.id("secret-token-")
		rec := map[string]any{"id": s.id("token"), "user_id": uid, "description": body["description"], "token": tok}
		s.tokens = append(s.tokens, rec)
		writeJSONResp(w, 200, rec)
	case r.Method == "GET" && strings.HasPrefix(path, "/users/") && !strings.Contains(strings.TrimPrefix(path, "/users/"), "/"):
		uid := strings.TrimPrefix(path, "/users/")
		u, ok := s.users[uid]
		if !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		writeJSONResp(w, 200, u)
	case r.Method == "POST" && path == "/teams":
		name, _ := body["name"].(string)
		for _, tm := range s.teams {
			if tm["name"] == name {
				writeJSONResp(w, 400, map[string]any{"id": "store.sql_team.save_team.existing.app_error"})
				return
			}
		}
		tid := s.id("team")
		tm := map[string]any{"id": tid, "name": name, "display_name": body["display_name"], "type": body["type"]}
		s.teams[tid] = tm
		s.teamMembers[tid] = make(map[string]string)
		for _, chName := range []string{"town-square", "off-topic"} {
			cid := s.id("channel")
			s.channels[cid] = map[string]any{"id": cid, "team_id": tid, "name": chName, "delete_at": float64(0)}
			s.chanMembers[cid] = make(map[string]struct{})
		}
		writeJSONResp(w, 201, tm)
	case r.Method == "GET" && strings.HasPrefix(path, "/teams/name/"):
		name, _ := url.PathUnescape(strings.TrimPrefix(path, "/teams/name/"))
		for _, tm := range s.teams {
			if tm["name"] == name {
				writeJSONResp(w, 200, tm)
				return
			}
		}
		writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
	case r.Method == "GET" && strings.HasPrefix(path, "/teams/") && !strings.Contains(strings.TrimPrefix(path, "/teams/"), "/"):
		tid := strings.TrimPrefix(path, "/teams/")
		tm, ok := s.teams[tid]
		if !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		writeJSONResp(w, 200, tm)
	case r.Method == "POST" && strings.HasPrefix(path, "/teams/") && strings.HasSuffix(path, "/members"):
		tid := strings.TrimSuffix(strings.TrimPrefix(path, "/teams/"), "/members")
		uid, _ := body["user_id"].(string)
		if _, ok := s.teams[tid]; !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		if _, ok := s.users[uid]; !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		role, _ := body["roles"].(string)
		if role == "" {
			role = "team_user"
		}
		s.teamMembers[tid][uid] = role
		writeJSONResp(w, 201, map[string]any{"team_id": tid, "user_id": uid})
	case r.Method == "GET" && strings.Contains(path, "/channels/name/"):
		parts := strings.Split(strings.TrimPrefix(path, "/teams/"), "/channels/name/")
		tid, name := parts[0], parts[1]
		for _, ch := range s.channels {
			if ch["team_id"] == tid && ch["name"] == name {
				if ch["delete_at"].(float64) > 0 && r.URL.Query().Get("include_deleted") != "true" {
					writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
					return
				}
				writeJSONResp(w, 200, ch)
				return
			}
		}
		writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
	case r.Method == "POST" && path == "/channels":
		tid, _ := body["team_id"].(string)
		name, _ := body["name"].(string)
		if _, ok := s.teams[tid]; !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		for _, ch := range s.channels {
			if ch["team_id"] == tid && ch["name"] == name {
				writeJSONResp(w, 400, map[string]any{"id": "store.sql_channel.save_channel.exists.app_error"})
				return
			}
		}
		cid := s.id("channel")
		ch := map[string]any{
			"id": cid, "team_id": tid, "name": name, "display_name": body["display_name"],
			"purpose": body["purpose"], "type": body["type"], "delete_at": float64(0),
		}
		s.channels[cid] = ch
		s.chanMembers[cid] = make(map[string]struct{})
		writeJSONResp(w, 201, ch)
	case r.Method == "PUT" && strings.HasPrefix(path, "/channels/") && strings.HasSuffix(path, "/privacy"):
		ch, ok := s.channels[strings.TrimSuffix(strings.TrimPrefix(path, "/channels/"), "/privacy")]
		if !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		ch["type"] = body["privacy"]
		writeJSONResp(w, 200, ch)
	case r.Method == "POST" && strings.HasPrefix(path, "/channels/") && strings.HasSuffix(path, "/restore"):
		cid := strings.TrimSuffix(strings.TrimPrefix(path, "/channels/"), "/restore")
		ch, ok := s.channels[cid]
		if !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		ch["delete_at"] = float64(0)
		writeJSONResp(w, 200, ch)
	case r.Method == "POST" && strings.HasPrefix(path, "/channels/") && strings.HasSuffix(path, "/members"):
		cid := strings.TrimSuffix(strings.TrimPrefix(path, "/channels/"), "/members")
		uid, _ := body["user_id"].(string)
		if _, ok := s.channels[cid]; !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		s.chanMembers[cid][uid] = struct{}{}
		writeJSONResp(w, 201, map[string]any{"channel_id": cid, "user_id": uid})
	case r.Method == "GET" && strings.HasPrefix(path, "/channels/"):
		cid := strings.TrimPrefix(path, "/channels/")
		ch, ok := s.channels[cid]
		if !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		writeJSONResp(w, 200, ch)
	case r.Method == "DELETE" && strings.HasPrefix(path, "/channels/"):
		cid := strings.TrimPrefix(path, "/channels/")
		ch, ok := s.channels[cid]
		if !ok {
			writeJSONResp(w, 404, map[string]any{"id": "app.not_found"})
			return
		}
		if ch["name"] == "town-square" {
			writeJSONResp(w, 400, map[string]any{"id": undeletableChannelError})
			return
		}
		ch["delete_at"] = float64(time.Now().UnixMilli())
		writeJSONResp(w, 200, map[string]any{"status": "OK"})
	case r.Method == "GET" && path == "/commands":
		tid := r.URL.Query().Get("team_id")
		list := make([]any, 0)
		for _, cmd := range s.commands {
			if cmd["team_id"] == tid {
				list = append(list, cmd)
			}
		}
		writeJSONResp(w, 200, list)
	case r.Method == "POST" && path == "/commands":
		id := s.id("command")
		cmd := map[string]any{}
		for k, v := range body {
			cmd[k] = v
		}
		cmd["id"] = id
		cmd["token"] = s.id("command-token")
		s.commands[id] = cmd
		writeJSONResp(w, 201, cmd)
	case r.Method == "PUT" && strings.HasPrefix(path, "/commands/"):
		id := strings.TrimPrefix(path, "/commands/")
		cmd := map[string]any{}
		for k, v := range body {
			cmd[k] = v
		}
		cmd["id"] = id
		s.commands[id] = cmd
		writeJSONResp(w, 200, cmd)
	default:
		writeJSONResp(w, 501, map[string]any{"id": "fake.unrouted"})
	}
}

func TestIssueTokenRejectsIncompleteMint(t *testing.T) {
	for _, body := range []string{`null`, `{"id":"created"}`, `{"token":""}`, `{"token":42}`} {
		t.Run(body, func(t *testing.T) {
			client, closeServer := newPipeServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v4/users/coach/tokens" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				_, _ = io.WriteString(w, body)
			}))
			defer closeServer()
			host := NewMattermostChatHost(MattermostConfig{BaseURL: "http://chat.invalid", HTTPClient: client})
			token, err := host.IssueAgentToken(t.Context(), "coach")
			if err == nil || GetHostErrorKind(err) != HostErrorTransient || token != "" {
				t.Errorf("expected retryable mint failure without a token, got error %v", err)
			}
		})
	}
}

func TestMattermostChatHostFullFlowAndEdgeCases(t *testing.T) {
	mm := newFakeMMServer()
	avatarURL := "https://images.invalid/lin.png"
	mm.images[avatarURL] = struct {
		status      int
		contentType string
		bytes       int
	}{status: 200, contentType: "image/png", bytes: 16}

	client, cleanup := newPipeServer(mm)
	client.Transport.(*http.Transport).DialTLSContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		return nil, errors.New("tls not used")
	}
	origTransport := client.Transport
	client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme == "https" && req.URL.Host == "images.invalid" {
			cloned := req.Clone(req.Context())
			u := *cloned.URL
			u.Scheme = "http"
			cloned.URL = &u
			return origTransport.RoundTrip(cloned)
		}
		return origTransport.RoundTrip(req)
	})
	defer cleanup()

	host := NewMattermostChatHost(MattermostConfig{
		BaseURL:           "http://chat.invalid",
		AdminToken:        "admin-tok",
		ControlCommandURL: "http://callback.invalid/internal/mattermost/commands/control-ui",
		Log:               logger.NewWithWriters("test", logger.LevelError, io.Discard, io.Discard),
		HTTPClient:        client,
	})

	ctx := context.Background()
	uid, warnings, err := host.EnsureUser(ctx, ChatUserInput{
		UID:         "u_1",
		Slug:        "lin",
		Email:       "lin@example.com",
		DisplayName: types.DisplayName{First: "Lin", Last: "Wu"},
		AvatarURL:   &avatarURL,
	})
	if err != nil || len(warnings) != 0 || mm.avatars[uid] != 1 {
		t.Fatalf("EnsureUser failed: uid=%s warnings=%v err=%v", uid, warnings, err)
	}

	tid, err := host.EnsureTeam(ctx, ChatTeamInput{Slug: "lin", DisplayName: "Lin's Workshop", UserID: uid})
	if err != nil || mm.teamMembers[tid][uid] != "team_user" || len(mm.commands) != 1 {
		t.Fatalf("EnsureTeam failed: tid=%s err=%v", tid, err)
	}

	mm.mu.Lock()
	publicGeneral := mm.id("channel")
	mm.channels[publicGeneral] = map[string]any{"id": publicGeneral, "team_id": tid, "name": "lin-general", "type": "O", "delete_at": float64(0)}
	mm.chanMembers[publicGeneral] = make(map[string]struct{})
	mm.mu.Unlock()
	channels, err := host.EnsureChannels(ctx, ChatChannelsInput{
		Slug: "lin", OwnerFirstName: "Lin", TeamID: tid, UserID: uid, AgentChannel: true,
	})
	if err != nil || channels.General != publicGeneral || channels.Agent == "" {
		t.Fatalf("EnsureChannels failed: %+v err=%v", channels, err)
	}
	for _, id := range []string{channels.General, channels.Agent} {
		if got := mm.channels[id]["type"]; got != "P" {
			t.Fatalf("workspace channel %s has type %v, want private", mm.channels[id]["name"], got)
		}
	}

	botID, err := host.EnsureAgentBot(ctx, ChatAgentInput{
		Slug: "lin", OwnerFirstName: "Lin", TeamID: tid, GeneralChannelID: channels.General, AgentChannelID: channels.Agent,
	})
	if err != nil || botID == "" {
		t.Fatalf("EnsureAgentBot failed: %s err=%v", botID, err)
	}

	userTok, err := host.IssueUserToken(ctx, uid)
	if err != nil || userTok == "" {
		t.Fatalf("IssueUserToken failed: %v", err)
	}
	botTok, err := host.IssueAgentToken(ctx, botID)
	if err != nil || botTok == "" {
		t.Fatalf("IssueAgentToken failed: %v", err)
	}

	mm.mu.Lock()
	if len(mm.tokens) != 2 ||
		mm.tokens[0]["user_id"] != uid || mm.tokens[0]["description"] != "Octogee workspace chat" ||
		mm.tokens[1]["user_id"] != botID || mm.tokens[1]["description"] != "Octogee coach agent (OpenClaw)" {
		t.Error("issued tokens cannot be attributed to the right account during rotation")
	}
	mm.mu.Unlock()

	httpAvatar := "http://images.invalid/lin.png"
	_, warnHTTP, err := host.EnsureUser(ctx, ChatUserInput{
		UID: "u_http", Slug: "httpuser", Email: "", DisplayName: types.DisplayName{First: "H"}, AvatarURL: &httpAvatar,
	})
	if err != nil || len(warnHTTP) != 1 || !strings.Contains(warnHTTP[0], "not an https url") {
		t.Fatalf("expected https avatar warning, got warn=%v err=%v", warnHTTP, err)
	}
	if mm.users[mm.id("user")] != nil {
		t.Fatalf("unexpected id")
	}

	mm.fail("POST", `^/users$`, 503, 1)
	_, _, err = host.EnsureUser(ctx, ChatUserInput{UID: "u_503", Slug: "err503"})
	if GetHostErrorKind(err) != HostErrorTransient {
		t.Fatalf("expected transient error for 503, got %v", err)
	}

	mm.fail("POST", `^/users$`, 400, 1)
	_, _, err = host.EnsureUser(ctx, ChatUserInput{UID: "u_400", Slug: "err400"})
	if GetHostErrorKind(err) != HostErrorTerminal {
		t.Fatalf("expected terminal error for 400, got %v", err)
	}

	missingBot := "nonexistent-bot"
	_, err = host.EnsureAgentBot(ctx, ChatAgentInput{Slug: "lin", OwnerFirstName: "Lin", TeamID: tid, ExistingBotUserID: &missingBot})
	if GetHostErrorKind(err) != HostErrorTerminal {
		t.Fatalf("expected terminal error for missing existingBotUserId, got %v", err)
	}
}

type fakeGiteaServer struct {
	teamExists   int
	mu           sync.Mutex
	nextID       int64
	accounts     map[string]map[string]any
	orgs         map[string]struct{}
	teams        map[int64]map[string]any
	teamMembers  map[int64]map[string]struct{}
	repos        map[string]map[string]any
	keys         map[string][]map[string]any
	sysContents  map[string]string
	sysMain      string
	racingErrors int
	failStatus   map[string]int
}

func newFakeGiteaServer() *fakeGiteaServer {
	return &fakeGiteaServer{
		teamExists:  http.StatusUnprocessableEntity,
		accounts:    make(map[string]map[string]any),
		orgs:        make(map[string]struct{}),
		teams:       make(map[int64]map[string]any),
		teamMembers: make(map[int64]map[string]struct{}),
		repos:       make(map[string]map[string]any),
		keys:        make(map[string][]map[string]any),
		sysContents: make(map[string]string),
		failStatus:  make(map[string]int),
	}
}

func (s *fakeGiteaServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	s.mu.Lock()
	defer s.mu.Unlock()

	if status, ok := s.failStatus[r.Method+" "+path]; ok && status > 0 {
		delete(s.failStatus, r.Method+" "+path)
		writeJSONResp(w, status, map[string]any{"message": "injected error"})
		return
	}

	var body map[string]any
	raw, _ := io.ReadAll(r.Body)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &body)
	}
	if body == nil {
		body = map[string]any{}
	}

	switch {
	case r.Method == "POST" && path == "/admin/users":
		uname, _ := body["username"].(string)
		if _, exists := s.accounts[uname]; exists {
			if s.racingErrors > 0 {
				s.racingErrors--
				writeJSONResp(w, 500, map[string]any{"message": "unique violation"})
				return
			}
			writeJSONResp(w, 422, map[string]any{"message": "user already exists"})
			return
		}
		s.accounts[uname] = map[string]any{"login": uname, "email": body["email"]}
		writeJSONResp(w, 201, s.accounts[uname])
	case r.Method == "GET" && strings.HasPrefix(path, "/users/") && !strings.Contains(strings.TrimPrefix(path, "/users/"), "/"):
		uname := strings.TrimPrefix(path, "/users/")
		acc, ok := s.accounts[uname]
		if !ok {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		writeJSONResp(w, 200, acc)
	case r.Method == "POST" && path == "/orgs":
		org, _ := body["username"].(string)
		if _, ok := s.orgs[org]; ok {
			writeJSONResp(w, 422, map[string]any{"message": "exists"})
			return
		}
		s.orgs[org] = struct{}{}
		writeJSONResp(w, 201, map[string]any{"username": org})
	case r.Method == "GET" && strings.HasPrefix(path, "/orgs/") && !strings.Contains(strings.TrimPrefix(path, "/orgs/"), "/"):
		org := strings.TrimPrefix(path, "/orgs/")
		if _, ok := s.orgs[org]; !ok {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		writeJSONResp(w, 200, map[string]any{"username": org})
	case r.Method == "POST" && strings.HasPrefix(path, "/orgs/") && strings.HasSuffix(path, "/teams"):
		org := strings.TrimSuffix(strings.TrimPrefix(path, "/orgs/"), "/teams")
		if _, ok := s.orgs[org]; !ok {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		for _, tm := range s.teams {
			if tm["org"] == org && tm["name"] == body["name"] {
				writeJSONResp(w, s.teamExists, map[string]any{"message": "exists"})
				return
			}
		}
		s.nextID++
		id := s.nextID
		tm := map[string]any{"id": id, "org": org, "name": body["name"]}
		s.teams[id] = tm
		s.teamMembers[id] = make(map[string]struct{})
		writeJSONResp(w, 201, tm)
	case r.Method == "GET" && strings.HasPrefix(path, "/orgs/") && strings.HasSuffix(path, "/teams"):
		org := strings.TrimSuffix(strings.TrimPrefix(path, "/orgs/"), "/teams")
		out := make([]any, 0)
		for _, tm := range s.teams {
			if tm["org"] == org {
				out = append(out, tm)
			}
		}
		writeJSONResp(w, 200, out)
	case r.Method == "PUT" && strings.HasPrefix(path, "/teams/") && strings.Contains(path, "/members/"):
		parts := strings.Split(strings.TrimPrefix(path, "/teams/"), "/members/")
		var tid int64
		_, _ = fmt.Sscanf(parts[0], "%d", &tid)
		uname := parts[1]
		if _, ok := s.teams[tid]; !ok {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		if _, ok := s.accounts[uname]; !ok {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		s.teamMembers[tid][uname] = struct{}{}
		w.WriteHeader(204)
	case r.Method == "POST" && strings.HasPrefix(path, "/orgs/") && strings.HasSuffix(path, "/repos"):
		org := strings.TrimSuffix(strings.TrimPrefix(path, "/orgs/"), "/repos")
		if _, ok := s.orgs[org]; !ok {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		rname, _ := body["name"].(string)
		full := org + "/" + rname
		if _, exists := s.repos[full]; exists {
			writeJSONResp(w, 409, map[string]any{"message": "exists"})
			return
		}
		s.nextID++
		rec := map[string]any{
			"id": s.nextID, "name": rname, "full_name": full,
			"private": true, "archived": false, "mirror": false, "empty": true, "default_branch": "main",
			"created_at": time.Now().UTC().Format(time.RFC3339),
			"clone_url":  "https://git.invalid/" + full + ".git",
			"ssh_url":    "ssh://git@git.invalid/" + full + ".git",
		}
		s.repos[full] = rec
		writeJSONResp(w, 201, rec)
	case r.Method == "GET" && strings.HasPrefix(path, "/repos/") && strings.HasSuffix(path, "/git/refs/heads/main"):
		if s.sysMain == "" {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		writeJSONResp(w, 200, []any{map[string]any{"ref": "refs/heads/main", "object": map[string]any{"sha": s.sysMain}}})
	case r.Method == "GET" && strings.HasPrefix(path, "/repos/") && strings.HasSuffix(path, "/branches"):
		writeJSONResp(w, 200, nil)
	case r.Method == "GET" && strings.HasPrefix(path, "/repos/") && strings.HasSuffix(path, "/tags"):
		writeJSONResp(w, 200, []any{})
	case r.Method == "POST" && strings.HasPrefix(path, "/repos/") && strings.HasSuffix(path, "/contents"):
		files, _ := body["files"].([]any)
		for _, f := range files {
			m := f.(map[string]any)
			s.sysContents[m["path"].(string)] = m["content"].(string)
		}
		sha := strings.Repeat("a", 40)
		s.sysMain = sha
		for _, rep := range s.repos {
			if strings.HasSuffix(rep["full_name"].(string), "/system_config") {
				rep["empty"] = false
			}
		}
		writeJSONResp(w, 201, map[string]any{"commit": map[string]any{"sha": sha, "parents": []any{}}})
	case r.Method == "GET" && strings.HasPrefix(path, "/repos/") && strings.Contains(path, "/contents/"):
		parts := strings.Split(path, "/contents/")
		content := s.sysContents[parts[1]]
		writeJSONResp(w, 200, map[string]any{"encoding": "base64", "content": content})
	case r.Method == "GET" && strings.HasPrefix(path, "/repos/"):
		key := strings.TrimPrefix(path, "/repos/")
		rep, ok := s.repos[key]
		if !ok {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		writeJSONResp(w, 200, rep)
	case r.Method == "GET" && strings.HasPrefix(path, "/users/") && strings.HasSuffix(path, "/keys"):
		uname := strings.TrimSuffix(strings.TrimPrefix(path, "/users/"), "/keys")
		if _, ok := s.accounts[uname]; !ok {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		list := s.keys[uname]
		if list == nil {
			list = []map[string]any{}
		}
		writeJSONResp(w, 200, list)
	case r.Method == "POST" && strings.HasPrefix(path, "/admin/users/") && strings.HasSuffix(path, "/keys"):
		uname := strings.TrimSuffix(strings.TrimPrefix(path, "/admin/users/"), "/keys")
		if _, ok := s.accounts[uname]; !ok {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		pub, _ := body["key"].(string)
		wanted := giteanaming.PublicKeyIdentity(pub)
		for _, list := range s.keys {
			for _, existing := range list {
				if giteanaming.PublicKeyIdentity(existing["key"].(string)) == wanted {
					writeJSONResp(w, 422, map[string]any{"message": "Key content has been used as non-deploy key"})
					return
				}
			}
		}
		s.nextID++
		rec := map[string]any{"id": s.nextID, "title": body["title"], "key": pub}
		s.keys[uname] = append(s.keys[uname], rec)
		writeJSONResp(w, 201, rec)
	case r.Method == "DELETE" && strings.HasPrefix(path, "/admin/users/") && strings.Contains(path, "/keys/"):
		parts := strings.Split(strings.TrimPrefix(path, "/admin/users/"), "/keys/")
		uname := parts[0]
		var kid int64
		_, _ = fmt.Sscanf(parts[1], "%d", &kid)
		list := s.keys[uname]
		var rem []map[string]any
		found := false
		for _, k := range list {
			if k["id"].(int64) == kid {
				found = true
				continue
			}
			rem = append(rem, k)
		}
		if !found {
			writeJSONResp(w, 404, map[string]any{"message": "not found"})
			return
		}
		s.keys[uname] = rem
		w.WriteHeader(204)
	default:
		writeJSONResp(w, 501, map[string]any{"message": "unrouted"})
	}
}

func TestGiteaReusesExistingBuildersTeam(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			gt := newFakeGiteaServer()
			gt.teamExists = status
			gt.orgs["lin"] = struct{}{}
			gt.teams[42] = map[string]any{"id": 42, "org": "lin", "name": "builders"}
			gt.teamMembers[42] = make(map[string]struct{})
			// Both owner checks can race with the new team's visibility.
			var visible atomic.Bool
			client, cleanup := newPipeServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/orgs/lin/teams" && !visible.Load() {
					writeJSONResp(w, http.StatusOK, []any{})
					return
				}
				gt.ServeHTTP(w, r)
			}))

			defer cleanup()
			host := NewGiteaGitHost(GiteaConfig{APIBaseURL: "http://git.invalid/api/v1", HTTPClient: client})
			if _, err := host.EnsureOwner(t.Context(), "lin", "lin"); err == nil || GetHostErrorKind(err) != HostErrorTransient {
				t.Fatalf("expected transient error while team is hidden, got %v", err)
			}
			visible.Store(true)
			owner, err := host.EnsureOwner(t.Context(), "lin", "lin")
			if err != nil || owner != "lin" {
				t.Fatalf("EnsureOwner = %q, %v", owner, err)
			}
			for _, member := range []string{"ws-lin", "gw-lin"} {
				if _, ok := gt.teamMembers[42][member]; !ok {
					t.Errorf("missing %s in existing builders team", member)
				}
			}
		})
	}
}

func TestGiteaGitHostFullFlowAndSharedConfig(t *testing.T) {
	gt := newFakeGiteaServer()
	client, cleanup := newPipeServer(gt)
	defer cleanup()

	host := NewGiteaGitHost(GiteaConfig{
		APIBaseURL: "http://git.invalid/api/v1",
		AdminToken: "git-admin-token",
		Log:        logger.NewWithWriters("test", logger.LevelError, io.Discard, io.Discard),
		HTTPClient: client,
	})

	ctx := context.Background()
	startedAt := time.Now().UnixMilli() - 1000
	owner, err := host.EnsureOwner(ctx, "lin", "")
	if err != nil || owner != "lin" {
		t.Fatalf("EnsureOwner failed: owner=%s err=%v", owner, err)
	}
	if _, ok := gt.accounts[giteanaming.GiteaUsername("lin")]; !ok {
		t.Fatalf("expected ws-lin account")
	}
	if _, ok := gt.accounts[giteanaming.GiteaGatewayUsername("lin")]; !ok {
		t.Fatalf("expected gw-lin account")
	}
	if gt.accounts[giteanaming.GiteaUsername("lin")]["email"] != placeholderemail.PlaceholderEmail("lin") {
		t.Fatalf("unexpected email for ws-lin")
	}

	wsRepo, err := host.EnsureRepository(ctx, owner, "workspace")
	if err != nil || wsRepo.CloneURL != "https://git.invalid/lin/workspace.git" {
		t.Fatalf("EnsureRepository workspace failed: %+v err=%v", wsRepo, err)
	}
	sysRepo, err := host.EnsureRepository(ctx, owner, "system-config")
	if err != nil || sysRepo.CloneURL != "https://git.invalid/lin/system_config.git" {
		t.Fatalf("EnsureRepository system-config failed: %+v err=%v", sysRepo, err)
	}

	gitCreatedAt := time.Now().UnixMilli() + 2000
	commit, err := host.InitializeSharedSystemConfig(ctx, owner, startedAt, gitCreatedAt)
	if err != nil || commit == nil || *commit != strings.Repeat("a", 40) {
		t.Fatalf("InitializeSharedSystemConfig failed: commit=%v err=%v", commit, err)
	}
	if got := gt.sysContents["openclaw.json"]; got != base64.StdEncoding.EncodeToString([]byte("{}\n")) {
		t.Fatalf("unexpected openclaw.json content: %s", got)
	}
	replay, err := host.InitializeSharedSystemConfig(ctx, owner, startedAt, gitCreatedAt)
	if err != nil || replay != nil {
		t.Fatalf("expected nil commit on replay, got %v err=%v", replay, err)
	}

	keyA := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGatewayKeyOne gateway"
	if err := host.RegisterKey(ctx, owner, keyA, "gw-1/pod-a"); err != nil {
		t.Fatalf("RegisterKey failed: %v", err)
	}
	listed, err := host.ListKeys(ctx, owner, []string{"gw-1/pod-a"})
	if err != nil || len(listed) != 1 || listed[0].Holder == nil || *listed[0].Holder != "gw-1/pod-a" {
		t.Fatalf("ListKeys failed: %+v err=%v", listed, err)
	}
	if err := host.RegisterKey(ctx, owner, keyA, "gw-2/pod-b"); err != nil {
		t.Fatalf("RegisterKey move failed: %v", err)
	}
	if err := host.ReleaseKey(ctx, owner, keyA, "gw-2/pod-b"); err != nil {
		t.Fatalf("ReleaseKey failed: %v", err)
	}
	if len(gt.keys[giteanaming.GiteaUsername("lin")]) != 0 {
		t.Fatalf("expected all keys released")
	}

	_, _ = host.EnsureOwner(ctx, "ada", "")
	gt.keys[giteanaming.GiteaUsername("ada")] = []map[string]any{
		{"id": int64(999), "title": "laptop", "key": keyA},
	}
	err = host.RegisterKey(ctx, "lin", keyA, "gw-1/pod-a")
	var he *HostError
	if !errors.As(err, &he) || he.Kind != HostErrorTerminal || he.Code != HostErrorKeyHeldElsewhere {
		t.Fatalf("expected terminal key-held-elsewhere error, got %v", err)
	}
}
