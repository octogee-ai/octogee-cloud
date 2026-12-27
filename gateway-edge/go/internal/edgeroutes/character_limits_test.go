package edgeroutes

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBrowserTextLimitsCountCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		valid     bool
	}{
		{"a URL of 8000 CJK characters", "https://example.com/" + strings.Repeat("あ", 7980), true},
		{"a URL of 8193 CJK characters", "https://example.com/" + strings.Repeat("あ", 8173), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BrowserRequestParams(map[string]any{"method": "POST", "path": "/tabs/open", "body": map[string]any{"url": tc.url}}, "default", BrowserScope{SessionKey: "sk-1", ReferencedTabs: map[string]BrowserTabRef{}})
			if (err == nil) != tc.valid {
				t.Fatalf("BrowserRequestParams err=%v, want valid=%v", err, tc.valid)
			}
		})
	}
}

func TestTerminalInputLimitCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		allowed    bool
	}{
		{"30000 CJK characters", strings.Repeat("あ", 30000), true},
		{"65537 accented characters", strings.Repeat("é", 65537), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame, _ := json.Marshal(map[string]any{"type": "req", "id": "1", "method": "terminal.input", "params": map[string]any{"sessionId": "s1", "data": tc.data}})
			if got := DecideTerminalRequest(string(frame), "octogee-alice-coach"); got.Allowed != tc.allowed {
				t.Fatalf("DecideTerminalRequest = %+v, want allowed=%v", got.Reason, tc.allowed)
			}
		})
	}
}
