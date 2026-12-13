package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestCharacterSVGGoldenParity(t *testing.T) {
	wantPrefixes := map[string]string{
		"octo":    `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512"><g data-part="body"><path fill="#0ea5e9" d="M150.25`,
		"blob":    `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><g data-part="body"><path fill="#0ea5e9" d="M50 14C74`,
		"droplet": `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><g data-part="body"><path fill="#0ea5e9" d="M50 7C58`,
		"ghost":   `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><g data-part="body"><path fill="#0ea5e9" d="M50 10C72`,
		"star":    `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><g data-part="body"><polygon points="50,10`,
		"kit":     `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><g data-part="body"><path fill="#0ea5e9" stroke="#0ea5e9"`,
	}
	for style, prefix := range wantPrefixes {
		svg, err := CharacterSVG(AgentLook{Style: style, Color: "#0ea5e9"})
		if err != nil {
			t.Fatalf("%s: %v", style, err)
		}
		if !strings.HasPrefix(svg, prefix) || !strings.HasSuffix(svg, "</svg>") {
			t.Fatalf("%s svg mismatch: %s", style, svg)
		}
	}
	blobSvg, _ := CharacterSVG(AgentLook{Style: "blob", Color: "#0ea5e9"})
	if !strings.Contains(blobSvg, `cx="41.56" cy="44.81"`) || !strings.Contains(blobSvg, `rx="3.5999999999999996" ry="4.68"`) {
		t.Fatalf("blob float formatting mismatch: %s", blobSvg)
	}
	kitSvg, _ := CharacterSVG(AgentLook{Style: "kit", Color: "#0ea5e9"})
	if !strings.Contains(kitSvg, `stroke-width="1.47"`) || !strings.Contains(kitSvg, `M50 67.5Q46.4 71.9 43.2 69.1`) {
		t.Fatalf("kit mouth mismatch: %s", kitSvg)
	}
}

func TestFetchDeskAndSyncDesk(t *testing.T) {
	scope := HomeScope{
		Slug:       "bob",
		DataDir:    "/srv/octogee/volumes/data",
		Marker:     "/srv/octogee/home-checkpoint.marker",
		DesktopDir: "/srv/octogee/desktop-home",
	}
	deskJSON := "/srv/octogee/desktop-home/.config/octogee/desk.json"
	deskSVG := "/srv/octogee/desktop-home/.config/octogee/desk.svg"
	styleFile := "/srv/octogee/desktop-home/.config/omarchy/octogee-desktop-style"
	themeFile := "/srv/octogee/desktop-home/.local/state/omarchy/current/theme.name"
	colorsFile := "/srv/octogee/desktop-home/.config/omarchy/themes/octogee/colors.toml"
	secretFile := "/run/octogee-desktop-control/secret"
	secret := "desk-sidecar-secret-0123456789abcdef"
	ocean := AgentLook{Style: "kit", Color: "#0ea5e9"}
	coral := AgentLook{Style: "octo", Color: "#e74e3c"}

	makeDesk := func(files map[string]string, route func(url, method, body string) *http.Response) (DeskDeps, *fakeAgentFs, *logCapture, *[]string) {
		fs := newFakeAgentFs(nil)
		fs.files[secretFile] = fakeAgentFile{content: secret + "\n", mode: 0o600}
		for k, v := range files {
			fs.files[k] = fakeAgentFile{content: v, mode: 0o644}
		}
		logs := &logCapture{}
		var calls []string
		deps := DeskDeps{
			BrokerClientDeps: BrokerClientDeps{
				GatewayID: "b-x",
				APIUrl:    "http://10.128.9.9:3001",
				Metadata:  &fakeMetadata{},
				HTTPClient: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					var bodyStr string
					if req.Body != nil {
						b, _ := io.ReadAll(req.Body)
						bodyStr = string(b)
					}
					calls = append(calls, req.Method+" "+req.URL.String()+" "+bodyStr)
					if route != nil {
						return route(req.URL.String(), req.Method, bodyStr), nil
					}
					return textResponse(200, "{}"), nil
				}),
			},
			Fs:  fs,
			Log: logs.fn(),
		}
		return deps, fs, logs, &calls
	}

	d, _, _, calls := makeDesk(nil, func(u, _, _ string) *http.Response {
		if strings.HasSuffix(u, "/configured-builder-bootstrap") {
			return jsonResponse(200, map[string]any{"bootstrap": map[string]any{"desk": map[string]any{
				"builderName": "Bob Builder", "agentName": "Scout", "look": ocean, "timeZone": nil,
			}}})
		}
		return textResponse(200, "{}")
	})
	got, err := FetchDesk(context.Background(), d, "bob")
	if err != nil || got == nil || got.BuilderName != "Bob Builder" || got.Look != ocean {
		t.Fatalf("FetchDesk: %+v, %v", got, err)
	}
	if len(*calls) != 1 || !strings.Contains((*calls)[0], `"revisionId":"b-x"`) {
		t.Fatalf("calls = %v", *calls)
	}

	d404, _, _, _ := makeDesk(nil, func(_, _, _ string) *http.Response { return jsonResponse(404, map[string]any{}) })
	if got, err := FetchDesk(context.Background(), d404, "bob"); err != nil || got != nil {
		t.Fatalf("expected nil, nil; got %+v, %v", got, err)
	}
	dBadZone, _, _, _ := makeDesk(nil, func(_, _, _ string) *http.Response {
		return jsonResponse(200, map[string]any{"bootstrap": map[string]any{"desk": map[string]any{
			"builderName": "Bob", "agentName": "S", "look": ocean, "timeZone": "../etc",
		}}})
	})
	if _, err := FetchDesk(context.Background(), dBadZone, "bob"); err == nil || !strings.Contains(err.Error(), "desk identity") {
		t.Fatalf("expected invalid desk identity, got %v", err)
	}

	ds, fs, _, dsCalls := makeDesk(nil, nil)
	written, err := SyncDesk(context.Background(), ds, scope, FleetBrokerConfiguredUserDesk{BuilderName: "Bob Builder", AgentName: "Scout", Look: ocean})
	if err != nil || !written || len(*dsCalls) != 0 {
		t.Fatalf("SyncDesk first write failed: %v %v %v", written, err, *dsCalls)
	}
	wantSVG, _ := CharacterSVG(ocean)
	if fs.files[deskSVG].content != wantSVG {
		t.Fatal("SVG mismatch")
	}
	if !reflect.DeepEqual(fs.chowns, []string{"/srv/octogee/desktop-home/.config/octogee", deskJSON, deskSVG}) {
		t.Fatalf("chowns = %v", fs.chowns)
	}

	ds2, fs2, _, _ := makeDesk(map[string]string{
		deskJSON: `{"builderName":"Bob Builder","agentName":"Scout","look":{"style":"kit","color":"#0ea5e9"},"note":"Back at 3.","timeZone":null}`,
		deskSVG:  "<svg/>",
	}, nil)
	if w, err := SyncDesk(context.Background(), ds2, scope, FleetBrokerConfiguredUserDesk{BuilderName: "Bob Builder", AgentName: "Scout", Look: ocean}); err != nil || w {
		t.Fatalf("expected no rewrite: %v, %v", w, err)
	}
	delete(fs2.files, deskSVG)
	if w, err := SyncDesk(context.Background(), ds2, scope, FleetBrokerConfiguredUserDesk{BuilderName: "Bob Builder", AgentName: "Scout", Look: ocean}); err != nil || !w {
		t.Fatalf("expected svg rewrite: %v, %v", w, err)
	}
	var saved map[string]any
	_ = json.Unmarshal([]byte(fs2.files[deskJSON].content), &saved)
	if saved["note"] != "Back at 3." {
		t.Fatalf("lost note: %v", saved)
	}

	coralRaw, _ := json.Marshal(FleetBrokerConfiguredUserDesk{BuilderName: "Bob Builder", AgentName: "Scout", Look: coral})
	dsAccent, _, logsAccent, accentCalls := makeDesk(map[string]string{
		styleFile:  "familiar\n",
		themeFile:  "octogee\n",
		colorsFile: "mode = \"light\"\naccent = \"#e74e3c\"\n",
		deskJSON:   string(coralRaw),
		deskSVG:    "<svg/>",
	}, func(_, _, _ string) *http.Response {
		return jsonResponse(200, map[string]any{"style": "familiar", "accent": "#0ea5e9"})
	})
	if _, err := SyncDesk(context.Background(), dsAccent, scope, FleetBrokerConfiguredUserDesk{BuilderName: "Bob Builder", AgentName: "Scout", Look: ocean}); err != nil {
		t.Fatal(err)
	}
	if len(*accentCalls) != 1 || !logsAccent.contains("accent refreshed to #0ea5e9") {
		t.Fatalf("accent refresh failed: %v %+v", *accentCalls, logsAccent.entries)
	}

	tzInstalled := "Etc/UTC"
	dsTZ, _, logsTZ, tzCalls := makeDesk(nil, func(u, method, body string) *http.Response {
		if strings.HasSuffix(u, "/timezone") {
			if method == "POST" {
				var p struct {
					TimeZone string `json:"timeZone"`
				}
				_ = json.Unmarshal([]byte(body), &p)
				tzInstalled = p.TimeZone
			}
			return jsonResponse(200, map[string]any{"timeZone": tzInstalled})
		}
		return textResponse(200, "{}")
	})
	tz := "America/Chicago"
	if _, err := SyncDesk(context.Background(), dsTZ, scope, FleetBrokerConfiguredUserDesk{BuilderName: "Bob Builder", AgentName: "Scout", Look: ocean, TimeZone: &tz}); err != nil {
		t.Fatal(err)
	}
	if len(*tzCalls) != 2 || !logsTZ.contains("VM time zone set to America/Chicago (was Etc/UTC)") {
		t.Fatalf("timezone set failed: %v", *tzCalls)
	}
	if _, err := SyncDesk(context.Background(), dsTZ, scope, FleetBrokerConfiguredUserDesk{BuilderName: "Bob Builder", AgentName: "Scout", Look: ocean, TimeZone: &tz}); err != nil {
		t.Fatal(err)
	}
	if len(*tzCalls) != 3 {
		t.Fatalf("expected idempotent GET only on second sync, got %d calls", len(*tzCalls))
	}

	dsMissingSecret, _, _, _ := makeDesk(map[string]string{secretFile: ""}, func(_, _, _ string) *http.Response {
		return jsonResponse(200, map[string]any{"timeZone": "Etc/UTC"})
	})
	if _, err := SyncDesk(context.Background(), dsMissingSecret, scope, FleetBrokerConfiguredUserDesk{BuilderName: "Bob Builder", AgentName: "Scout", Look: ocean, TimeZone: &tz}); err == nil || !strings.Contains(err.Error(), "desktop control secret is unavailable") {
		t.Fatalf("expected missing secret error, got %v", err)
	}
}
