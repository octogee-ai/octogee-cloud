package projects

import (
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
)

const (
	ProjectStarterMaxLength         = 64
	ProjectStarterFilesMaxCount     = 200
	ProjectStarterFilesMaxBytes     = 2 * 1024 * 1024
	ProjectStarterFilePathMaxLength = 200
)

var (
	projectStarterRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	pathSegmentRe    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	base64PatternRe  = regexp.MustCompile(`^[A-Za-z0-9+/]*={0,2}$`)
	validRecipeSet   = map[string]bool{"static-site": true, "vite-static": true, "astro-static": true}
	reservedSlugSet  = map[string]bool{
		"channels": true, "members": true, "files": true, "canvas": true,
		"chat": true, "settings": true, "discover": true, "admin": true,
		"new": true, "create": true, "workspace": true,
	}
	validProjectIDRe = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
)

type ProjectStarterFile struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	Encoding string `json:"encoding,omitempty"`
}

func IsValidProjectRecipe(recipe string) bool {
	return validRecipeSet[recipe]
}

func DefaultProjectRecipe(projectType string) string {
	switch projectType {
	case "game", "social", "planner":
		return "vite-static"
	case "trip", "research", "event":
		return "astro-static"
	default:
		return "static-site"
	}
}

func ValidateProjectSlug(slug string) string {
	if !validProjectIDRe.MatchString(slug) {
		return "Slug must be 1-16 chars, lowercase letters and digits only (no hyphens)."
	}
	if reservedSlugSet[slug] {
		return "That slug is reserved."
	}
	return ""
}

func IsValidProjectStarter(v string) bool {
	return len(v) <= ProjectStarterMaxLength && projectStarterRe.MatchString(v)
}

func StarterFilePathProblem(p string) string {
	if len(p) == 0 || len(p) > ProjectStarterFilePathMaxLength {
		return fmt.Sprintf("path must be 1-%d characters", ProjectStarterFilePathMaxLength)
	}
	for _, seg := range strings.Split(p, "/") {
		if !pathSegmentRe.MatchString(seg) {
			return "path must be relative and use letters, digits, '.', '_' and '-'"
		}
		if seg == "." || seg == ".." {
			return "path must not contain '.' or '..' segments"
		}
		if strings.ToLower(seg) == ".git" {
			return "path must not reach into .git"
		}
	}
	return ""
}

func ValidateProjectStarterFiles(files []ProjectStarterFile) error {
	if len(files) > ProjectStarterFilesMaxCount {
		return fmt.Errorf("starter files must number at most %d", ProjectStarterFilesMaxCount)
	}
	seen := make(map[string]struct{}, len(files))
	var totalBytes int
	for _, f := range files {
		if prob := StarterFilePathProblem(f.Path); prob != "" {
			return fmt.Errorf("starter file %s: %s", f.Path, prob)
		}
		if _, dup := seen[f.Path]; dup {
			return fmt.Errorf("starter file %s is listed twice", f.Path)
		}
		seen[f.Path] = struct{}{}
		if f.Encoding != "" && f.Encoding != "base64" {
			return fmt.Errorf("starter file %s encoding must be base64 when given", f.Path)
		}
		if f.Encoding == "base64" {
			if !base64PatternRe.MatchString(f.Content) {
				return fmt.Errorf("starter file %s content is not base64", f.Path)
			}
			decoded, err := base64.StdEncoding.DecodeString(f.Content)
			if err != nil {
				return fmt.Errorf("starter file %s content is invalid base64", f.Path)
			}
			totalBytes += len(decoded)
		} else {
			totalBytes += len(f.Content)
		}
		if totalBytes > ProjectStarterFilesMaxBytes {
			return fmt.Errorf("starter files must total at most %d bytes", ProjectStarterFilesMaxBytes)
		}
	}
	return nil
}

func RenderReadmeTemplate(projectType, name, tagline, workspaceSlug, today string) string {
	header := fmt.Sprintf("# %s\n\n%s\n\nCreated by [@%s](%s) on %s.\n", name, tagline, workspaceSlug, workspaceSlug, today)
	switch projectType {
	case "game":
		return header + "\n## The idea\n\nTell players what they'll do, why it's fun, and what makes it yours.\n"
	case "trip":
		return header + "\n## Overview\n\nWhere you're going, who's going with you, and what you're excited about.\n"
	case "social":
		return header + "\n## What it's about\n\nDescribe the community you're gathering, what brings them together, and where it happens.\n"
	default:
		return header + "\n## What is this?\n\nThis is where **" + name + "** takes shape. Edit this file to tell visitors what you're building.\n"
	}
}

func DefaultProjectSeeds(projectName, projectSlug, projectType, recipe, today string) []ProjectStarterFile {
	playbook := fmt.Sprintf("# %s Playbook\n\n- Type: %s\n- Recipe: %s\n- Started: %s\n", projectName, projectType, recipe, today)
	notes := fmt.Sprintf("# %s Notes\n\nProject notes and scratchpad for %s.\n", projectName, projectSlug)
	return []ProjectStarterFile{
		{Path: "PLAYBOOK.md", Content: playbook},
		{Path: "NOTES.md", Content: notes},
	}
}
