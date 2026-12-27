package voice

import (
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestNativeVoiceKeepsSpeechFinalizedWhileClosingAfterAProviderError(t *testing.T) {
	var mu sync.Mutex
	var ends int
	run := startFallbackRun(t, false, func(conn *ws.Conn, reqID, method string) {
		switch method {
		case "talk.session.create":
			createdOK(conn, reqID)
			talkEvent(conn, `"type":"ready"`)
		case "talk.session.end":
			mu.Lock()
			ends++
			mu.Unlock()
			talkEvent(conn, `"type":"transcript","role":"user","text":"Before the interruption","final":true,"transcriptId":"voice:native:1"`)
			_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":true,"payload":{"ok":true}}`)
		default:
			_ = conn.WriteText(`{"type":"res","id":"` + reqID + `","ok":true,"payload":{"ok":true}}`)
		}
	}, sessionStart(""))
	run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
	native := <-run.native
	talkEvent(native, `"type":"error","message":"Realtime provider error."`)
	run.waitFor(t, isFatalError)
	select {
	case <-run.broker.ended:
	case <-time.After(3 * time.Second):
		t.Fatal("grant never revoked")
	}
	mu.Lock()
	if ends != 1 {
		t.Fatalf("native session ended %d times", ends)
	}
	mu.Unlock()
	run.broker.mu.Lock()
	defer run.broker.mu.Unlock()
	if want := []string{"archive:relay-1", "truncated", "end-grant"}; !reflect.DeepEqual(run.broker.journal, want) {
		t.Fatalf("journal %v", run.broker.journal)
	}
	want := []VoiceArchiveEntry{{TranscriptID: "voice:native:1", Role: "user", Text: "Before the interruption"}}
	if !reflect.DeepEqual(run.broker.archived, want) {
		t.Fatalf("archived %v", run.broker.archived)
	}
}
