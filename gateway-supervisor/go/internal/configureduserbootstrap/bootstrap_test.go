package configureduserbootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
)

type stubBroker struct {
	bootstrapFn   func(context.Context, string) (fleetbroker.ConfiguredUserBootstrap, error)
	uidForSlugFn  func(context.Context, string) (string, error)
	provisionMMFn func(context.Context, string) (map[string]any, error)
	setMMFn       func(context.Context, string, map[string]any) error
	ensureIDsFn   func(context.Context, string, []string) error
}

func (s *stubBroker) ConfiguredUserBootstrap(ctx context.Context, slug string) (fleetbroker.ConfiguredUserBootstrap, error) {
	return s.bootstrapFn(ctx, slug)
}
func (s *stubBroker) UIDForSlug(ctx context.Context, slug string) (string, error) {
	return s.uidForSlugFn(ctx, slug)
}
func (s *stubBroker) ProvisionMattermost(ctx context.Context, uid string) (map[string]any, error) {
	return s.provisionMMFn(ctx, uid)
}
func (s *stubBroker) SetMattermostFields(ctx context.Context, uid string, mm map[string]any) error {
	return s.setMMFn(ctx, uid, mm)
}
func (s *stubBroker) EnsureAgentIds(ctx context.Context, uid string, ids []string) error {
	return s.ensureIDsFn(ctx, uid, ids)
}

func TestDeskIdentitySVGsAndPreservedNoteAndQuarantine(t *testing.T) {
	for _, style := range []string{"octo", "blob", "droplet", "ghost", "star", "kit"} {
		svg, err := CharacterSVG(fleetbroker.AgentLook{Style: style, Color: "#0ea5e9"})
		if err != nil {
			t.Fatalf("CharacterSVG(%s) failed: %v", style, err)
		}
		if !strings.HasPrefix(svg, `<svg xmlns="http://www.w3.org/2000/svg"`) || !strings.Contains(svg, `<g data-part="face">`) {
			t.Fatalf("unexpected SVG for %s: %s", style, svg)
		}
	}

	home := t.TempDir()
	tz := "America/Chicago"
	desk := fleetbroker.ConfiguredUserDesk{
		BuilderName: "Alice",
		AgentName:   "Scout",
		Look:        fleetbroker.AgentLook{Style: "kit", Color: "#0ea5e9"},
		TimeZone:    &tz,
	}
	dir := filepath.Join(home, DeskConfigDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "desk.json"), []byte(`{"note":"keep me"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	written, err := WriteDeskIdentity(home, desk, func() int64 { return 100 })
	if err != nil || !written {
		t.Fatalf("expected desk written, got written=%v err=%v", written, err)
	}
	rawJSON, _ := os.ReadFile(filepath.Join(dir, "desk.json"))
	if !strings.Contains(string(rawJSON), `"note": "keep me"`) {
		t.Fatalf("expected note preserved in desk.json, got %s", string(rawJSON))
	}

	written2, err := WriteDeskIdentity(home, desk, func() int64 { return 101 })
	if err != nil || written2 {
		t.Fatalf("expected idempotent second write=false, got written=%v err=%v", written2, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "desk.json"), []byte("not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = WriteDeskIdentity(home, desk, func() int64 { return 200 })
	var malformed *MalformedDeskFileError
	if !errors.As(err, &malformed) {
		t.Fatalf("expected MalformedDeskFileError, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "desk.json.malformed-200")); statErr != nil {
		t.Fatalf("expected quarantined file: %v", statErr)
	}
}

func TestHydrateConfiguredUserBootstrapFlow(t *testing.T) {
	openclawDir := t.TempDir()
	desktopHome := t.TempDir()
	calls := 0
	var gotSecrets mmsecrets.SecretChange

	deps := Dependencies{
		CreateClient: func(gatewayID, revisionID string) BrokerAPI {
			if gatewayID != "walter" {
				t.Fatalf("unexpected gatewayID %s", gatewayID)
			}
			return &stubBroker{
				bootstrapFn: func(_ context.Context, slug string) (fleetbroker.ConfiguredUserBootstrap, error) {
					calls++
					if calls == 1 {
						return fleetbroker.ConfiguredUserBootstrap{}, errors.New(`fleet-broker POST /internal/fleet/configured-builder-bootstrap → 404 {"error":"configured_builder_bootstrap_unavailable"}`)
					}
					return fleetbroker.ConfiguredUserBootstrap{
						UID:        "uid-alice",
						Slug:       slug,
						AgentID:    "octogee-alice-coach",
						AccountID:  "alice-coach",
						CoachToken: "coach-tok",
						ProjectCredentials: []fleetbroker.ConfiguredUserProjectCredential{{
							ProjectID: "orbit",
							AgentID:   "octogee-alice-proj-orbit-coach",
							AccountID: "alice-proj-orbit",
							Token:     "proj-tok",
						}},
						Desk: map[string]any{
							"builderName": "Alice",
							"agentName":   "Scout",
							"look":        map[string]any{"style": "octo", "color": "#e74e3c"},
							"timeZone":    "America/Los_Angeles",
						},
					}, nil
				},
				uidForSlugFn: func(context.Context, string) (string, error) { return "uid-alice", nil },
				provisionMMFn: func(context.Context, string) (map[string]any, error) {
					return map[string]any{"mattermost.teamId": "tm-1"}, nil
				},
				setMMFn:     func(context.Context, string, map[string]any) error { return nil },
				ensureIDsFn: func(context.Context, string, []string) error { return nil },
			}
		},
		WriteSecrets: func(_ context.Context, _ string, change mmsecrets.SecretChange) (bool, error) {
			gotSecrets = change
			return true, nil
		},
	}

	err := Hydrate(context.Background(), Input{
		OpenClawDir: openclawDir,
		GatewayID:   "walter",
		Slug:        "alice",
		DesktopHome: desktopHome,
	}, deps, "rev-9")
	if err != nil {
		t.Fatalf("Hydrate failed: %v", err)
	}
	if calls != 2 || gotSecrets.Set["alice-coach"] != "coach-tok" || gotSecrets.Set["alice-proj-orbit"] != "proj-tok" {
		t.Fatalf("unexpected secrets/calls: calls=%d secrets=%+v", calls, gotSecrets)
	}
	if _, err := os.Stat(filepath.Join(desktopHome, DeskConfigDir, "desk.svg")); err != nil {
		t.Fatalf("expected desk.svg created: %v", err)
	}

	errBad := Hydrate(context.Background(), Input{
		OpenClawDir: openclawDir,
		GatewayID:   "walter",
		Slug:        "alice",
	}, Dependencies{
		CreateClient: func(string, string) BrokerAPI {
			return &stubBroker{
				bootstrapFn: func(context.Context, string) (fleetbroker.ConfiguredUserBootstrap, error) {
					return fleetbroker.ConfiguredUserBootstrap{
						UID:                "uid-victim",
						Slug:               "victim",
						AgentID:            "octogee-victim-coach",
						AccountID:          "victim-coach",
						CoachToken:         "victim-tok",
						ProjectCredentials: []fleetbroker.ConfiguredUserProjectCredential{},
					}, nil
				},
			}
		},
	}, "")
	if errBad == nil || !strings.Contains(errBad.Error(), "identity mismatch") {
		t.Fatalf("expected identity mismatch error, got %v", errBad)
	}
	_ = json.Marshal
}
