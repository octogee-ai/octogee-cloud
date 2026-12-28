package repocheck

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

var (
	narrative    = regexp.MustCompile(`//\s*(?:WHY:|added for )`)
	emulatorSpec = regexp.MustCompile(`\.emulator\.spec\.ts$`)
	published    = regexp.MustCompile(`^(?:AGENTS|README|CONTRIBUTING)\.md$|^docs/.*\.md$`)
	fence        = regexp.MustCompile("(?s)```.*?```")
	link         = regexp.MustCompile(`(!?)\[[^\]]+\]\(([^)#\s]+)(?:#[^)\s]*)?(?:\s+(?:"[^"]*"|'[^']*'))?\s*\)`)
	external     = regexp.MustCompile(`^(?:https?|mailto|file):`)
	toolsHeading = regexp.MustCompile(`(?m)^## Tools\s*$`)

	// Every agent turn pays for these files.
	contextBudgets = map[string]int{
		"AGENTS.md":                                   1024,
		"templates/tiers/default/AGENTS.md":           4500,
		"templates/claws/project/workspace/AGENTS.md": 2200,
		"templates/claws/coach/workspace/AGENTS.md":   1500,
	}
)

func sourceConventions(r Repository) ([]string, error) {
	var problems []string
	for _, file := range r.matching(emulatorSpec) {
		problems = append(problems, file+": emulator specs live with the product")
	}
	for _, file := range r.matching(code) {
		if testCode.MatchString(file) || fixture.MatchString(file) {
			continue
		}
		source, err := r.read(file)
		if err != nil {
			return nil, err
		}
		for i, line := range strings.Split(source, "\n") {
			if strings.Contains(line, "//") && narrative.MatchString(line) {
				problems = append(problems, fmt.Sprintf("%s:%d narrates a change; put it in the pull request", file, i+1))
			}
		}
	}
	return problems, nil
}

func documentation(r Repository) ([]string, error) {
	var problems []string
	for _, file := range r.matching(published) {
		source, err := r.read(file)
		if err != nil {
			return nil, err
		}
		for _, match := range link.FindAllStringSubmatch(fence.ReplaceAllString(source, ""), -1) {
			if target := match[2]; match[1] == "" && !external.MatchString(target) && !r.exists(path.Join(path.Dir(file), target)) {
				problems = append(problems, fmt.Sprintf("%s links to %s, which does not exist", file, target))
			}
		}
	}
	for file, budget := range contextBudgets {
		source, err := r.read(file)
		if err != nil {
			return nil, err
		}
		if len(source) > budget {
			problems = append(problems, fmt.Sprintf("%s has %d bytes; its budget is %d", file, len(source), budget))
		}
		if file != "AGENTS.md" && (strings.Contains(source, "TOOLS.md") || toolsHeading.MatchString(source) || strings.Contains(source, "{{")) {
			problems = append(problems, file+" repeats tool instructions or has an unfilled placeholder")
		}
	}
	if r.exists("templates/tiers/default/TOOLS.md") {
		problems = append(problems, "templates/tiers/default/TOOLS.md: AGENTS.md is the only instruction file")
	}
	return problems, nil
}
