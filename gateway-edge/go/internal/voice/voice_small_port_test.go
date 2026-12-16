package voice

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestSpeechTextKeepsAWordBoundaryWhereAnInlineTagWasRemoved(t *testing.T) {
	if got := PrepareSpeechText("Left<br>right"); got != "Left right." {
		t.Fatalf("prepared %q", got)
	}
}

func TestSentenceChunkerHoldsATerminalLookingTailUntilItIsComplete(t *testing.T) {
	var c SentenceChunker
	steps := []struct {
		push string
		want []string
	}{
		{"First sentence here. It measures 3.", []string{"First sentence here."}},
		{"50 meters. ", []string{"It measures 3.50 meters."}},
		{"Second one too!", nil},
	}
	for _, s := range steps {
		if got := c.Push(s.push); !reflect.DeepEqual(got, s.want) && !(len(got) == 0 && len(s.want) == 0) {
			t.Fatalf("push %q emitted %q", s.push, got)
		}
	}
	if got := c.Flush(); !reflect.DeepEqual(got, []string{"Second one too!"}) {
		t.Fatalf("flush emitted %q", got)
	}
}

func TestVadFramerEmitsFixedFramesAndCarriesTheRemainder(t *testing.T) {
	var f VadFramer
	first := make([]byte, 600*2)
	binary.LittleEndian.PutUint16(first, 16384)
	if got := f.Push(first); len(got) != 1 || got[0][0] != 0.5 {
		t.Fatalf("first push %d frames", len(got))
	}
	frames := f.Push(make([]byte, 424*2))
	if len(frames) != 1 || len(frames[0]) != VADFrameSamples {
		t.Fatalf("second push %d frames", len(frames))
	}
	if got := f.Push(nil); len(got) != 0 {
		t.Fatalf("empty push %d frames", len(got))
	}
	f.Reset()
	if got := f.Push(make([]byte, 511*2)); len(got) != 0 {
		t.Fatalf("a reset framer kept its remainder: %d frames", len(got))
	}
}

func TestVoiceEventRelayRefusesWrongCredentialsAndMalformedEventsWithoutFanout(t *testing.T) {
	relay, err := NewVoiceEventRelay("gateway-token", 30*time.Second, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []BrainEvent
	stop := relay.Source("octogee-alice-coach").Subscribe(func(ev BrainEvent) { got = append(got, ev) })
	defer stop()
	post := func(auth, body string) int {
		req := httptest.NewRequest(http.MethodPost, VoiceEventRelayPath, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:4321"
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		relay.ServeHTTP(rec, req)
		return rec.Code
	}
	valid := `{"schemaVersion":1,"agentId":"octogee-alice-coach","event":{"kind":"agent","runId":"run-1","stream":"lifecycle","ts":1,"sessionKey":"sk-1","data":{"phase":"start"}}}`
	if code := post("Bearer wrong", valid); code != http.StatusUnauthorized {
		t.Fatalf("wrong credential answered %d", code)
	}
	if code := post("Bearer gateway-token", `{"schemaVersion":1,"agentId":"octogee-alice-coach","event":{"kind":"agent"}}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("malformed event answered %d", code)
	}
	if len(got) != 0 {
		t.Fatalf("fanned out %v", got)
	}
}

type steppedSource struct {
	mu        sync.Mutex
	listeners []func(BrainEvent)
}

func (s *steppedSource) Subscribe(fn func(BrainEvent)) func() {
	s.mu.Lock()
	s.listeners = append(s.listeners, fn)
	s.mu.Unlock()
	return func() {}
}

func (s *steppedSource) emit(ev BrainEvent) {
	s.mu.Lock()
	ls := append([]func(BrainEvent){}, s.listeners...)
	s.mu.Unlock()
	for _, l := range ls {
		l(ev)
	}
}

type heldPosts struct {
	entered chan struct{}
	release chan struct{}
}

func (p *heldPosts) CreatePost(context.Context, string, string, string) (string, error) {
	close(p.entered)
	<-p.release
	return "post-1", nil
}

func TestMattermostBrainKeepsTheReceiptAndFirstWordsThatArriveBeforeThePostReturns(t *testing.T) {
	const key = "agent:octogee-alice-coach:mattermost:channel:chan1"
	src := &steppedSource{}
	posts := &heldPosts{entered: make(chan struct{}), release: make(chan struct{})}
	brain := NewMattermostBrain(MattermostBrainOptions{Posts: posts, Events: src, ExpectedSessionKey: key, ReplyStartTimeout: 5 * time.Second})
	var mu sync.Mutex
	var started []string
	var deltas []string
	done := make(chan BrainReplyResult, 1)
	handlers := BrainReplyHandlers{
		OnRunStarted: func(id string) { mu.Lock(); started = append(started, id); mu.Unlock() },
		OnDelta:      func(d string) { mu.Lock(); deltas = append(deltas, d); mu.Unlock() },
		OnDone:       func(r BrainReplyResult) { done <- r },
	}
	asked := make(chan error, 1)
	go func() {
		_, err := brain.Ask(context.Background(), "chan1", "hello", "t1", handlers)
		asked <- err
	}()
	<-posts.entered
	src.emit(BrainEvent{Kind: "inbound", MessageID: "post-1", SessionKey: key, TS: 1})
	src.emit(BrainEvent{Kind: "agent", RunID: "run-1", Stream: "lifecycle", SessionKey: key, TS: 2, Data: map[string]any{"phase": "start"}})
	src.emit(BrainEvent{Kind: "agent", RunID: "run-1", Stream: "assistant", SessionKey: key, TS: 3, Data: map[string]any{"text": "Hi Mom."}})
	close(posts.release)
	if err := <-asked; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if !reflect.DeepEqual(started, []string{"run-1"}) || !reflect.DeepEqual(deltas, []string{"Hi Mom."}) {
		mu.Unlock()
		t.Fatalf("started %v deltas %q", started, deltas)
	}
	mu.Unlock()
	src.emit(BrainEvent{Kind: "agent", RunID: "run-1", Stream: "assistant", SessionKey: key, TS: 4, Data: map[string]any{"text": "Hi Mom. How are you?"}})
	src.emit(BrainEvent{Kind: "agent", RunID: "run-1", Stream: "lifecycle", SessionKey: key, TS: 5, Data: map[string]any{"phase": "end"}})
	select {
	case r := <-done:
		if r != (BrainReplyResult{Text: "Hi Mom. How are you?", Status: "complete", RunID: "run-1"}) {
			t.Fatalf("done %+v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reply never finished")
	}
}

func TestNativeVoiceInterruptionReportsANativeRefusalAndClosesItsConnection(t *testing.T) {
	ln := ws.NewPipeListener()
	t.Cleanup(func() { _ = ln.Close() })
	closed := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer close(closed)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			id := strings.SplitN(strings.SplitN(string(data), `"id":"`, 2)[1], `"`, 2)[0]
			_ = conn.WriteText(`{"type":"res","id":"` + id + `","ok":false,"error":{"code":"FORBIDDEN","message":"permission changed"}}`)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	open := func(ctx context.Context, _ openclawrpc.NativeUserSocketOptions) (*openclawrpc.NativeUserSocket, error) {
		conn, _, err := ws.Dial(ctx, "ws://openclaw.test/", ws.DialOptions{DialContext: ln.DialContext})
		if err != nil {
			return nil, err
		}
		return &openclawrpc.NativeUserSocket{Conn: conn, RPC: openclawrpc.AttachUpstreamRPCClient(conn, 5*time.Second)}, nil
	}
	_, err := InterruptNativeVoiceRun(context.Background(), NativeVoiceRun{UID: "u1", GatewayID: "gw1", AgentID: "scout", SessionKey: "agent:scout:mattermost:channel:channel1", RunID: "run1"}, nil, open)
	if err == nil || !strings.Contains(err.Error(), "permission changed") {
		t.Fatalf("interruption error %v", err)
	}
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("native connection left open")
	}
}
