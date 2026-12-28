package configureduserbootstrap

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

func TestAnIncompleteDeskIdentityIsRefused(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
		ok    bool
	}{
		{"timeZone", "America/Chicago", true},
		{"timeZone", nil, true},
		{"timeZone", "../etc", false},
		{"timeZone", "Mars/Olympus", false},
		{"timeZone", 7.0, false},
		{"look", map[string]any{"style": "dragon", "color": "#0ea5e9"}, false},
		{"look", map[string]any{"style": "kit", "color": "red"}, false},
		{"look", nil, false},
		{"builderName", 7.0, false},
		{"agentName", nil, false},
	} {
		desk := map[string]any{"builderName": "Bob", "agentName": "Scout", "look": map[string]any{"style": "kit", "color": "#0ea5e9"}}
		maps.Copy(desk, map[string]any{tc.field: tc.value})
		if _, ok := ParseDeskIdentity(desk); ok != tc.ok {
			t.Errorf("%s %v: accepted %t", tc.field, tc.value, ok)
		}
	}
}

func TestADeskDrawingIsRepairedWithoutLosingTheUsersNote(t *testing.T) {
	const note = "Keep the blue lamp"
	home := t.TempDir()
	identity := filepath.Join(home, DeskConfigDir, "desk.json")
	if err := errors.Join(os.MkdirAll(filepath.Dir(identity), 0o755), os.WriteFile(identity, []byte(`{"note":"`+note+`"}`), 0o644)); err != nil {
		t.Fatal(err)
	}
	drawing := filepath.Join(home, DeskConfigDir, "desk.svg")
	desk := fleetbroker.ConfiguredUserDesk{BuilderName: "Bob", AgentName: "Scout", Look: fleetbroker.AgentLook{Style: "kit", Color: "#0ea5e9"}}
	want, err := CharacterSVG(desk.Look)
	if err != nil {
		t.Fatal(err)
	}
	for _, damage := range []func() error{
		func() error { return nil },
		func() error { return os.Remove(drawing) },
		func() error { return os.WriteFile(drawing, []byte("<svg/>"), 0o644) },
	} {
		if err := damage(); err != nil {
			t.Fatal(err)
		}
		written, err := WriteDeskIdentity(home, desk, nil)
		got, readErr := os.ReadFile(drawing)
		if err != nil || readErr != nil || !written || string(got) != want {
			t.Fatalf("written %t, %v, %v, drawing %.40s", written, err, readErr, got)
		}
		var stored map[string]any
		raw, err := os.ReadFile(identity)
		if err != nil || json.Unmarshal(raw, &stored) != nil || stored["note"] != note || stored["agentName"] != "Scout" {
			t.Fatalf("the repair left %s, %v", raw, err)
		}
	}
	if entries, err := os.ReadDir(filepath.Dir(drawing)); err != nil || len(entries) != 2 {
		t.Errorf("left %v, %v", entries, err)
	}
}
