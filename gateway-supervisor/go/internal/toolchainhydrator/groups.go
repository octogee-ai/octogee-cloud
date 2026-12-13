package toolchainhydrator

import (
	"encoding/json"
	"errors"
	"regexp"
)

type IsolatedToolGroup struct {
	ID                string
	Enabled           bool
	Delivery          string
	BaseImagePackages []string
	NPMPackages       map[string]string
	DebianPackages    []string
	Commands          []string
}

type UserStandaloneTool struct {
	Version string
	Sha256  string
}

type IsolatedToolGroups struct {
	SchemaVersion   int
	Groups          []IsolatedToolGroup
	PythonPackages  []string
	StandaloneTools map[string]UserStandaloneTool
}

var (
	groupIDRe = regexp.MustCompile(`^[a-z][a-z-]+$`)
	versionRe = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$`)
	sha256Re  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func errInvalidGroups() error {
	return errors.New("invalid-builder-tool-groups")
}

func exactKeys(m map[string]any, expected ...string) bool {
	if len(m) != len(expected) {
		return false
	}
	for _, k := range expected {
		if _, ok := m[k]; !ok {
			return false
		}
	}
	return true
}

func stringArray(v any) ([]string, bool) {
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, len(arr))
	for i, item := range arr {
		s, ok := item.(string)
		if !ok || s == "" {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

func versionMap(v any) (map[string]string, bool) {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil, false
	}
	out := make(map[string]string, len(m))
	for name, rawVer := range m {
		ver, ok := rawVer.(string)
		if name == "" || !ok || !versionRe.MatchString(ver) {
			return nil, false
		}
		out[name] = ver
	}
	return out, true
}

func standaloneToolMap(v any) (map[string]UserStandaloneTool, bool) {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil, false
	}
	out := make(map[string]UserStandaloneTool, len(m))
	for name, rawTool := range m {
		if name == "" {
			return nil, false
		}
		tool, ok := rawTool.(map[string]any)
		if !ok || tool == nil {
			return nil, false
		}
		expected := []string{"version"}
		if _, hasSha := tool["sha256"]; hasSha {
			expected = append(expected, "sha256")
		}
		if !exactKeys(tool, expected...) {
			return nil, false
		}
		ver, ok := tool["version"].(string)
		if !ok || !versionRe.MatchString(ver) {
			return nil, false
		}
		var sha string
		if rawSha, hasSha := tool["sha256"]; hasSha {
			s, ok := rawSha.(string)
			if !ok || !sha256Re.MatchString(s) {
				return nil, false
			}
			sha = s
		}
		out[name] = UserStandaloneTool{Version: ver, Sha256: sha}
	}
	return out, true
}

var allowedGroupKeys = map[string]bool{
	"id":                true,
	"enabled":           true,
	"delivery":          true,
	"baseImagePackages": true,
	"npmPackages":       true,
	"debianPackages":    true,
	"commands":          true,
}

func parseIsolatedToolGroup(v any) (IsolatedToolGroup, error) {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return IsolatedToolGroup{}, errInvalidGroups()
	}
	for k := range m {
		if !allowedGroupKeys[k] {
			return IsolatedToolGroup{}, errInvalidGroups()
		}
	}
	id, ok := m["id"].(string)
	if !ok || !groupIDRe.MatchString(id) {
		return IsolatedToolGroup{}, errInvalidGroups()
	}
	enabled, ok := m["enabled"].(bool)
	if !ok {
		return IsolatedToolGroup{}, errInvalidGroups()
	}
	delivery, ok := m["delivery"].(string)
	if !ok || (delivery != "base" && delivery != "npm") {
		return IsolatedToolGroup{}, errInvalidGroups()
	}

	var basePkgs, debPkgs, cmds []string
	var npmPkgs map[string]string
	payloadCount := 0

	if raw, exists := m["baseImagePackages"]; exists {
		arr, ok := stringArray(raw)
		if !ok {
			return IsolatedToolGroup{}, errInvalidGroups()
		}
		basePkgs = arr
		payloadCount++
	}
	if raw, exists := m["npmPackages"]; exists {
		vm, ok := versionMap(raw)
		if !ok {
			return IsolatedToolGroup{}, errInvalidGroups()
		}
		npmPkgs = vm
		payloadCount++
	}
	if raw, exists := m["debianPackages"]; exists {
		arr, ok := stringArray(raw)
		if !ok {
			return IsolatedToolGroup{}, errInvalidGroups()
		}
		debPkgs = arr
		payloadCount++
	}
	if raw, exists := m["commands"]; exists {
		arr, ok := stringArray(raw)
		if !ok {
			return IsolatedToolGroup{}, errInvalidGroups()
		}
		cmds = arr
		payloadCount++
	}
	if payloadCount == 0 {
		return IsolatedToolGroup{}, errInvalidGroups()
	}

	if delivery == "base" {
		if npmPkgs != nil {
			return IsolatedToolGroup{}, errInvalidGroups()
		}
	} else {
		if npmPkgs == nil || basePkgs != nil || debPkgs != nil {
			return IsolatedToolGroup{}, errInvalidGroups()
		}
	}

	return IsolatedToolGroup{
		ID:                id,
		Enabled:           enabled,
		Delivery:          delivery,
		BaseImagePackages: basePkgs,
		NPMPackages:       npmPkgs,
		DebianPackages:    debPkgs,
		Commands:          cmds,
	}, nil
}

func addUnique(values []string, seen map[string]struct{}) bool {
	for _, v := range values {
		if _, dup := seen[v]; dup {
			return false
		}
		seen[v] = struct{}{}
	}
	return true
}

func ParseIsolatedToolGroupsJSON(raw []byte) (*IsolatedToolGroups, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, errInvalidGroups()
	}
	manifest, ok := v.(map[string]any)
	if !ok || manifest == nil {
		return nil, errInvalidGroups()
	}
	sv, ok := manifest["schemaVersion"].(float64)
	if !ok || sv != 1 || !exactKeys(manifest, "schemaVersion", "groups", "pythonPackages", "standaloneTools") {
		return nil, errInvalidGroups()
	}
	rawGroups, ok := manifest["groups"].([]any)
	if !ok || len(rawGroups) == 0 {
		return nil, errInvalidGroups()
	}
	groups := make([]IsolatedToolGroup, 0, len(rawGroups))
	seenIDs := make(map[string]struct{})
	seenPkgs := make(map[string]struct{})
	seenCmds := make(map[string]struct{})
	for _, rg := range rawGroups {
		g, err := parseIsolatedToolGroup(rg)
		if err != nil {
			return nil, err
		}
		if !addUnique([]string{g.ID}, seenIDs) {
			return nil, errInvalidGroups()
		}
		var pkgs []string
		pkgs = append(pkgs, g.BaseImagePackages...)
		for k := range g.NPMPackages {
			pkgs = append(pkgs, k)
		}
		pkgs = append(pkgs, g.DebianPackages...)
		if !addUnique(pkgs, seenPkgs) || !addUnique(g.Commands, seenCmds) {
			return nil, errInvalidGroups()
		}
		groups = append(groups, g)
	}
	pythonPkgs, ok := stringArray(manifest["pythonPackages"])
	if !ok {
		return nil, errInvalidGroups()
	}
	if !addUnique(pythonPkgs, make(map[string]struct{})) {
		return nil, errInvalidGroups()
	}
	standalone, ok := standaloneToolMap(manifest["standaloneTools"])
	if !ok {
		return nil, errInvalidGroups()
	}
	return &IsolatedToolGroups{
		SchemaVersion:   1,
		Groups:          groups,
		PythonPackages:  pythonPkgs,
		StandaloneTools: standalone,
	}, nil
}

func EnabledNPMPackages(manifest *IsolatedToolGroups) map[string]string {
	out := make(map[string]string)
	for _, g := range manifest.Groups {
		if g.Enabled && g.Delivery == "npm" {
			for k, v := range g.NPMPackages {
				out[k] = v
			}
		}
	}
	return out
}

func NPMGroupCommands(manifest *IsolatedToolGroups) []string {
	var out []string
	for _, g := range manifest.Groups {
		if g.Enabled && g.Delivery == "npm" {
			for _, cmd := range g.Commands {
				if cmd != "chromium" {
					out = append(out, cmd)
				}
			}
		}
	}
	return out
}
