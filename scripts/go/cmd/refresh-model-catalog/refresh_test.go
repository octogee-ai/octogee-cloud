package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

var copies = []string{openRouterTS, directTS, coreJSON, prebootGo, brokerGo}

func checkout(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, name := range copies {
		write(t, filepath.Join(root, name), "old")
	}
	return root
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestCommittedCatalogsMatchTheirSources(t *testing.T) {
	root := checkout(t)
	write(t, filepath.Join(root, openRouterTS), read(t, scripttest.Path(openRouterTS)))
	if err := refresh(t.Context(), []string{"--root=" + root, "--sync-only"}, "", &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range copies {
		if read(t, filepath.Join(root, name)) != read(t, scripttest.Path(name)) {
			t.Errorf("%s is out of date; run pnpm run refresh:models --sync-only", name)
		}
	}
}

type fields = map[string]any

func model(id string, changes fields) fields {
	m := fields{
		"id": id, "name": "New Provider: New Agent", "context_length": 128_000,
		"architecture":         fields{"input_modalities": []string{"text", "image", "file"}, "output_modalities": []string{"text"}},
		"supported_parameters": []string{"tools", "reasoning"},
		"reasoning":            fields{"supported_efforts": []string{"xhigh", "low", "high"}},
		"top_provider":         fields{"max_completion_tokens": 16_000},
		"pricing":              fields{"prompt": "0.000002", "completion": "0.00001", "input_cache_read": "0.0000005"},
	}
	for key, value := range changes {
		m[key] = value
	}
	return m
}

func parse(t *testing.T, models ...fields) ([]entry, error) {
	t.Helper()
	return parseOpenRouter([]byte(compact(fields{"data": models})), "2026-09-15")
}

func TestANewModelNeedsNoAllowlist(t *testing.T) {
	entries, err := parse(t, model("new-provider/new-agent", nil))
	if err != nil {
		t.Fatal(err)
	}
	const want = `[{"provider":"openrouter","id":"new-provider/new-agent","label":"New Agent","source":"openrouter","contextTokens":128000,"input":["text","image"],"maxOutputTokens":16000,"reasoning":true,"reasoningEfforts":["high","xhigh"],"pricing":{"inputPerMTok":2,"outputPerMTok":10,"cacheReadPerMTok":0.5,"cacheWritePerMTok":2}}]`
	if got := compact(entries); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestOnlyModelsAgentsCanUseEnterTheCatalog(t *testing.T) {
	const good = "good/model"
	modalities := func(input, output string) fields {
		return fields{"architecture": fields{"input_modalities": []string{input}, "output_modalities": strings.Split(output, " ")}}
	}
	for name, bad := range map[string]fields{
		"no tools":         model("a/b", fields{"supported_parameters": []string{"reasoning"}}),
		"no text input":    model("a/b", modalities("image", "text")),
		"image output":     model("a/b", modalities("text", "image")),
		"mixed output":     model("a/b", modalities("text", "text image")),
		"batch only":       model("a/b:batch", nil),
		"expired today":    model("a/b", fields{"expiration_date": "2026-09-15"}),
		"no context":       model("a/b", fields{"context_length": 0}),
		"fractional limit": model("a/b", fields{"context_length": 1.5}),
		"address as id":    model("https://evil.example/model", nil),
		"code as id":       model("a/b\"},{", nil),
		"overlong id":      model("a/"+strings.Repeat("b", 107), nil),
		"no name":          model("a/b", fields{"name": " "}),
		"vendor only":      model("a/b", fields{"name": "Vendor: "}),
		"not a model":      nil,
	} {
		entries, err := parse(t, bad, model(good, fields{"expiration_date": "2026-09-16"}))
		if err != nil || len(entries) != 1 || entries[0].ID != good {
			t.Errorf("%s: %s, %v", name, compact(entries), err)
		}
	}
}

func TestPricesKeepEveryTierTheCatalogCanCharge(t *testing.T) {
	for _, tc := range []struct {
		pricing string
		want    string
	}{
		{`{"prompt":"0","completion":"0"}`, `{"inputPerMTok":0,"outputPerMTok":0,"cacheReadPerMTok":0,"cacheWritePerMTok":0} null`},
		{`{"prompt":"-1","completion":"0.00001"}`, `null null`},
		{`{"prompt":"0.000002"}`, `null null`},
		{`{"prompt":"0.000002","completion":2}`, `null null`},
		{`{"prompt":"0.000002","completion":"0.00001","input_cache_write":"0.000004","overrides":[{"min_prompt_tokens":32000,"prompt":"0.000004"},{"min_prompt_tokens":256000,"completion":"0.000008"},{"utc_start":1200,"prompt":"0.000001"},{"min_prompt_tokens":9,"utc_start":1200}]}`,
			`{"inputPerMTok":2,"outputPerMTok":10,"cacheReadPerMTok":2,"cacheWritePerMTok":4} [{"inputPerMTok":4,"aboveInputTokens":32000},{"outputPerMTok":8,"aboveInputTokens":256000}]`},
	} {
		entries, err := parse(t, model("a/b", fields{"pricing": json.RawMessage(tc.pricing)}))
		if err != nil {
			t.Fatal(err)
		}
		if got := compact(entries[0].Pricing) + " " + compact(entries[0].PricingOverrides); got != tc.want {
			t.Errorf("%s\ngot  %s\nwant %s", tc.pricing, got, tc.want)
		}
	}
}

func TestOutputNeverExceedsTheContextWindow(t *testing.T) {
	for limit, want := range map[any]int{200_000: 128_000, 16_000: 16_000, nil: 0} {
		entries, err := parse(t, model("a/b", fields{"top_provider": fields{"max_completion_tokens": limit}}))
		if err != nil || entries[0].MaxOutputTokens != want {
			t.Errorf("limit %v: %s, %v", limit, compact(entries), err)
		}
	}
}

func TestModelsKeepTheOrderPickersShow(t *testing.T) {
	want := []string{"a-b/x", "a/x", "a/x-1", "a/x:free", "a/x.1", "a/x1", "a/xb", "A/xc", "b/x"}
	var models []fields
	for _, id := range want {
		models = append(models, model(id, nil))
	}
	slices.Reverse(models)
	entries, err := parse(t, models...)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.ID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func serve(t *testing.T, status int, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestAnUnusableAnswerChangesNothing(t *testing.T) {
	usable := compact(fields{"data": []fields{model("a/b", nil)}})
	committed, err := parse(t, model("a/b", nil))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		status int
		body   string
		args   []string
		old    string
	}{
		"refused":          {503, usable, nil, "old"},
		"not JSON":         {200, "<html>", nil, "old"},
		"no list":          {200, `{"error":"unavailable"}`, nil, "old"},
		"empty list":       {200, `{"data":[]}`, nil, "old"},
		"same model twice": {200, compact(fields{"data": []fields{model("a/b", nil), model("a/c", nil), model("a/b", nil)}}), nil, "old"},
		"bad date":         {200, usable, []string{`--today=soon"`}, "old"},
		"no old catalog":   {200, usable, []string{"--sync-only"}, "old"},
		"undated catalog":  {200, usable, []string{"--sync-only"}, renderOpenRouterTS(committed, "")},
		"two inputs":       {200, usable, []string{"one.json", "two.json"}, "old"},
		"sync and input":   {200, usable, []string{"--sync-only", "one.json"}, renderOpenRouterTS(committed, "2026-09-14")},
		"unknown option":   {200, usable, []string{"--dry-run"}, "old"},
	} {
		root := checkout(t)
		write(t, filepath.Join(root, openRouterTS), tc.old)
		if err := refresh(t.Context(), append([]string{"--root=" + root}, tc.args...), serve(t, tc.status, tc.body), &bytes.Buffer{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
		for _, file := range copies {
			if got := read(t, filepath.Join(root, file)); got != "old" && got != tc.old {
				t.Errorf("%s: changed %s", name, file)
			}
		}
	}
}

func TestARefreshUpdatesEveryCopyAndReportsUnlistedDirectModels(t *testing.T) {
	const retired, glm = "google/gemini-3.1-flash-lite-preview", "z-ai/glm-5.2"
	source := serve(t, 200, compact(fields{"data": []fields{
		model(retired, nil), model(glm, fields{"reasoning": nil, "name": "GLM `5.2` <&>"}),
	}}))
	root, openclaw := checkout(t), t.TempDir()
	manifest := func(provider string, models ...fields) {
		write(t, filepath.Join(openclaw, "extensions", provider, "openclaw.plugin.json"),
			compact(fields{"modelCatalog": fields{"providers": fields{provider: fields{"models": models}}}}))
	}
	paid := fields{"input": 0, "output": 5}
	manifest("anthropic", fields{"id": "claude-opus-5", "cost": paid}, fields{"id": "claude-next", "name": "Claude Next", "cost": paid})
	manifest("google", fields{"id": "gemini-4-neon", "cost": paid}, fields{"id": "gemini-free", "cost": fields{"input": 0, "output": 0}}, fields{"id": "gemini-next", "cost": paid})

	var out bytes.Buffer
	if err := refresh(t.Context(), []string{"--root=" + root, "--json", "--today=2026-09-15", "--openclaw-checkout=" + openclaw}, source, &out); err != nil {
		t.Fatal(err)
	}
	want := compact(fields{"source": source, "updatedAt": "2026-09-15", "openrouterCount": 2, "written": copies, "untrackedDirectModels": []fields{
		{"provider": "anthropic", "id": "claude-next", "name": "Claude Next", "cost": paid}, {"provider": "google", "id": "gemini-next", "name": "gemini-next", "cost": paid},
	}})
	var got fields
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || compact(got) != want {
		t.Errorf("reported %s\nwant     %s, %v", out.String(), want, err)
	}

	for name, offered := range map[string]bool{openRouterTS: true, brokerGo: true, coreJSON: false, prebootGo: false} {
		content := read(t, filepath.Join(root, name))
		if strings.Contains(content, retired) != offered || !strings.Contains(content, glm) {
			t.Errorf("%s: %s", name, content)
		}
	}
	for _, name := range []string{prebootGo, brokerGo} {
		if _, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, name), nil, 0); err != nil {
			t.Error(err)
		}
	}
	if core := read(t, filepath.Join(root, coreJSON)); !strings.Contains(core, `{"ref":"platform-openrouter/z-ai/glm-5.2","provider":"openrouter","id":"z-ai/glm-5.2","label":"GLM `+"`5.2`"+` <&>","billing":"platform","contextTokens":128000,"reasoningEfforts":["high","xhigh"],"defaultReasoningEffort":"xhigh"}`) {
		t.Errorf("core catalog: %s", core)
	}
	entries, updatedAt, err := readOpenRouterTS(read(t, filepath.Join(root, openRouterTS)))
	if err != nil || updatedAt != "2026-09-15" || len(entries) != 2 {
		t.Errorf("the next sync reads %s, %s, %v", compact(entries), updatedAt, err)
	}
}
