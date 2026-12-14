// Package claudefirstrun updates the onboarding preferences of an already
// configured isolated Claude CLI. It never reads or copies credentials.
package claudefirstrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
)

func version(ctx context.Context, executable string) string {
	if executable == "" {
		executable = "claude"
	}
	cmd := exec.CommandContext(ctx, executable, "--version")
	cmd.Env = append(os.Environ(), "CLAUDE_BIN="+executable)
	output, err := cmd.Output()
	if err == nil {
		if fields := strings.Fields(string(output)); len(fields) > 0 {
			return fields[0]
		}
	}
	return ""
}

// Stamp shares the isolated boot and tool wrapper contract. Only the marker
// lookup follows CLAUDE_CONFIG_DIR. The preferences always live under HOME.
func Stamp(ctx context.Context, home, configDir, executable string) (string, error) {
	if home == "" {
		home = "/home/node"
	}
	if configDir == "" {
		configDir = filepath.Join(home, ".claude")
	}
	info, err := os.Stat(filepath.Join(configDir, ".credentials.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "skipped: no-credentials", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("expected a regular credentials file")
	}

	current := version(ctx, executable)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	path := filepath.Join(home, ".claude.json")
	cfg, err := readPreferences(path)
	if err != nil {
		return "", err
	}
	var last string
	_ = json.Unmarshal(cfg["lastOnboardingVersion"], &last)
	if string(cfg["hasCompletedOnboarding"]) == "true" && string(cfg["_hasCompletedAuthFlow"]) == "true" && (current == "" || last == current) {
		return "skipped: already-stamped", nil
	}
	cfg["hasCompletedOnboarding"] = json.RawMessage("true")
	cfg["_hasCompletedAuthFlow"] = json.RawMessage("true")
	if current != "" {
		cfg["lastOnboardingVersion"], err = json.Marshal(current)
		if err != nil {
			return "", err
		}
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	if err := atomicfile.WriteFileStrictAtomically(path, raw, 0600); err != nil {
		return "", err
	}
	return "stamped", nil
}

// Retain unknown preferences and large numeric IDs verbatim. Back up broken
// JSON before replacing it, leaving the original in place if publication fails.
func readPreferences(path string) (map[string]json.RawMessage, error) {
	cfg := map[string]json.RawMessage{}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected regular CLI preferences")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return cfg, nil
	}
	if !json.Valid(raw) {
		stamp := time.Now().UTC().Format("2006-01-02T15-04-05.000Z")
		return cfg, os.Link(path, path+".broken."+strings.Replace(stamp, ".", "-", 1))
	}
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg == nil {
		return nil, errors.New("expected a CLI preferences object")
	}
	return cfg, nil
}
