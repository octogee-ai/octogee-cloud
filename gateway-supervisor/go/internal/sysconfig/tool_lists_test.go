package sysconfig

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	tsToolListRe   = regexp.MustCompile(`(?s)(?:export )?const ([A-Z_]+) = \[(.*?)\] as const;`)
	tsToolFilterRe = regexp.MustCompile(`(?s)export const ([A-Z_]+) = ([A-Z_]+)\.filter\(\(tool\) =>(.*?)\);`)
	tsToolTokenRe  = regexp.MustCompile(`"([^"]+)"|\.\.\.([A-Z_]+)`)
	tsPrefixRe     = regexp.MustCompile(`startsWith\("([^"]+)"\)`)
)

func typescriptToolLists(t *testing.T) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "core", "src", "system-config-invariants.ts"))
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	bodies := map[string]string{}
	for _, m := range tsToolListRe.FindAllStringSubmatch(source, -1) {
		bodies[m[1]] = m[2]
	}
	lists := map[string][]string{}
	var resolve func(name string) []string
	resolve = func(name string) []string {
		if list, ok := lists[name]; ok {
			return list
		}
		body, ok := bodies[name]
		if !ok {
			t.Fatalf("TypeScript tool list %s not found", name)
		}
		var out []string
		for _, tok := range tsToolTokenRe.FindAllStringSubmatch(body, -1) {
			if tok[2] != "" {
				out = append(out, resolve(tok[2])...)
			} else {
				out = append(out, tok[1])
			}
		}
		lists[name] = out
		return out
	}
	for _, m := range tsToolFilterRe.FindAllStringSubmatch(source, -1) {
		var prefixes []string
		for _, p := range tsPrefixRe.FindAllStringSubmatch(m[3], -1) {
			prefixes = append(prefixes, p[1])
		}
		var out []string
		for _, tool := range resolve(m[2]) {
			if slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(tool, p) }) {
				out = append(out, tool)
			}
		}
		lists[m[1]] = out
	}
	for name := range bodies {
		resolve(name)
	}
	return lists
}

func TestGoToolListsMatchTheTypeScriptConstants(t *testing.T) {
	ts := typescriptToolLists(t)
	for name, goList := range map[string][]string{
		"USER_CODE_DENIED_TOOLS":             UserCodeDeniedTools(),
		"SHARED_COACH_CORE_TOOLS":            sharedCoachCoreTools,
		"USER_STRUCTURED_AVAILABLE_TOOLS":    userStructuredAvailableTools,
		"USER_WORKFLOW_TOOLS":                UserWorkflowTools(),
		"SHARED_COACH_ALLOWED_TOOLS":         sharedCoachAllowedTools(),
		"SHARED_UNKNOWN_AGENT_ALLOWED_TOOLS": SharedUnknownAgentAllowedTools(),
		"PRODUCTIVITY_TOOL_NAMES":            ProductivityToolNames(),
		"PROJECT_AGENT_ALLOWED_TOOLS":        ProjectAgentAllowedTools(),
		"PROJECT_AGENT_DENIED_TOOLS":         ProjectAgentDeniedTools(),
	} {
		want, ok := ts[name]
		if !ok || len(want) == 0 {
			t.Errorf("%s: TypeScript constant not read", name)
			continue
		}
		if !slices.Equal(goList, want) {
			t.Errorf("%s differs from TypeScript:\n go: %v\n ts: %v", name, goList, want)
		}
	}
}
