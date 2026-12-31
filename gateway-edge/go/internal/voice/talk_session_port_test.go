package voice

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type talkSTT struct {
	events  SttStreamEvents
	mu      sync.Mutex
	ended   bool
	aborted bool
}

func (s *talkSTT) SendAudio([]byte) {}
func (s *talkSTT) End()             { s.mu.Lock(); s.ended = true; s.mu.Unlock() }
func (s *talkSTT) Abort()           { s.mu.Lock(); s.aborted = true; s.mu.Unlock() }

type talkRelay struct {
	mu      sync.Mutex
	stts    []*talkSTT
	spoken  []string
	ttsFail bool
}

func (r *talkRelay) OpenSTT(events SttStreamEvents) SttStream {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &talkSTT{events: events}
	r.stts = append(r.stts, s)
	return s
}

func (r *talkRelay) TTS(_ context.Context, req TTSRequest, onChunk func([]byte) error) error {
	r.mu.Lock()
	r.spoken = append(r.spoken, req.Text)
	fail := r.ttsFail
	r.mu.Unlock()
	if fail {
		return errors.New("tts down")
	}
	return onChunk(make([]byte, 4800))
}

func (r *talkRelay) last() *talkSTT {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stts[len(r.stts)-1]
}

type talkVAD struct{ prob atomic.Value }

func (v *talkVAD) Process([]float32) float64 {
	p, _ := v.prob.Load().(float64)
	return p
}
func (v *talkVAD) Reset() {}

type talkPosts struct {
	relay *VoiceEventRelay
	mu    sync.Mutex
	posts []string
	fail  bool
	reply string
}

func (p *talkPosts) CreatePost(_ context.Context, _, text, _ string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail {
		p.fail = false
		return "", errors.New("chat unavailable")
	}
	p.posts = append(p.posts, text)
	id := fmt.Sprintf("post-%d", len(p.posts))
	run := fmt.Sprintf("run-%d", len(p.posts))
	reply := p.reply
	if reply != "" {
		go func() {
			for i, ev := range []BrainEvent{
				{Kind: "inbound", MessageID: id, SessionKey: "sk-1"},
				{Kind: "agent", RunID: run, Stream: "lifecycle", SessionKey: "sk-1", Data: map[string]any{"phase": "start"}},
				{Kind: "agent", RunID: run, Stream: "assistant", SessionKey: "sk-1", Data: map[string]any{"delta": reply}},
				{Kind: "agent", RunID: run, Stream: "lifecycle", SessionKey: "sk-1", Data: map[string]any{"phase": "end"}},
			} {
				ev.TS = float64(i + 1)
				p.relay.Publish("octogee-alice-coach", ev)
			}
		}()
	}
	return id, nil
}

type talkHarness struct {
	session *TalkSession
	relay   *talkRelay
	posts   *talkPosts
	vad     *talkVAD
	mu      sync.Mutex
	events  []map[string]any
}

func newTalkHarness(t *testing.T, start bool) *talkHarness {
	t.Helper()
	events, err := NewVoiceEventRelay("gw-secret", 30*time.Second, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &talkHarness{relay: &talkRelay{}, vad: &talkVAD{}}
	h.posts = &talkPosts{relay: events, reply: "Something nice for you."}
	h.session = NewTalkSession(TalkSessionDeps{
		SessionID: "s1",
		Send: func(ev map[string]any) {
			h.mu.Lock()
			h.events = append(h.events, ev)
			h.mu.Unlock()
		},
		SendAudio: func([]byte) {},
		Relay:     h.relay,
		VAD:       h.vad,
		CreateBrain: func() *MattermostBrain {
			return NewMattermostBrain(MattermostBrainOptions{
				Posts: h.posts, Events: events.Source("octogee-alice-coach"), ExpectedSessionKey: "sk-1",
				ReplyStartTimeout: 200 * time.Millisecond,
			})
		},
		Engines:      VoiceEngines{STT: "fake-stt", TTS: "fake-tts"},
		Capabilities: defaultTalkCapabilities(),
	})
	t.Cleanup(h.session.Close)
	if start {
		h.text(`{"type":"session.start","protocol":1,"mode":"converse","channelId":"` + fallbackChannelID + `","threadRootPostId":"` + fallbackThreadID + `","settings":{"handsFreeMs":0}}`)
	}
	return h
}

func (h *talkHarness) text(raw string) { _ = h.session.HandleText(raw) }

func (h *talkHarness) mark() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.events)
}

func (h *talkHarness) waitFor(t *testing.T, from int, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		for _, ev := range h.events[from:] {
			if match(ev) {
				h.mu.Unlock()
				return ev
			}
		}
		h.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t.Fatalf("expected event not sent; got %v", h.events[from:])
	return nil
}

func (h *talkHarness) waitState(t *testing.T, from int, state string) {
	t.Helper()
	h.waitFor(t, from, func(ev map[string]any) bool { return ev["type"] == "state" && ev["state"] == state })
	deadline := time.Now().Add(3 * time.Second)
	for h.session.CurrentState() != state {
		if time.Now().After(deadline) {
			t.Fatalf("state %s, want %s", h.session.CurrentState(), state)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func recoverableError(code string) func(map[string]any) bool {
	return func(ev map[string]any) bool {
		return ev["type"] == "error" && ev["code"] == code && ev["recoverable"] == true
	}
}

func TestTalkSessionRefusesMalformedMessagesAndControlBeforeStart(t *testing.T) {
	h := newTalkHarness(t, false)
	h.text("{nope")
	h.text(`{"type":"listen.start"}`)
	h.mu.Lock()
	defer h.mu.Unlock()
	var codes []any
	for _, ev := range h.events {
		codes = append(codes, ev["code"])
	}
	if !reflect.DeepEqual(codes, []any{"bad_message", "session_not_started"}) {
		t.Fatalf("events %v", h.events)
	}
	if len(h.relay.stts) != 0 {
		t.Fatal("listened before the session started")
	}
}

func TestTalkSessionCommitEndsTheUtteranceAndListenStopAbandonsIt(t *testing.T) {
	h := newTalkHarness(t, true)
	h.vad.prob.Store(0.9)
	h.text(`{"type":"listen.start"}`)
	from := h.mark()
	h.session.HandleAudio(make([]byte, 10*VADFrameSamples*2))
	h.waitFor(t, from, func(ev map[string]any) bool { return ev["type"] == "vad" && ev["speaking"] == true })
	from = h.mark()
	h.text(`{"type":"turn.commit"}`)
	committed := h.relay.last()
	committed.mu.Lock()
	ended := committed.ended
	committed.mu.Unlock()
	if !ended {
		t.Fatal("commit did not end the utterance")
	}
	h.waitState(t, from, "thinking")

	h.text(`{"type":"listen.start"}`)
	from = h.mark()
	h.text(`{"type":"listen.stop"}`)
	stopped := h.relay.last()
	stopped.mu.Lock()
	aborted := stopped.aborted
	stopped.mu.Unlock()
	if stopped == committed || !aborted {
		t.Fatal("listen.stop did not abandon the new utterance")
	}
	h.waitState(t, from, "idle")
}

func TestTalkSessionReportsEachFailureAsRecoverableAndReturnsToIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTalkHarness(t, true)

		h.text(`{"type":"listen.start"}`)
		from := h.mark()
		h.relay.last().events.OnError(errors.New("relay down"))
		h.waitFor(t, from, recoverableError("stt_failed"))
		h.waitState(t, from, "idle")

		h.posts.mu.Lock()
		h.posts.fail = true
		h.posts.mu.Unlock()
		h.text(`{"type":"listen.start"}`)
		from = h.mark()
		h.relay.last().events.OnFinal("Hi")
		h.waitFor(t, from, recoverableError("brain_failed"))
		h.waitState(t, from, "idle")

		h.posts.mu.Lock()
		h.posts.reply = ""
		h.posts.mu.Unlock()
		h.text(`{"type":"listen.start"}`)
		from = h.mark()
		h.relay.last().events.OnFinal("Hi again")
		h.waitFor(t, from, recoverableError("reply_timeout"))
		h.waitState(t, from, "idle")

		h.posts.mu.Lock()
		h.posts.reply = "A full sentence for you."
		h.posts.mu.Unlock()
		h.relay.mu.Lock()
		h.relay.ttsFail = true
		h.relay.mu.Unlock()
		h.text(`{"type":"listen.start"}`)
		from = h.mark()
		h.relay.last().events.OnFinal("Once more")
		h.waitFor(t, from, recoverableError("tts_failed"))
		h.waitState(t, from, "idle")
	})
}

func TestTalkSessionSkipsEmptyTranscriptsAndReplaysTheLastReply(t *testing.T) {
	h := newTalkHarness(t, true)
	h.text(`{"type":"listen.start"}`)
	from := h.mark()
	h.relay.last().events.OnFinal("   ")
	h.waitState(t, from, "idle")
	h.posts.mu.Lock()
	posted := len(h.posts.posts)
	h.posts.mu.Unlock()
	if posted != 0 {
		t.Fatal("an empty transcript reached the agent")
	}
	h.text(`{"type":"replay"}`)

	h.text(`{"type":"listen.start"}`)
	from = h.mark()
	h.relay.last().events.OnFinal("Say something")
	end := h.waitFor(t, from, func(ev map[string]any) bool { return ev["type"] == "audio.end" && ev["cancelled"] == false })
	from = h.mark()
	h.text(`{"type":"playback.done","turnId":"` + fmt.Sprint(end["turnId"]) + `"}`)
	h.waitState(t, from, "idle")

	from = h.mark()
	h.text(`{"type":"replay"}`)
	h.waitFor(t, from, func(ev map[string]any) bool { return ev["type"] == "audio.end" && ev["cancelled"] == false })
	h.relay.mu.Lock()
	defer h.relay.mu.Unlock()
	if want := []string{"Something nice for you.", "Something nice for you."}; !reflect.DeepEqual(h.relay.spoken, want) {
		t.Fatalf("spoke %q", h.relay.spoken)
	}
}
