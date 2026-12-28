package repocheck

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var (
	dockerfiles = regexp.MustCompile(`(?:^|/)Dockerfile(?:\.[^/]+)?$|\.Dockerfile$`)
	fromLine    = regexp.MustCompile(`(?i)^FROM\s+(?:--\S+\s+)*(\S+)(?:\s+AS\s+(\S+))?$`)
	userLine    = regexp.MustCompile(`(?i)^USER\s+([^\s:]+)`)
	rootUser    = regexp.MustCompile(`^(?:root|0+)?$`)
	copyLine    = regexp.MustCompile(`(?i)^(?:COPY|ADD)\s+(.*)$`)
	digest      = regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)
	npmPatch    = regexp.MustCompile(`(?:patch|git apply)\b[^\n]*npm-(?:[\d.]+|\$\{?NPM_PACKAGE_VERSION\}?)\.patch`)
	buildCode   = regexp.MustCompile(`(?:^|/)Dockerfile(?:\.[^/]+)?$|\.(?:sh|mjs|js|ts|ya?ml)$`)
	nodeRuntime = regexp.MustCompile(`(?im)^FROM\s+(?:--\S+\s+)*node:|\b(?:pnpm|npm) (?:ci|install)\b|node_modules|NODE_BASE_IMAGE`)
	rolling     = []string{"archlinux:base", "archlinux:base-devel"}
	npmPatchers = []string{"docker/octogee-node-base/Dockerfile", "gateway/openclaw-tarball/pack-fork-tarball.sh"}
)

func instructions(dockerfile string) []string {
	var lines []string
	continued := false
	for line := range strings.SplitSeq(dockerfile, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		text, more := strings.CutSuffix(line, `\`)
		if continued {
			lines[len(lines)-1] += " " + strings.TrimSpace(text)
		} else {
			lines = append(lines, strings.TrimSpace(text))
		}
		continued = more
	}
	return lines
}

func copied(dockerfile string) []string {
	var sources []string
	for _, line := range instructions(dockerfile) {
		match := copyLine.FindStringSubmatch(line)
		if match == nil || strings.Contains(match[1], "--from=") {
			continue
		}
		words := slices.DeleteFunc(strings.Fields(match[1]), func(word string) bool { return strings.HasPrefix(word, "--") })
		if rest := strings.Join(words, " "); strings.HasPrefix(rest, "[") {
			words = nil
			if json.Unmarshal([]byte(rest), &words) != nil {
				continue
			}
		}
		if len(words) > 1 {
			sources = append(sources, words[:len(words)-1]...)
		}
	}
	return sources
}

func images(r Repository) ([]string, error) {
	var problems []string
	for _, file := range r.matching(dockerfiles) {
		if fixture.MatchString(file) {
			continue
		}
		source, err := r.read(file)
		if err != nil {
			return nil, err
		}
		stages, user := []string{"scratch"}, ""
		for _, line := range instructions(source) {
			if named := userLine.FindStringSubmatch(line); named != nil {
				user = named[1]
			}
			stage := fromLine.FindStringSubmatch(line)
			if stage == nil {
				continue
			}
			user = ""
			if !strings.Contains(stage[1], "$") && !digest.MatchString(stage[1]) && !slices.Contains(stages, stage[1]) && !slices.Contains(rolling, stage[1]) {
				problems = append(problems, fmt.Sprintf("%s builds from %s without a digest", file, stage[1]))
			}
			stages = append(stages, stage[2])
		}
		service := component(file)
		if !slices.Contains(services, service) || file != service+"/Dockerfile" {
			continue
		}
		if rootUser.MatchString(user) {
			problems = append(problems, file+" does not end as a non-root user")
		}
		if service != "platform-api" && nodeRuntime.MatchString(source) {
			problems = append(problems, file+" puts Node into the image of a Go service")
		}
	}
	for _, file := range r.matching(buildCode) {
		if fixture.MatchString(file) || testCode.MatchString(file) || slices.Contains(npmPatchers, file) {
			continue
		}
		source, err := r.read(file)
		if err != nil {
			return nil, err
		}
		if strings.Contains(source, ".patch") && npmPatch.MatchString(source) {
			problems = append(problems, file+" patches npm; use the shared Node base image")
		}
	}
	return unique(problems), nil
}

var credentials = []string{"**/.env", "**/.env.*", "**/secrets", "gha-creds-*.json"}

func buildContext(r Repository) ([]string, error) {
	source, err := r.read(".dockerignore")
	if err != nil {
		return nil, err
	}
	var entries, problems []string
	for line := range strings.SplitSeq(source, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			entries = append(entries, line)
		}
	}
	included := 0
	for i, entry := range entries {
		if strings.HasPrefix(entry, "!") {
			included = i
		}
	}
	for _, credential := range credentials {
		if !slices.Contains(entries[included:], credential) {
			problems = append(problems, ".dockerignore lets "+credential+" into image builds")
		}
	}
	for _, entry := range entries {
		name := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(entry, "!"), "/**"), "/")
		if !strings.Contains(name, "*") && name != ".git" && !r.exists(name) {
			problems = append(problems, ".dockerignore names "+name+", which does not exist")
		}
	}
	return problems, nil
}
