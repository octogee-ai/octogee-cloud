package chatproxy

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

const activityTestKey = "agent:octogee-dave-coach:mattermost:group:cccccccccccccccccccccccccc"

var activityTestScope = FilterContext{ExpectedAgentID: "octogee-dave-coach", SessionKey: activityTestKey}

func activityMessageFrame(t *testing.T, payload map[string]any) string {
	t.Helper()
	if _, ok := payload["sessionKey"]; !ok {
		payload["sessionKey"] = activityTestKey
	}
	b, err := json.Marshal(map[string]any{"type": "event", "event": "session.message", "payload": payload})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sanitizedActivityPayload(t *testing.T, raw string) map[string]any {
	t.Helper()
	var frame struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal([]byte(SanitizeActivityFrame(raw)), &frame); err != nil {
		t.Fatal(err)
	}
	return frame.Payload
}

func TestActivityRelaysChannelUserTurnAsPublicText(t *testing.T) {
	raw := activityMessageFrame(t, map[string]any{
		"messageId": "m1", "messageSeq": 4,
		"message": map[string]any{
			"role": "user", "timestamp": 1000, "idempotencyKey": "channel-turn-1",
			"content":    []any{map[string]any{"type": "text", "text": "Coach prompt Reference fresh-challenge"}},
			"__openclaw": map[string]any{"id": "m1", "seq": 4, "senderIsOwner": true, "requesterOrigin": map[string]any{"provider": "mattermost"}},
		},
	})
	if got := ShouldForwardFrame(raw, activityTestScope); !got.Forward {
		t.Fatalf("decision = %+v", got)
	}
	payload := sanitizedActivityPayload(t, raw)
	message, _ := payload["message"].(map[string]any)
	if message["content"] != "Coach prompt Reference fresh-challenge" || message["role"] != "user" || message["idempotencyKey"] != "channel-turn-1" {
		t.Fatalf("message = %#v", message)
	}
	if meta, _ := message["__openclaw"].(map[string]any); len(meta) != 2 || meta["id"] != "m1" || meta["seq"] != float64(4) {
		t.Fatalf("__openclaw = %#v", message["__openclaw"])
	}
}

func TestActivityProjectsPublicBlocksOnly(t *testing.T) {
	for _, kind := range []string{"text", "input_text", "output_text"} {
		raw := activityMessageFrame(t, map[string]any{"message": map[string]any{
			"role": "assistant", "timestamp": 1000, "text": "Not the selected answer",
			"content": []any{map[string]any{"type": "thinking", "text": "private reasoning"}, map[string]any{"type": kind, "text": "The public answer"}},
		}})
		if !ShouldForwardFrame(raw, activityTestScope).Forward {
			t.Fatalf("%s: not forwarded", kind)
		}
		out := SanitizeActivityFrame(raw)
		if got := sanitizedActivityPayload(t, raw)["message"].(map[string]any)["content"]; got != "The public answer" || strings.Contains(out, "private") {
			t.Fatalf("%s: content = %#v in %s", kind, got, out)
		}
	}
	textOnly := map[string]any{"role": "assistant", "timestamp": 1000, "content": []any{map[string]any{"type": "image", "data": "private image"}}, "text": "The public answer"}
	raw := activityMessageFrame(t, map[string]any{"message": textOnly})
	if got := sanitizedActivityPayload(t, raw)["message"].(map[string]any)["content"]; got != "The public answer" || strings.Contains(SanitizeActivityFrame(raw), "private") {
		t.Fatalf("text fallback = %#v", got)
	}
	for _, kind := range []string{"thinking", "reasoning", "redacted_thinking", "toolCall"} {
		private := map[string]any{"role": "assistant", "timestamp": 1000, "text": "The public answer", "content": []any{map[string]any{"type": kind, "text": "private"}}}
		if ShouldForwardFrame(activityMessageFrame(t, map[string]any{"message": private}), activityTestScope).Forward {
			t.Fatalf("%s-only message forwarded", kind)
		}
	}
}

func TestActivityRedactsAndBoundsTranscriptText(t *testing.T) {
	raw := activityMessageFrame(t, map[string]any{
		"runId": "run-1", "messageId": "m", "messageSeq": 2, "sessionSnapshot": map[string]any{"secrets": "private snapshot"},
		"message": map[string]any{
			"role": "assistant", "timestamp": 1000, "reasoning": "private thought",
			"content":    []any{map[string]any{"type": "text", "text": "Bearer abcdefghijklmnopqrstuvwxyz123456 " + strings.Repeat("é", 6000)}, map[string]any{"type": "image", "data": "private image"}},
			"__openclaw": map[string]any{"runId": "run-1", "id": "m", "seq": 2, "internal": "private metadata"},
		},
	})
	if !ShouldForwardFrame(raw, activityTestScope).Forward {
		t.Fatal("not forwarded")
	}
	out := SanitizeActivityFrame(raw)
	if strings.Contains(out, "private") || strings.Contains(out, "abcdefghijklmnopqrstuvwxyz123456") {
		t.Fatal("sanitized frame kept private transcript data")
	}
	payload := sanitizedActivityPayload(t, raw)
	message := payload["message"].(map[string]any)
	content := message["content"].(string)
	if utf8.RuneCountInString(content) != activityMessageMaxChars || !utf8.ValidString(content) {
		t.Fatalf("content runes = %d", utf8.RuneCountInString(content))
	}
	if meta := message["__openclaw"].(map[string]any); meta["runId"] != "run-1" || meta["id"] != "m" || meta["seq"] != float64(2) {
		t.Fatalf("__openclaw = %#v", meta)
	}
	if payload["runId"] != "run-1" || payload["messageId"] != "m" || payload["messageSeq"] != float64(2) {
		t.Fatalf("envelope = %#v", payload)
	}
}

func TestActivityDropsNonConversationMessages(t *testing.T) {
	for name, message := range map[string]any{
		"tool result":  map[string]any{"role": "toolResult", "timestamp": 1000, "content": "tool result"},
		"commentary":   map[string]any{"role": "assistant", "phase": "commentary", "timestamp": 1000, "content": "private narration"},
		"tool call":    map[string]any{"role": "assistant", "timestamp": 1000, "content": []any{map[string]any{"type": "toolCall", "name": "read"}}},
		"imported":     map[string]any{"role": "assistant", "timestamp": 1000, "content": "imported", "__openclaw": map[string]any{"importedFrom": "cli"}},
		"fallback":     map[string]any{"role": "assistant", "timestamp": 1000, "content": "partial", "openclawStreamFallback": map[string]any{"source": "segment"}},
		"no timestamp": map[string]any{"role": "user", "timestamp": map[string]any{"token": "private"}, "content": "A question"},
		"not a record": "private transcript",
	} {
		if got := ShouldForwardFrame(activityMessageFrame(t, map[string]any{"message": message}), activityTestScope); got.Forward {
			t.Fatalf("%s forwarded: %+v", name, got)
		}
	}
}

func TestActivityDropsMalformedIdentity(t *testing.T) {
	private := map[string]any{"token": "private"}
	raw := activityMessageFrame(t, map[string]any{
		"runId": private, "messageId": private, "messageSeq": private,
		"message": map[string]any{"role": "user", "timestamp": 1000, "content": "A question", "idempotencyKey": strings.Repeat("x", 513),
			"__openclaw": map[string]any{"id": private, "runId": private, "seq": private}},
	})
	if !ShouldForwardFrame(raw, activityTestScope).Forward {
		t.Fatal("not forwarded")
	}
	if out := SanitizeActivityFrame(raw); strings.Contains(out, "private") || strings.Contains(out, "xxx") {
		t.Fatal("sanitized frame kept private transcript data")
	}
}

func TestActivityCutsTranscriptTextAtFourThousandUTF16Units(t *testing.T) {
	raw := activityMessageFrame(t, map[string]any{
		"runId": "run-1", "messageId": "m", "messageSeq": 2,
		"message": map[string]any{"role": "assistant", "timestamp": 1000, "content": strings.Repeat("👍", 2001), "__openclaw": map[string]any{"runId": "run-1", "id": "m", "seq": 2}},
	})
	content := sanitizedActivityPayload(t, raw)["message"].(map[string]any)["content"].(string)
	if content != strings.Repeat("👍", 2000) {
		t.Fatalf("content has %d runes, want 2000", utf8.RuneCountInString(content))
	}
}
