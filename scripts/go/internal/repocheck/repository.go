// Package repocheck finds changes that break the rules every part of the platform repository follows.
package repocheck

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Repository is the set of files that belong to a checkout.
type Repository struct {
	root  string
	files []string
}

// Checks names each rule. A check returns one line for each place that breaks it.
var Checks = map[string]func(Repository) ([]string, error){
	"component imports":    componentImports,
	"dependency manifests": manifests,
	"dependency updates":   dependencyUpdates,
	"build context":        buildContext,
	"images":               images,
	"service boundary":     serviceBoundary,
	"source conventions":   sourceConventions,
	"documentation":        documentation,
	"workspace templates":  workspaceTemplates,
	"ignored advisories":   ignoredAdvisories,
}

// Open lists the tracked files of a Git checkout, or every file of an exported tree.
func Open(root string) (Repository, error) {
	repository := Repository{root: root}
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
		if err != nil {
			return repository, fmt.Errorf("list tracked files: %w", err)
		}
		for file := range strings.SplitSeq(string(out), "\x00") {
			if file != "" && repository.exists(file) {
				repository.files = append(repository.files, file)
			}
		}
		return repository, nil
	}
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		relative, err := filepath.Rel(root, name)
		repository.files = append(repository.files, filepath.ToSlash(relative))
		return err
	})
	return repository, err
}

func (r Repository) exists(file string) bool {
	_, err := os.Stat(filepath.Join(r.root, file))
	return err == nil
}

func (r Repository) read(file string) (string, error) {
	data, err := os.ReadFile(filepath.Join(r.root, file))
	return strings.ReplaceAll(string(data), "\r\n", "\n"), err
}

func (r Repository) decode(file string, target any) error {
	data, err := r.read(file)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(data), target); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}

func (r Repository) matching(pattern *regexp.Regexp) []string {
	var files []string
	for _, file := range r.files {
		if pattern.MatchString(file) {
			files = append(files, file)
		}
	}
	return files
}

func component(file string) string {
	name, _, nested := strings.Cut(file, "/")
	if !nested {
		return ""
	}
	return name
}

const outside = "(outside the repository)"

func reached(from, target string) string {
	resolved := path.Join(path.Dir(from), target)
	if path.IsAbs(target) || resolved == ".." || strings.HasPrefix(resolved, "../") {
		return outside
	}
	first, _, _ := strings.Cut(resolved, "/")
	return first
}

func unique(problems []string) []string {
	slices.Sort(problems)
	return slices.Compact(problems)
}
