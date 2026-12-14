package chatproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type fakeChatSocket struct {
	frames chan []byte
	mu     sync.Mutex
	writes []string
	closed bool
}

func newFakeChatSocket() *fakeChatSocket { return &fakeChatSocket{frames: make(chan []byte, 64)} }

func (s *fakeChatSocket) ReadMessage() (ws.Opcode, []byte, error) {
	frame, ok := <-s.frames
	if !ok {
		return 0, nil, io.EOF
	}
	return ws.OpcodeText, frame, nil
}

func (s *fakeChatSocket) WriteText(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, text)
	return nil
}

func (s *fakeChatSocket) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.frames)
	}
	return nil
}

func (s *fakeChatSocket) written() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.writes...)
}

func (s *fakeChatSocket) send(t *testing.T, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	s.frames <- raw
}

func (s *fakeChatSocket) post(t *testing.T, event string, post map[string]any) {
	inner, _ := json.Marshal(post)
	s.send(t, map[string]any{"event": event, "data": map[string]any{"post": string(inner)}})
}

func (s *fakeChatSocket) reaction(t *testing.T, reaction map[string]any, channelID string) {
	inner, _ := json.Marshal(reaction)
	s.send(t, map[string]any{"event": "reaction_added", "data": map[string]any{"reaction": string(inner)}, "broadcast": map[string]any{"channel_id": channelID}})
}

type listenerHarness struct {
	listeners *ChatActivityListeners
	sockets   chan *fakeChatSocket
	reports   chan ChatActivityReport
}

func newListenerHarness(t *testing.T) *listenerHarness {
	h := &listenerHarness{sockets: make(chan *fakeChatSocket, 16), reports: make(chan ChatActivityReport, 64)}
	h.listeners = NewChatActivityListeners(ChatActivityListenerConfig{
		Dial: func(ctx context.Context) (ChatActivitySocket, error) {
			s := newFakeChatSocket()
			h.sockets <- s
			return s, nil
		},
		OnActivity: func(r ChatActivityReport) { h.reports <- r },
		Log:        func(string, string) {},
		Backoff:    []time.Duration{time.Millisecond},
	})
	t.Cleanup(h.listeners.Stop)
	return h
}

func (h *listenerHarness) nextSocket(t *testing.T) *fakeChatSocket {
	t.Helper()
	select {
	case s := <-h.sockets:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("no socket dialed")
		return nil
	}
}

func (h *listenerHarness) loggedIn(t *testing.T) *fakeChatSocket {
	t.Helper()
	s := h.nextSocket(t)
	s.send(t, map[string]any{"status": "OK", "seq_reply": 1})
	return s
}

func (h *listenerHarness) nextReport(t *testing.T) ChatActivityReport {
	t.Helper()
	select {
	case r := <-h.reports:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no report")
		return ChatActivityReport{}
	}
}

func (h *listenerHarness) noReport(t *testing.T) {
	t.Helper()
	select {
	case r := <-h.reports:
		t.Fatalf("unexpected report %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestChatActivityListenerLogsInWithTheAgentToken(t *testing.T) {
	h := newListenerHarness(t)
	h.listeners.Add("coach-1", "pat-1")
	s := h.nextSocket(t)
	waitFor(t, func() bool { return len(s.written()) == 1 })
	var challenge map[string]any
	if err := json.Unmarshal([]byte(s.written()[0]), &challenge); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"seq": float64(1), "action": "authentication_challenge", "data": map[string]any{"token": "pat-1"}}
	if !reflect.DeepEqual(challenge, want) {
		t.Fatalf("challenge %v", challenge)
	}
}

func TestChatActivityListenerReportsHumanPostsAndReactions(t *testing.T) {
	h := newListenerHarness(t)
	h.listeners.Add("coach-1", "pat-1")
	s := h.loggedIn(t)
	s.post(t, "posted", map[string]any{"id": "post-9", "channel_id": "channel-1", "user_id": "guest-1", "type": ""})
	if got := h.nextReport(t); got != (ChatActivityReport{Kind: "post", ChannelID: "channel-1", PostID: "post-9", MMUserID: "guest-1"}) {
		t.Fatalf("post report %+v", got)
	}
	s.reaction(t, map[string]any{"user_id": "builder-1", "post_id": "post-1", "emoji_name": "+1", "create_at": 42}, "channel-1")
	if got := h.nextReport(t); got != (ChatActivityReport{Kind: "reaction", ChannelID: "channel-1", PostID: "post-1", MMUserID: "builder-1", EmojiName: "+1", CreatedAt: "42"}) {
		t.Fatalf("reaction report %+v", got)
	}
}

func TestChatActivityListenerIgnoresAgentEditsBotsAndSystemPosts(t *testing.T) {
	h := newListenerHarness(t)
	h.listeners.Add("coach-1", "pat-1")
	s := h.loggedIn(t)
	base := map[string]any{"id": "post-1", "channel_id": "channel-1", "user_id": "coach-1"}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for key, value := range base {
			m[key] = value
		}
		m[k] = v
		return m
	}
	s.post(t, "posted", base)
	s.reaction(t, map[string]any{"user_id": "coach-1", "post_id": "post-1", "emoji_name": "eyes", "create_at": 1}, "channel-1")
	s.reaction(t, map[string]any{"user_id": "builder-1", "post_id": "post-1", "emoji_name": "eyes"}, "channel-1")
	s.reaction(t, map[string]any{"user_id": "builder-1", "post_id": "post-1", "emoji_name": "eyes", "create_at": 1}, "")
	s.post(t, "post_edited", with("user_id", "builder-1"))
	s.post(t, "posted", with("type", "system_join_channel"))
	s.post(t, "posted", with("type", nil))
	s.post(t, "posted", map[string]any{"id": "post-5", "channel_id": "channel-1", "user_id": "agent-2", "props": map[string]any{"from_bot": "true"}})
	s.send(t, map[string]any{"event": "posted", "data": map[string]any{"post": 7}})
	h.noReport(t)
}

func TestChatActivityListenerDecodesOnlyPostAndReactionEvents(t *testing.T) {
	h := newListenerHarness(t)
	h.listeners.Add("coach-1", "pat-1")
	s := h.loggedIn(t)
	edited, _ := json.Marshal(map[string]any{"id": "post-1", "channel_id": "channel-1", "user_id": "coach-1", "message": "streaming"})
	for range 25 {
		s.send(t, map[string]any{"event": "post_edited", "data": map[string]any{"post": string(edited)}})
		s.send(t, map[string]any{"event": "typing", "data": map[string]any{"parent_id": ""}, "broadcast": map[string]any{"channel_id": "channel-1"}})
	}
	s.post(t, "posted", map[string]any{"id": "post-2", "channel_id": "channel-1", "user_id": "guest-1"})
	s.reaction(t, map[string]any{"user_id": "guest-1", "post_id": "post-2", "emoji_name": "tada", "create_at": 7}, "channel-1")
	h.nextReport(t)
	h.nextReport(t)
	if got := h.listeners.innerDecodes.Load(); got != 2 {
		t.Fatalf("decoded %d inner payloads, want 2", got)
	}
}

func TestChatActivityListenerMarksARejectedLoginAndReconnects(t *testing.T) {
	h := newListenerHarness(t)
	h.listeners.Add("coach-1", "pat-1")
	h.loggedIn(t)
	waitFor(t, func() bool { return !h.listeners.NeedsIdentity("coach-1") })

	first := h.nextSocketAfterClose(t)
	first.send(t, map[string]any{"status": "FAIL", "seq_reply": 1, "error": map[string]any{"id": "api.web_socket_router.not_authenticated.app_error"}})
	second := h.nextSocket(t)
	if !h.listeners.NeedsIdentity("coach-1") {
		t.Fatal("rejected login does not ask for a fresh identity")
	}
	second.send(t, map[string]any{"status": "OK", "seq_reply": 1})
	waitFor(t, func() bool { return !h.listeners.NeedsIdentity("coach-1") })
	second.post(t, "posted", map[string]any{"id": "post-3", "channel_id": "channel-1", "user_id": "guest-1"})
	if got := h.nextReport(t); got.PostID != "post-3" {
		t.Fatalf("report after reconnect %+v", got)
	}
}

func (h *listenerHarness) nextSocketAfterClose(t *testing.T) *fakeChatSocket {
	t.Helper()
	h.listeners.mu.Lock()
	agent := h.listeners.agents["coach-1"]
	h.listeners.mu.Unlock()
	agent.mu.Lock()
	current := agent.socket
	agent.mu.Unlock()
	_ = current.Close()
	return h.nextSocket(t)
}

func TestChatActivityListenerResetsBackoffAfterALogin(t *testing.T) {
	var dials []time.Time
	var mu sync.Mutex
	sockets := make(chan *fakeChatSocket, 16)
	listeners := NewChatActivityListeners(ChatActivityListenerConfig{
		Dial: func(ctx context.Context) (ChatActivitySocket, error) {
			mu.Lock()
			dials = append(dials, time.Now())
			n := len(dials)
			mu.Unlock()
			if n <= 3 {
				return nil, errors.New("connection refused")
			}
			s := newFakeChatSocket()
			sockets <- s
			return s, nil
		},
		OnActivity: func(ChatActivityReport) {},
		Log:        func(string, string) {},
		Backoff:    []time.Duration{time.Millisecond, time.Hour},
	})
	defer listeners.Stop()
	listeners.Add("coach-1", "pat-1")
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	if len(dials) != 2 {
		mu.Unlock()
		t.Fatalf("dialed %d times before the long backoff, want 2", len(dials))
	}
	mu.Unlock()
	listeners.Stop()

	dials = nil
	listeners = NewChatActivityListeners(ChatActivityListenerConfig{
		Dial: func(ctx context.Context) (ChatActivitySocket, error) {
			s := newFakeChatSocket()
			mu.Lock()
			dials = append(dials, time.Now())
			mu.Unlock()
			sockets <- s
			return s, nil
		},
		OnActivity: func(ChatActivityReport) {},
		Log:        func(string, string) {},
		Backoff:    []time.Duration{time.Millisecond, time.Hour},
	})
	defer listeners.Stop()
	listeners.Add("coach-1", "pat-1")
	for range 3 {
		var s *fakeChatSocket
		select {
		case s = <-sockets:
		case <-time.After(5 * time.Second):
			t.Fatal("a socket that logged in was not reconnected at the first backoff step")
		}
		s.send(t, map[string]any{"status": "OK", "seq_reply": 1})
		waitFor(t, func() bool { return !listeners.NeedsIdentity("coach-1") })
		_ = s.Close()
	}
	select {
	case <-sockets:
	case <-time.After(5 * time.Second):
		t.Fatal("a socket that logged in was not reconnected at the first backoff step")
	}
}

func TestChatActivityListenerReplacesTokenAndRemovesAgents(t *testing.T) {
	h := newListenerHarness(t)
	h.listeners.Add("coach-1", "pat-1")
	first := h.loggedIn(t)
	h.listeners.Add("coach-1", "pat-1")
	select {
	case <-h.sockets:
		t.Fatal("same token opened a second socket")
	case <-time.After(30 * time.Millisecond):
	}
	h.listeners.Add("coach-1", "pat-2")
	second := h.nextSocket(t)
	first.mu.Lock()
	closed := first.closed
	first.mu.Unlock()
	if !closed {
		t.Fatal("replaced token kept the old socket open")
	}
	waitFor(t, func() bool { return len(second.written()) == 1 })
	if w := second.written()[0]; !json.Valid([]byte(w)) || !strings.Contains(w, `"pat-2"`) {
		t.Fatalf("challenge %s", w)
	}
	h.listeners.Remove("coach-1")
	second.mu.Lock()
	closed = second.closed
	second.mu.Unlock()
	if !closed || !h.listeners.NeedsIdentity("coach-1") {
		t.Fatal("removed agent kept its socket")
	}
	select {
	case <-h.sockets:
		t.Fatal("removed agent reconnected")
	case <-time.After(30 * time.Millisecond):
	}
}

type demandBrokerFunc func(ctx context.Context, report ChatActivityReport) (ChatDemandResult, error)

func (f demandBrokerFunc) RequestChatActivityDemand(ctx context.Context, report ChatActivityReport) (ChatDemandResult, error) {
	return f(ctx, report)
}

type logLine struct{ level, message string }

func newTestReporter(outcomes []any) (*ChatDemandReporter, *[]ChatActivityReport, *[]logLine, *time.Time) {
	var calls []ChatActivityReport
	var logs []logLine
	now := time.Unix(0, 0)
	r := NewChatDemandReporter(demandBrokerFunc(func(_ context.Context, report ChatActivityReport) (ChatDemandResult, error) {
		calls = append(calls, report)
		if len(outcomes) == 0 {
			return ChatDemandResult{Recorded: true}, nil
		}
		next := outcomes[0]
		outcomes = outcomes[1:]
		if err, ok := next.(error); ok {
			return ChatDemandResult{}, err
		}
		return next.(ChatDemandResult), nil
	}), func(level, message string) { logs = append(logs, logLine{level, message}) })
	r.window = time.Second
	r.now = func() time.Time { return now }
	return r, &calls, &logs, &now
}

var reactionReport = ChatActivityReport{Kind: "reaction", ChannelID: "channel-1", PostID: "post-1", MMUserID: "guest-1", EmojiName: "tada", CreatedAt: "42"}

func TestChatDemandReportsEachChannelOncePerWindow(t *testing.T) {
	r, calls, _, now := newTestReporter(nil)
	ctx := context.Background()
	r.Report(ctx, reactionReport)
	second := reactionReport
	second.PostID = "post-2"
	r.Report(ctx, second)
	other := reactionReport
	other.ChannelID = "channel-2"
	r.Report(ctx, other)
	*now = now.Add(999 * time.Millisecond)
	r.Report(ctx, reactionReport)
	if len(*calls) != 2 {
		t.Fatalf("calls %d, want 2", len(*calls))
	}
	*now = now.Add(time.Millisecond)
	r.Report(ctx, reactionReport)
	if len(*calls) != 3 {
		t.Fatalf("calls %d, want 3", len(*calls))
	}
}

func TestChatDemandReopensTheChannelAfterAFailureOrANonHumanAuthor(t *testing.T) {
	r, calls, logs, _ := newTestReporter([]any{
		errors.New("broker HTTP 503"),
		ChatDemandResult{Reason: "actor-not-human"},
		ChatDemandResult{Reason: "owner-not-disposable-builder"},
	})
	for range 4 {
		r.Report(context.Background(), reactionReport)
	}
	if len(*calls) != 3 {
		t.Fatalf("calls %d, want 3", len(*calls))
	}
	if len(*logs) != 1 || (*logs)[0].level != "warn" || !strings.Contains((*logs)[0].message, "broker HTTP 503") {
		t.Fatalf("logs %+v", *logs)
	}
}

func TestChatDemandLogsTheMissingRouteOnce(t *testing.T) {
	unavailable := ChatDemandResult{Reason: ChatDemandUnavailable}
	r, calls, logs, now := newTestReporter([]any{unavailable, unavailable, unavailable})
	r.Report(context.Background(), reactionReport)
	*now = now.Add(2 * time.Second)
	for _, channel := range []string{"channel-2", "channel-3"} {
		next := reactionReport
		next.ChannelID = channel
		r.Report(context.Background(), next)
	}
	if len(*calls) != 3 || len(*logs) != 1 || (*logs)[0].level != "info" || !strings.Contains((*logs)[0].message, "chat demand route is absent") {
		t.Fatalf("calls %d logs %+v", len(*calls), *logs)
	}
}

func TestChatDemandBrokerWire(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("synthetic-gateway"), 0o600); err != nil {
		t.Fatal(err)
	}
	var bodies []map[string]any
	responses := []struct {
		status int
		body   string
	}{
		{200, `{"recorded":true}`},
		{202, `{"recorded":false,"reason":"actor-not-human"}`},
		{404, `{"error":"not_found"}`},
		{404, `not here`},
		{200, `nope`},
		{409, `{"error":"conflict"}`},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != ChatDemandPath || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-K8s-Sa-Token") != "synthetic-gateway" {
			t.Errorf("request %s %s headers %v", r.Method, r.URL.Path, r.Header)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		next := responses[0]
		responses = responses[1:]
		w.WriteHeader(next.status)
		_, _ = w.Write([]byte(next.body))
	}))
	defer srv.Close()
	broker := NewHTTPRuntimeBroker(srv.URL, "gateway-alice", srv.Client(), tokenPath, func(k string) string {
		if k == "OPENCLAW_RUNTIME_BROKER_URL" {
			return srv.URL
		}
		return ""
	})
	ctx := context.Background()
	post := ChatActivityReport{Kind: "post", ChannelID: "channel-1", PostID: "post-1", MMUserID: "guest-1"}

	if got, err := broker.RequestChatActivityDemand(ctx, post); err != nil || got != (ChatDemandResult{Recorded: true}) {
		t.Fatalf("200: %+v %v", got, err)
	}
	if got, err := broker.RequestChatActivityDemand(ctx, reactionReport); err != nil || got != (ChatDemandResult{Reason: "actor-not-human"}) {
		t.Fatalf("202: %+v %v", got, err)
	}
	if got, err := broker.RequestChatActivityDemand(ctx, post); err != nil || got.Reason != "channel-not-found" {
		t.Fatalf("404 not_found: %+v %v", got, err)
	}
	if got, err := broker.RequestChatActivityDemand(ctx, post); err != nil || got.Reason != ChatDemandUnavailable {
		t.Fatalf("404 route: %+v %v", got, err)
	}
	if _, err := broker.RequestChatActivityDemand(ctx, post); err == nil {
		t.Fatal("malformed 200 accepted")
	}
	if _, err := broker.RequestChatActivityDemand(ctx, post); err == nil {
		t.Fatal("409 accepted")
	}
	wantPost := map[string]any{"gatewayId": "gateway-alice", "kind": "post", "channelId": "channel-1", "postId": "post-1", "mmUserId": "guest-1"}
	wantReaction := map[string]any{"gatewayId": "gateway-alice", "kind": "reaction", "channelId": "channel-1", "postId": "post-1", "mmUserId": "guest-1", "emojiName": "tada", "createdAt": float64(42)}
	if !reflect.DeepEqual(bodies[0], wantPost) || !reflect.DeepEqual(bodies[1], wantReaction) {
		t.Fatalf("bodies %v", bodies[:2])
	}
}

func TestChatDemandKeepsTheWindowClosedAfterADefinitiveRefusal(t *testing.T) {
	for _, tc := range []struct {
		err    error
		closed bool
	}{
		{&BrokerError{Status: 403, Message: "broker HTTP 403"}, true},
		{&BrokerError{Status: 409, Message: "broker HTTP 409"}, true},
		{&BrokerError{Status: 503, Message: "broker HTTP 503"}, false},
		{&BrokerError{Status: 500, Message: "broker HTTP 500"}, false},
		{errors.New("connection reset"), false},
	} {
		r, calls, logs, _ := newTestReporter([]any{tc.err, tc.err, tc.err})
		for range 3 {
			r.Report(context.Background(), reactionReport)
		}
		want := 3
		if tc.closed {
			want = 1
		}
		if len(*calls) != want || len(*logs) != want {
			t.Fatalf("%v: %d calls and %d warnings, want %d", tc.err, len(*calls), len(*logs), want)
		}
	}
}
