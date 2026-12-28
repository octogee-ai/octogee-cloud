package repocheck

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type manifest struct {
	Name                                                                  string
	PackageManager                                                        string
	Workspaces                                                            any
	Exports                                                               any
	Dependencies, DevDependencies, OptionalDependencies, PeerDependencies map[string]string
	PeerDependenciesMeta                                                  map[string]struct{ Optional bool }
}

func (m manifest) sections() map[string]map[string]string {
	return map[string]map[string]string{
		"dependencies": m.Dependencies, "devDependencies": m.DevDependencies,
		"optionalDependencies": m.OptionalDependencies, "peerDependencies": m.PeerDependencies,
	}
}

const minimumReleaseMinutes = 7 * 24 * 60

var (
	packageManifest = regexp.MustCompile(`(?:^|/)package\.json$`)
	fixture         = regexp.MustCompile(`(?:^|/)(?:fixtures|templates|vendor)/`)
	otherLock       = regexp.MustCompile(`(?:^|/)(?:package-lock\.json|npm-shrinkwrap\.json|yarn\.lock|pnpm-lock\.yaml)$`)
	buildOutput     = regexp.MustCompile(`(?:^|/)dist/`)
	pinnedManager   = regexp.MustCompile(`^pnpm@\d+\.\d+\.\d+$`)
	releaseAge      = regexp.MustCompile(`(?m)^minimumReleaseAge: (\d+)$`)
	allowedBuilds   = regexp.MustCompile(`(?m)^allowBuilds:$`)
	localDependency = regexp.MustCompile(`^(?:file|link|portal):(.+)$`)
	locks           = []string{"pnpm-lock.yaml", "gateway/isolated-toolchain/package-lock.json", "scripts/ci/clawhub-cli/package-lock.json"}
	otherRunners    = []string{"jest", "ts-jest", "mocha"}
)

func manifests(r Repository) ([]string, error) {
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	var root manifest
	if err := r.decode("package.json", &root); err != nil {
		return nil, err
	}
	if !pinnedManager.MatchString(root.PackageManager) || root.Workspaces != nil {
		report("package.json must pin an exact pnpm version and leave workspaces to pnpm-workspace.yaml")
	}
	workspace, err := r.read("pnpm-workspace.yaml")
	if err != nil {
		return nil, err
	}
	if age := releaseAge.FindStringSubmatch(workspace); age == nil {
		report("pnpm-workspace.yaml has no minimumReleaseAge")
	} else if minutes, _ := strconv.Atoi(age[1]); minutes < minimumReleaseMinutes {
		report("pnpm-workspace.yaml installs releases younger than seven days")
	}
	if !allowedBuilds.MatchString(workspace) {
		report("pnpm-workspace.yaml does not name the packages that may run install scripts")
	}

	internal := map[string]bool{}
	parsed := map[string]manifest{}
	for _, file := range r.matching(packageManifest) {
		if fixture.MatchString(file) {
			continue
		}
		var m manifest
		if err := r.decode(file, &m); err != nil {
			return nil, err
		}
		parsed[file] = m
		if strings.Count(file, "/") == 1 {
			internal[m.Name] = true
		}
	}
	for file, m := range parsed {
		for section, dependencies := range m.sections() {
			for name, version := range dependencies {
				entry := file + " " + section + "." + name
				if internal[name] && section != "peerDependencies" && version != "workspace:*" {
					report("%s must be workspace:*, not %s", entry, version)
				}
				if slices.Contains(otherRunners, name) || strings.HasPrefix(name, "@jest/") {
					report("%s adds a second test runner", entry)
				}
				if local := localDependency.FindStringSubmatch(version); local != nil && reached(file, local[1]) == outside {
					report("%s comes from outside the repository", entry)
				}
				optional := section == "peerDependencies" && m.PeerDependenciesMeta[name].Optional
				if section == "devDependencies" {
					continue
				}
				if strings.HasPrefix(name, "firebase-") && slices.Contains(testPackages, name) && !optional || file == "core/package.json" && slices.Contains(testPackages, name) {
					report("%s installs a test-only package for consumers", entry)
				}
			}
		}
		if exports, ok := m.Exports.(map[string]any); ok && file == "core/package.json" {
			for subpath := range maps.Keys(exports) {
				if strings.HasPrefix(subpath, "./testing/") {
					report("%s exports %s; test helpers belong in core-testing", file, subpath)
				}
			}
		}
	}
	for _, file := range r.files {
		if otherLock.MatchString(file) && !fixture.MatchString(file) && !slices.Contains(locks, file) {
			report("%s: the workspace has one lockfile, pnpm-lock.yaml", file)
		}
		if buildOutput.MatchString(file) {
			report("%s: build output is not committed", file)
		}
	}
	return unique(problems), nil
}

var (
	services = []string{
		"platform-api", "gateway-edge", "llm-broker", "fleet-controller", "provisioning-service",
		"npm-cache-proxy", "gateway-router", "mattermost-callback-router",
	}
	goLocalModule = regexp.MustCompile(`(?m)=>\s+(\.\.?/\S+)`)
)

func serviceBoundary(r Repository) ([]string, error) {
	var problems []string
	names := map[string]string{}
	for _, service := range services {
		var m manifest
		if err := r.decode(service+"/package.json", &m); err != nil {
			return nil, err
		}
		names[m.Name] = service
	}
	for _, service := range services {
		foreign := func(target string) bool { return target != service && slices.Contains(services, target) }
		broad := func(pattern string) bool {
			return pattern == "" || slices.ContainsFunc(services, func(name string) bool {
				matched, err := path.Match(pattern, name)
				return name != service && (matched || err != nil)
			})
		}
		var m manifest
		if err := r.decode(service+"/package.json", &m); err != nil {
			return nil, err
		}
		for _, dependencies := range m.sections() {
			for name := range dependencies {
				if foreign(names[name]) {
					problems = append(problems, fmt.Sprintf("%s/package.json depends on %s", service, names[name]))
				}
			}
		}
		dockerfile, err := r.read(service + "/Dockerfile")
		if err != nil {
			return nil, err
		}
		for _, source := range copied(dockerfile) {
			if target, _, _ := strings.Cut(path.Clean("/" + source)[1:], "/"); broad(target) {
				problems = append(problems, fmt.Sprintf("%s/Dockerfile copies %s", service, source))
			}
		}
	}
	for _, file := range r.files {
		service := component(file)
		if !slices.Contains(services, service) || !strings.HasSuffix(file, "/go.mod") {
			continue
		}
		module, err := r.read(file)
		if err != nil {
			return nil, err
		}
		for _, match := range goLocalModule.FindAllStringSubmatch(module, -1) {
			if target := reached(file, match[1]); target != service && slices.Contains(services, target) {
				problems = append(problems, fmt.Sprintf("%s replaces a module with %s", file, target))
			}
		}
	}
	return unique(problems), nil
}
