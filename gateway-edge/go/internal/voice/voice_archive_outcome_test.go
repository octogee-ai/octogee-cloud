package voice

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestVoiceRouteLogsTheAfterCallArchiveOutcome(t *testing.T) {
	grant := strings.Repeat("a", 43)
	cases := []struct {
		name    string
		archive func() (*VoiceArchivePost, error)
		want    string
		fields  map[string]any
	}{
		{
			name: "posted in the call's thread",
			archive: func() (*VoiceArchivePost, error) {
				return &VoiceArchivePost{PostID: "post-9", ChannelID: fallbackChannelID, ThreadRootPostID: fallbackThreadID}, nil
			},
			want:   "voice archive posted",
			fields: map[string]any{"postId": "post-9"},
		},
		{
			name:    "refused",
			archive: func() (*VoiceArchivePost, error) { return nil, errors.New("archive refused for " + grant) },
			want:    "voice archive failed",
			fields:  map[string]any{"error": "archive refused for [redacted]"},
		},
		{
			name: "posted in another channel",
			archive: func() (*VoiceArchivePost, error) {
				return &VoiceArchivePost{PostID: "post-9", ChannelID: strings.Repeat("c", 26), ThreadRootPostID: fallbackThreadID}, nil
			},
			want:   "voice archive failed",
			fields: map[string]any{"error": "Voice archive returned a different conversation"},
		},
		{
			name: "posted under another thread",
			archive: func() (*VoiceArchivePost, error) {
				return &VoiceArchivePost{PostID: "post-9", ChannelID: fallbackChannelID, ThreadRootPostID: strings.Repeat("t", 26)}, nil
			},
			want:   "voice archive failed",
			fields: map[string]any{"error": "Voice archive returned a different conversation"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			broker := newFallbackBroker()
			broker.archive = tc.archive
			run := startFallbackRunWith(t, broker, true, false, func(conn *ws.Conn, reqID, method string) {
				if method == "talk.session.create" {
					createdOK(conn, reqID)
					talkEvent(conn, `"type":"ready"`)
					return
				}
				_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":true,"payload":{"ok":true}}`)
			}, sessionStart(""))
			run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
			native := <-run.native
			talkEvent(native, `"type":"transcript","role":"user","text":"Private words","final":true,"transcriptId":"voice:native:1"`)
			run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "transcript.final" })
			if err := run.client.WriteText(`{"type":"session.end"}`); err != nil {
				t.Fatal(err)
			}
			select {
			case <-broker.ended:
			case <-time.After(3 * time.Second):
				t.Fatal("grant never revoked")
			}
			broker.mu.Lock()
			defer broker.mu.Unlock()
			var outcomes []loggedLine
			for _, line := range broker.logs {
				if strings.HasPrefix(line.msg, "voice archive") {
					outcomes = append(outcomes, line)
				}
				if strings.Contains(fmt.Sprint(line.fields), "Private words") || strings.Contains(fmt.Sprint(line.fields), grant) {
					t.Fatalf("log carries call content or the grant: %v", line)
				}
			}
			if len(outcomes) != 1 || outcomes[0].msg != tc.want || fmt.Sprint(outcomes[0].fields) != fmt.Sprint(tc.fields) {
				t.Fatalf("archive outcome logs %v", outcomes)
			}
			if fmt.Sprint(broker.journal) != "[archive:relay-1 end-grant]" {
				t.Fatalf("journal %v", broker.journal)
			}
		})
	}
}
