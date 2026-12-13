package openclawboot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

const unmatchedAgent = "octogee-unmatched-route"

type doctorObject = map[string]any

func object(v any) doctorObject { m, _ := v.(doctorObject); return m }
func text(v any) string         { s, _ := v.(string); return s }

type fileSnapshot struct {
	path string
	info os.FileInfo
	data []byte
}

// Open the original inode without following a final link. Check all parents
// and the named inode too, including on each subsequent authority check.
func canonicalFile(path string) (*os.File, os.FileInfo, error) {
	name, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	named, nameErr := os.Lstat(name)
	resolved, pathErr := filepath.EvalSymlinks(name)
	if err != nil || nameErr != nil || pathErr != nil || resolved != name || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 || !os.SameFile(named, info) {
		_ = f.Close()
		return nil, nil, errors.New("source Doctor requires a canonical file")
	}
	return f, info, nil
}
func snapshot(path string) (fileSnapshot, error) {
	f, info, err := canonicalFile(path)
	if err != nil {
		return fileSnapshot{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	return fileSnapshot{path, info, data}, err
}
func (s fileSnapshot) unchanged() error {
	next, err := snapshot(s.path)
	if err != nil || !os.SameFile(s.info, next.info) || !bytes.Equal(s.data, next.data) {
		return fmt.Errorf("source Doctor original file changed: %s", s.path)
	}
	return nil
}
func closedAnchor(s fileSnapshot) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(s.path + suffix); !errors.Is(err, os.ErrNotExist) {
			return errors.New("source Doctor PostgreSQL anchor is not closed")
		}
	}
	return nil
}
func parseConfig(raw []byte) (doctorObject, error) {
	var config doctorObject
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&config) != nil || config == nil || d.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid OpenClaw config")
	}
	return config, nil
}
func configuredEntries(config doctorObject) (doctorObject, error) {
	agents := object(config["agents"])
	entries := object(agents["entries"])
	_, list := agents["list"]
	if agents["ownership"] != "explicit" || entries == nil || list {
		return nil, errors.New("source Doctor requires canonical explicit agent entries")
	}
	return entries, nil
}
func hasUnmatched(config, entries doctorObject) bool {
	if entries[unmatchedAgent] != nil {
		return true
	}
	bindings, _ := config["bindings"].([]any)
	for _, b := range bindings {
		if object(b)["agentId"] == unmatchedAgent {
			return true
		}
	}
	return false
}
func accountForAgent(id string) string {
	parsed := identity.ParseAgentID(id)
	switch parsed.Kind {
	case identity.AgentKindCoach:
		return parsed.Username + "-coach"
	case identity.AgentKindProject:
		return parsed.Username + "-proj-" + parsed.Project
	}
	return ""
}

// Preserve unselected Mattermost account definitions for diagnostics, but
// disable them. Refuse ambiguous owners before invoking any repair command.
func projectMattermost(config, known, serving doctorObject, env func(string) string) error {
	channels := object(config["channels"])
	if _, set := channels["mattermost"]; !set {
		return nil
	}
	mm := object(channels["mattermost"])
	accounts := object(mm["accounts"])
	if _, set := mm["accounts"]; mm == nil || set && accounts == nil {
		return errors.New("invalid Mattermost channel or accounts")
	}
	owners := map[string]string{}
	for id := range known {
		if account := accountForAgent(id); account != "" {
			owners[account] = id
		}
	}
	bindings, _ := config["bindings"].([]any)
	bound := map[string]string{}
	for _, v := range bindings {
		b := object(v)
		match := object(b["match"])
		account, ok := match["accountId"].(string)
		if match["channel"] != "mattermost" || !ok || account == "*" {
			continue
		}
		id := text(b["agentId"])
		if id == "" || bound[account] != "" && bound[account] != id {
			return errors.New("ambiguous Mattermost binding")
		}
		bound[account] = id
	}
	check := func(key string, account doctorObject) error {
		if account == nil {
			return errors.New("ambiguous Mattermost account")
		}
		if owner := owners[key]; owner != "" {
			if bound[key] != "" && bound[key] != owner {
				return errors.New("conflicting Mattermost account ownership")
			}
			if _, keep := serving[owner]; !keep {
				account["enabled"] = false
			}
			return nil
		}
		_, unmatched := serving[unmatchedAgent]
		if account["enabled"] == false || mm["enabled"] == false || unmatched && bound[key] == unmatchedAgent {
			return nil
		}
		return errors.New("source Doctor Mattermost account ownership unavailable")
	}
	for key, v := range accounts {
		if err := check(key, object(v)); err != nil {
			return err
		}
	}
	implicit := strings.TrimSpace(text(mm["botToken"])) != "" || object(mm["botToken"]) != nil || strings.TrimSpace(env("MATTERMOST_BOT_TOKEN")) != ""
	if _, set := accounts["default"]; !set && implicit && (len(accounts) == 0 || strings.TrimSpace(text(mm["baseUrl"])) != "") {
		return check("default", doctorObject{})
	}
	return nil
}

func projectServingConfig(config doctorObject, stores []doctorStore, env func(string) string) error {
	entries, err := configuredEntries(config)
	if err != nil {
		return err
	}
	known := maps.Clone(entries)
	serving := doctorObject{}
	for _, s := range stores {
		known[s.id] = true
		if entry, ok := entries[s.id]; ok {
			serving[s.id] = entry
		}
	}
	if len(serving) == 0 {
		return errors.New("source Doctor cannot start an empty authoritative roster")
	}
	if err := projectMattermost(config, known, serving, env); err != nil {
		return err
	}
	object(config["agents"])["entries"] = serving
	if bindings, ok := config["bindings"].([]any); ok {
		kept := make([]any, 0, len(bindings))
		for _, v := range bindings {
			id, present := object(v)["agentId"].(string)
			if _, keep := serving[id]; !present || keep {
				kept = append(kept, v)
			}
		}
		config["bindings"] = kept
	}
	return nil
}
