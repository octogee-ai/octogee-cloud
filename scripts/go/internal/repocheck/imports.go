package repocheck

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const importRules = "scripts/lib/component-imports.json"

var (
	code         = regexp.MustCompile(`\.(?:ts|tsx|mts|cts|js|mjs|cjs)$`)
	testCode     = regexp.MustCompile(`(?:^|/)(?:__tests__|fixtures|test-setup)/|^(?:tests|core-testing)/|\.(?:spec|test)\.[cm]?[jt]sx?$`)
	specifier    = regexp.MustCompile(`\b(?:from\s*|import\s*\(?\s*|require\(\s*|vi\.(?:(?:do)?[mM]ock|importActual(?:<[^>]*>)?)\(\s*)["']([^"'\s]+)["']`)
	testPackages = []string{"@types/supertest", "firebase-admin", "firebase-functions", "supertest", "vitest"}
	libraryOnly  = []string{"provisioning-service", "npm-cache-proxy", "gateway-router", "mattermost-callback-router", "vm-gateway-agent"}
)

func imports(source string) []string {
	var found []string
	for _, match := range specifier.FindAllStringSubmatch(source, -1) {
		found = append(found, match[1])
	}
	return found
}

func packageOf(specifier string) string {
	parts := strings.Split(specifier, "/")
	if strings.HasPrefix(specifier, "@") && len(parts) > 1 {
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

func componentImports(r Repository) ([]string, error) {
	var rules struct{ Libraries, Exceptions []string }
	if err := r.decode(importRules, &rules); err != nil {
		return nil, err
	}
	owners := map[string]string{}
	for _, file := range r.files {
		if name, found := strings.CutSuffix(file, "/package.json"); found && !strings.Contains(name, "/") {
			var manifest struct{ Name string }
			if err := r.decode(file, &manifest); err != nil {
				return nil, err
			}
			owners[manifest.Name] = name
		}
	}
	var crossed, problems []string
	for _, file := range r.matching(code) {
		own := component(file)
		if own == "" {
			continue
		}
		source, err := r.read(file)
		if err != nil {
			return nil, err
		}
		for _, specifier := range imports(source) {
			name := packageOf(specifier)
			if strings.HasPrefix(specifier, "./") || strings.HasPrefix(specifier, "../") {
				if target := reached(file, specifier); target != own {
					crossed = append(crossed, file+" -> "+target)
				}
			} else if target := owners[name]; target != "" && target != own && !slices.Contains(rules.Libraries, target) {
				crossed = append(crossed, file+" -> "+target+" (package)")
			}
			if slices.Contains(testPackages, name) && !testCode.MatchString(file) && (strings.HasPrefix(file, "core/src/") || strings.HasPrefix(name, "firebase-")) {
				problems = append(problems, fmt.Sprintf("%s loads the test-only package %s", file, name))
			}
			if strings.HasPrefix(file, "shared/types/") && !testCode.MatchString(file) &&
				!strings.HasPrefix(specifier, ".") && !strings.HasPrefix(specifier, "node:") {
				problems = append(problems, fmt.Sprintf("%s imports %s; shared types import nothing from other packages", file, specifier))
			}
		}
	}
	for _, crossing := range crossed {
		if !slices.Contains(rules.Exceptions, crossing) {
			problems = append(problems, crossing+": import a library by its package name; another component's code is not importable")
		}
	}
	for _, exception := range rules.Exceptions {
		if !slices.Contains(crossed, exception) {
			problems = append(problems, exception+": this exception no longer occurs; remove it from "+importRules)
		}
		if slices.Contains(libraryOnly, component(exception)) {
			problems = append(problems, exception+": this service imports libraries only and gets no exception")
		}
	}
	return unique(problems), nil
}
