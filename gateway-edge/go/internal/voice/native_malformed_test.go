package voice

import (
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func readyNativeRun(t *testing.T, script nativeScript) (*fallbackRun, *ws.Conn) {
	t.Helper()
	run := startFallbackRunWith(t, newFallbackBroker(), true, true, script, sessionStart(""))
	run.waitFor(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
	return run, <-run.native
}

func TestNativeVoiceFailsTheSessionOnAMalformedNativeFrame(t *testing.T) {
	for name, frame := range map[string]string{
		"an event without a name":            `{"type":"event","event":"","payload":{}}`,
		"a payload that is not object":       `{"type":"event","event":"talk.event","payload":"broken"}`,
		"a null payload":                     `{"type":"event","event":"talk.event","payload":null}`,
		"an event without a type":            `{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1"}}`,
		"an event without its session":       `{"type":"event","event":"talk.event","payload":{"type":"audioDone"}}`,
		"audio that is not text":             `{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1","type":"audio","audioBase64":42}}`,
		"a mark without its name":            `{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1","type":"mark"}}`,
		"a transcript from a tool":           `{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1","type":"transcript","role":"tool","text":"x","final":true}}`,
		"a transcript with text final":       `{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1","type":"transcript","role":"user","text":"x","final":"true"}}`,
		"a transcript in another mode":       `{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1","type":"transcript","role":"user","text":"x","final":true,"textMode":"delta"}}`,
		"a turn id that is not text":         `{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1","type":"ready","talkEvent":{"turnId":42}}}`,
		"a talk event that is not an object": `{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-1","type":"ready","talkEvent":[]}}`,
	} {
		for side, script := range nativeSides {
			t.Run(name+" from a native side that "+side, func(t *testing.T) {
				run, native := readyNativeRun(t, script)
				_ = native.WriteText(frame)
				failed := run.waitFor(t, isFatalError)
				if msg, _ := failed["message"].(string); !strings.Contains(msg, "malformed") || failed["code"] != "internal" {
					t.Fatalf("%v", failed)
				}
				select {
				case <-run.broker.ended:
				case <-time.After(3 * time.Second):
					t.Fatal("the failed session kept its grant")
				}
			})
		}
	}
}

func TestNativeVoiceIgnoresValidResponsesAndUnrelatedEvents(t *testing.T) {
	withEachNative(t, func(t *testing.T, native nativeScript) {
		waitOutSilentNative(t)
		run, conn := readyNativeRun(t, native)
		for _, frame := range []string{
			`{"type":"res","id":"r1","ok":true,"payload":{"sessionId":"relay-1"}}`,
			`{"type":"res","id":"r2","ok":false,"error":{"code":"UNAVAILABLE","message":"request failed"}}`,
			`{"type":"event","event":"tick"}`,
			`{"type":"event","event":"presence","payload":[]}`,
			`{"type":"event","event":"talk.event","payload":{"relaySessionId":"relay-other","type":"ready"}}`,
		} {
			_ = conn.WriteText(frame)
		}
		run.none(t, func(ev map[string]any) bool { return ev["type"] == "error" })
	})
}

func TestNativeVoiceFailsWhenStartupEventsOverflowBeforeBinding(t *testing.T) {
	withEachNative(t, func(t *testing.T, native nativeScript) {
		waitOutSilentNative(t)
		run := startFallbackRunWith(t, newFallbackBroker(), true, true, func(conn *ws.Conn, reqID, method string) {
			if method == "talk.session.create" {
				for i := 0; i < 101; i++ {
					talkEvent(conn, `"type":"ready"`)
				}
				createdOK(conn, reqID)
				return
			}
			native(conn, reqID, method)
		}, sessionStart(""))
		failed := run.waitFor(t, isFatalError)
		if msg, _ := failed["message"].(string); !strings.Contains(msg, "startup event limit") {
			t.Fatalf("%v", failed)
		}
		run.none(t, func(ev map[string]any) bool { return ev["type"] == "session.ready" })
	})
}
