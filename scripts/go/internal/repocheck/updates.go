package repocheck

import (
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"

	"gopkg.in/yaml.v3"
)

const (
	dependabot   = ".github/dependabot.yml"
	imageRefresh = "scripts/ci/weekly-image-refresh.mjs"
)

var (
	testFixture  = regexp.MustCompile(`(?:^|/)fixtures/`)
	workflow     = regexp.MustCompile(`^\.github/workflows/[^/]+\.ya?ml$`)
	action       = regexp.MustCompile(`(?:^|/)action\.ya?ml$`)
	remoteAction = regexp.MustCompile(`(?m)^\s*(?:-\s+)?uses:\s*["']?[^\s"'./][^\s"']*@`)
	crate        = regexp.MustCompile(`(?:^|/)Cargo\.toml$`)
	argLine      = regexp.MustCompile(`(?i)^ARG\s+(\w+)(?:="?([^\s"]*))?`)
	localVersion = regexp.MustCompile(`^(?:workspace|file|link|portal):`)
)

func (r Repository) decodeYAML(file string, target any) error {
	data, err := r.read(file)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal([]byte(data), target); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}

func matches(patterns []string, name string) bool {
	return slices.ContainsFunc(patterns, func(pattern string) bool {
		matched, _ := path.Match(pattern, name)
		return matched
	})
}

func (m manifest) usesRegistry() bool {
	for _, dependencies := range m.sections() {
		for _, version := range dependencies {
			if !localVersion.MatchString(version) {
				return true
			}
		}
	}
	return false
}

func externalImage(dockerfile string) bool {
	stages, defaults := []string{"scratch", ""}, map[string]string{}
	for _, line := range instructions(dockerfile) {
		if argument := argLine.FindStringSubmatch(line); argument != nil {
			defaults[argument[1]] = argument[2]
			continue
		}
		stage := fromLine.FindStringSubmatch(line)
		if stage == nil {
			continue
		}
		if !slices.Contains(stages, os.Expand(stage[1], func(name string) string { return defaults[name] })) {
			return true
		}
		stages = append(stages, stage[2])
	}
	return false
}

// outsideVersions names, for each Dependabot ecosystem and directory, a file that pins something from outside.
func outsideVersions(r Repository) (map[string]map[string]string, error) {
	pinned := map[string]map[string]string{"npm": {}, "docker": {}, "github-actions": {}, "cargo": {}}
	var workspace struct{ Packages []string }
	if err := r.decodeYAML("pnpm-workspace.yaml", &workspace); err != nil {
		return nil, err
	}
	for _, file := range r.files {
		directory := path.Join("/", path.Dir(file))
		switch {
		case packageManifest.MatchString(file) && !testFixture.MatchString(file):
			var m manifest
			if err := r.decode(file, &m); err != nil {
				return nil, err
			}
			if matches(workspace.Packages, path.Dir(file)) {
				directory = "/"
			}
			if m.usesRegistry() {
				pinned["npm"][directory] = file
			}
		case crate.MatchString(file):
			pinned["cargo"][directory] = file
		case dockerfiles.MatchString(file):
			source, err := r.read(file)
			if err != nil {
				return nil, err
			}
			if externalImage(source) {
				pinned["docker"][directory] = file
			}
		case workflow.MatchString(file) || action.MatchString(file):
			source, err := r.read(file)
			if err != nil {
				return nil, err
			}
			if workflow.MatchString(file) {
				directory = "/"
			}
			if remoteAction.MatchString(source) {
				pinned["github-actions"][directory] = file
			}
		}
	}
	return pinned, nil
}

func dependencyUpdates(r Repository) ([]string, error) {
	var config struct {
		Updates []struct {
			Ecosystem   string `yaml:"package-ecosystem"`
			Directory   string
			Directories []string
		}
	}
	if err := r.decodeYAML(dependabot, &config); err != nil {
		return nil, err
	}
	pinned, err := outsideVersions(r)
	if err != nil {
		return nil, err
	}
	followed := map[string][]string{}
	for _, update := range config.Updates {
		if update.Directory != "" {
			update.Directories = append(update.Directories, update.Directory)
		}
		followed[update.Ecosystem] = append(followed[update.Ecosystem], update.Directories...)
	}
	var problems []string
	for ecosystem, directories := range pinned {
		for directory, file := range directories {
			if ecosystem == "docker" && r.exists(imageRefresh) || matches(followed[ecosystem], directory) {
				continue
			}
			problems = append(problems, fmt.Sprintf("%s has versions that nothing updates; add %s in %s to %s", file, directory, ecosystem, dependabot))
		}
		for _, entry := range followed[ecosystem] {
			used := false
			for directory := range directories {
				used = used || matches([]string{entry}, directory)
			}
			if !used {
				problems = append(problems, fmt.Sprintf("%s follows %s in %s, which has none", dependabot, ecosystem, entry))
			}
		}
	}
	return unique(problems), nil
}
