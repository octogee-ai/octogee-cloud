package edgeroutes

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func browserPanelBinding() BrowserScope {
	return BrowserScope{SessionKey: "agent:octogee-alice-coach:mattermost:group:channel", ReferencedTabs: map[string]BrowserTabRef{}}
}

func decodePanelRequest(t *testing.T, request map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var decoded map[string]any
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestBrowserRelayAdmitsEveryPanelRequest(t *testing.T) {
	operator := map[string]any{"operatorInput": true}
	passive := map[string]any{"operatorInput": false}
	for name, request := range map[string]map[string]any{
		"list tabs":       {"method": "GET", "path": "/tabs"},
		"read control":    {"method": "GET", "path": "/control"},
		"take control":    {"method": "POST", "path": "/control"},
		"release control": {"method": "DELETE", "path": "/control"},
		"start":           {"method": "POST", "path": "/start", "body": map[string]any{}},
		"prewarm":         {"method": "POST", "path": "/prewarm", "body": map[string]any{}},
		"open tab":        {"method": "POST", "path": "/tabs/open", "query": operator, "body": map[string]any{"url": "https://example.com"}},
		"navigate":        {"method": "POST", "path": "/navigate", "query": operator, "body": map[string]any{"url": "https://example.com", "targetId": "t1"}},
		"focus tab":       {"method": "POST", "path": "/tabs/focus", "body": map[string]any{"targetId": "t1"}},
		"mute tab":        {"method": "POST", "path": "/tabs/mute", "query": operator, "body": map[string]any{"targetId": "t1", "muted": true}},
		"close tab":       {"method": "DELETE", "path": "/tabs/t1"},
		"screenshot":      {"method": "POST", "path": "/screenshot", "query": passive, "body": map[string]any{"targetId": "t1", "type": "png", "selectMenuId": "menu-1"}},
		"screencast":      {"method": "POST", "path": "/screencast", "body": map[string]any{"targetId": "t1", "maxWidth": 1280.0, "maxHeight": 720.0}},
		"resize":          {"method": "POST", "path": "/act", "query": passive, "body": map[string]any{"kind": "resize", "targetId": "t1", "width": 1280.0, "height": 720.0}},
		"press":           {"method": "POST", "path": "/act", "query": operator, "body": map[string]any{"kind": "press", "targetId": "t1", "key": "Enter"}},
		"operator input": {"method": "POST", "path": "/operator/input", "query": operator, "body": map[string]any{"targetId": "t1", "inputs": []any{
			map[string]any{"kind": "clickCoords", "x": 10.0, "y": 20.0},
			map[string]any{"kind": "insertText", "text": "hello"},
			map[string]any{"kind": "press", "key": "Enter"},
			map[string]any{"kind": "selectOption", "menuId": "menu-1", "index": 2.0},
			map[string]any{"kind": "selectOption", "menuId": "menu-1", "index": nil},
			map[string]any{"kind": "dismissPasskey"},
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			request := decodePanelRequest(t, request)
			got, err := BrowserRequestParams(request, "computer", browserPanelBinding())
			if err != nil {
				t.Fatal(err)
			}
			query := map[string]any{"profile": "computer"}
			if sent, ok := request["query"].(map[string]any); ok {
				maps.Copy(query, sent)
			}
			if !reflect.DeepEqual(got["query"], query) || got["target"] != "host" || !reflect.DeepEqual(got["body"], request["body"]) {
				t.Fatalf("forwarded %+v, want query %+v and the original body", got, query)
			}
		})
	}
}

func TestBrowserRelayBoundsOperatorRequests(t *testing.T) {
	input := func(inputs ...any) map[string]any {
		return map[string]any{"method": http.MethodPost, "path": "/operator/input", "body": map[string]any{"targetId": "t1", "inputs": inputs}}
	}
	press := map[string]any{"kind": "press", "key": "a"}
	tooMany := make([]any, maxBrowserOperatorInputs+1)
	for i := range tooMany {
		tooMany[i] = press
	}
	for name, request := range map[string]map[string]any{
		"non-boolean operator flag": {"method": "POST", "path": "/start", "query": map[string]any{"operatorInput": "true"}, "body": map[string]any{}},
		"other query":               {"method": "POST", "path": "/start", "query": map[string]any{"node": "other"}, "body": map[string]any{}},
		"control with a body":       {"method": "POST", "path": "/control", "body": map[string]any{"control": false}},
		"release with a body":       {"method": "DELETE", "path": "/control", "body": map[string]any{}},
		"mute without a state":      {"method": "POST", "path": "/tabs/mute", "body": map[string]any{"targetId": "t1"}},
		"no inputs":                 input(),
		"too many inputs":           input(tooMany...),
		"scripted input":            input(map[string]any{"kind": "evaluate", "fn": "x"}),
		"upload input":              input(map[string]any{"kind": "upload", "path": "/secret"}),
		"input naming a target":     input(map[string]any{"kind": "press", "key": "a", "targetId": "t2"}),
		"oversized text":            input(map[string]any{"kind": "insertText", "text": strings.Repeat("a", 65537)}),
		"negative option":           input(map[string]any{"kind": "selectOption", "menuId": "m", "index": -1.0}),
		"fractional option":         input(map[string]any{"kind": "selectOption", "menuId": "m", "index": 1.5}),
		"missing option":            input(map[string]any{"kind": "selectOption", "menuId": "m"}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := BrowserRequestParams(decodePanelRequest(t, request), "computer", browserPanelBinding()); err == nil {
				t.Fatalf("admitted %+v", request)
			}
		})
	}
}
