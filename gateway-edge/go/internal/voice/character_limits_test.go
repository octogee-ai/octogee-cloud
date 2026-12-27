package voice

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

type finalTranscriptSTT struct {
	events SttStreamEvents
	text   string
}

func (m *finalTranscriptSTT) SendAudio([]byte) {}
func (m *finalTranscriptSTT) End() {
	if m.events.OnFinal != nil {
		m.events.OnFinal(m.text)
	}
}
func (m *finalTranscriptSTT) Abort() {}

type finalTranscriptRelay struct{ text string }

func (r *finalTranscriptRelay) OpenSTT(events SttStreamEvents) SttStream {
	return &finalTranscriptSTT{events: events, text: r.text}
}
func (r *finalTranscriptRelay) TTS(context.Context, TTSRequest, func([]byte) error) error {
	return nil
}

func TestTalkTranscriptIsCutAtFourThousandCharactersOnACodePoint(t *testing.T) {
	for _, tc := range []struct {
		name, spoken, want string
	}{
		{"4000 accented characters", strings.Repeat("é", 4000), strings.Repeat("é", 4000)},
		{"4001 accented characters after an ASCII letter", "a" + strings.Repeat("é", 4000), "a" + strings.Repeat("é", 3999)},
		{"4001 CJK characters", strings.Repeat("あ", 4001), strings.Repeat("あ", 4000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finals, speaking := make(chan string, 1), make(chan struct{}, 1)
			var once, heard sync.Once
			events, _ := NewVoiceEventRelay("gw-secret", 30*time.Second, nil, nil)
			sess := NewTalkSession(TalkSessionDeps{
				Send: func(ev map[string]any) {
					if ev["type"] == "vad" && ev["speaking"] == true {
						heard.Do(func() { speaking <- struct{}{} })
					}
					if ev["type"] == "transcript.final" {
						text, _ := ev["text"].(string)
						once.Do(func() { finals <- text })
					}
				},
				SendAudio: func([]byte) {},
				Relay:     &finalTranscriptRelay{text: tc.spoken},
				CreateBrain: func() *MattermostBrain {
					return NewMattermostBrain(MattermostBrainOptions{Posts: &mockPostClient{relay: events}, Events: events.Source("octogee-alice-coach"), ExpectedSessionKey: "sk-1"})
				},
				Engines:      VoiceEngines{STT: "mock", TTS: "mock"},
				Capabilities: defaultTalkCapabilities(),
			})
			defer sess.Close()
			_ = sess.HandleText(`{"type":"session.start","protocol":1,"mode":"dictate","channelId":"abcdefghijklmnopqrstuvwxyz","threadRootPostId":"zyxwvutsrqponmlkjihgfedcba"}`)
			_ = sess.HandleText(`{"type":"listen.start"}`)
			sess.HandleAudio(synthPCM16Sine(600, 0.35, VADFrameSamples*25))
			select {
			case <-speaking:
			case <-time.After(3 * time.Second):
				t.Fatal("speech was not detected")
			}
			_ = sess.HandleText(`{"type":"turn.commit"}`)
			select {
			case got := <-finals:
				if got != tc.want {
					t.Fatalf("transcript.final has %d bytes, want %d", len(got), len(tc.want))
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no transcript.final")
			}
		})
	}
}

func TestVoiceTurnTextLimitCountsCharactersAsTypeScript(t *testing.T) {
	client := &HTTPVoiceBrokerClient{Getenv: func(string) string { return "" }}
	grant := strings.Repeat("g", 43)
	for _, tc := range []struct {
		name, text string
		malformed  bool
	}{
		{"2700 CJK characters", strings.Repeat("あ", 2700), false},
		{"8000 accented characters", strings.Repeat("é", 8000), false},
		{"8001 CJK characters", strings.Repeat("あ", 8001), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.PostTurn(context.Background(), grant, "session-1", "turn-1", tc.text)
			malformed := err != nil && err.Error() == "Voice turn request is malformed"
			if err == nil || malformed != tc.malformed {
				t.Fatalf("PostTurn err=%v, want malformed=%v", err, tc.malformed)
			}
		})
	}
}

func TestSentenceChunkerCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name    string
		push    string
		chunks  []string
		flushed []string
	}{
		{
			"a long accented clause spills at the comma",
			strings.Repeat("é", 200) + ", " + strings.Repeat("é", 100),
			[]string{strings.Repeat("é", 200) + ","},
			[]string{strings.Repeat("é", 100)},
		},
		{
			"a seven character accented sentence merges into the next",
			"éééééé. Then the rest follows. ",
			[]string{"éééééé. Then the rest follows."},
			nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c SentenceChunker
			chunks, flushed := c.Push(tc.push), c.Flush()
			if strings.Join(chunks, "|") != strings.Join(tc.chunks, "|") || strings.Join(flushed, "|") != strings.Join(tc.flushed, "|") {
				t.Fatalf("Push = %q, Flush = %q; want %q, %q", chunks, flushed, tc.chunks, tc.flushed)
			}
		})
	}
}

func TestNativeVoiceArchiveCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, spoken, want string
		truncated          bool
	}{
		{"2000 accented characters", strings.Repeat("é", 2000), strings.Repeat("é", 2000), false},
		{"2001 accented characters after an ASCII letter", "a" + strings.Repeat("é", 2000), "a" + strings.Repeat("é", 1999), true},
		{"an emoji that would straddle the limit", "a" + strings.Repeat("👍", 1000), "a" + strings.Repeat("👍", 999), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, upstream := startNativeTalkFixture(t, "octogee-alice-coach", "agent:octogee-alice-coach:mattermost:channel:conversation", nil)
			waitForNativeReady(t, f, upstream)
			raw, _ := json.Marshal(map[string]any{"type": "event", "event": "talk.event", "payload": map[string]any{
				"relaySessionId": "relay-1", "type": "transcript", "final": true, "role": "user", "transcriptId": "t1", "text": tc.spoken,
			}})
			_ = upstream.WriteText(string(raw))
			deadline := time.Now().Add(3 * time.Second)
			for {
				entries, truncated := f.session.Archive()
				if len(entries) == 1 {
					if entries[0].Text != tc.want || truncated != tc.truncated {
						t.Fatalf("archived %d bytes truncated=%v, want %d bytes truncated=%v", len(entries[0].Text), truncated, len(tc.want), tc.truncated)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("transcript was not archived")
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}
