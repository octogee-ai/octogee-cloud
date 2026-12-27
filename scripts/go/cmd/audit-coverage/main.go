// Command audit-coverage ranks changed TypeScript modules without direct test imports.
// Import matching is heuristic. Transitive coverage needs a separate review.
package main

import (
	"bytes"
	"cmp"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	blocks    = regexp.MustCompile(`(?s)/\*.*?\*/`)
	comments  = regexp.MustCompile(`(?m)(^|[^:])//[^\n]*`)
	imports   = regexp.MustCompile(`(?m)(?:\bfrom\s*|\bimport\s*\(\s*|^[ \t]*import\s+)['"]([^'"\n]+)['"]`)
	requires  = regexp.MustCompile(`\brequire\s*\(\s*['"]([^'"\n]+)['"]\s*\)`)
	extension = regexp.MustCompile(`\.(?:tsx?|jsx?|mjs|cjs)$`)
	spec      = regexp.MustCompile(`\.(?:spec|test)\.tsx?$`)
)

func sourceFor(ref string, sources map[string]bool) string {
	if ref == "" {
		return ""
	}
	if sources[ref] {
		return ref
	}
	stem := extension.ReplaceAllString(ref, "")
	for _, suffix := range []string{".ts", ".tsx", "/index.ts", "/index.tsx"} {
		if sources[stem+suffix] {
			return stem + suffix
		}
	}
	return ""
}

func resolve(from, ref string) string {
	if i := strings.IndexAny(ref, "?#"); i >= 0 {
		ref = ref[:i]
	}
	if strings.HasSuffix(ref, "/") {
		ref += "index"
	}
	switch {
	case strings.HasPrefix(ref, "."):
		return path.Join(path.Dir(from), ref)
	case ref == "@shared" || strings.HasPrefix(ref, "@shared/"):
		return path.Clean(ref[1:])
	case strings.HasPrefix(ref, "@/"):
		if root, _, found := strings.Cut("/"+from, "/src/"); found {
			return path.Join(strings.TrimPrefix(root, "/"), "src", ref[2:])
		}
	}
	return ""
}

type entry struct {
	file         string
	churn, lines int
}
type report struct {
	sources, tests, cold int
	hot                  []entry
}

func audit(root string, prefixes []string, changes map[string]int) (report, error) {
	var r report
	refs := map[string]bool{}
	known := map[string]bool{}
	var sources []string
	err := fs.WalkDir(os.DirFS(root), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name != "." && len(prefixes) > 0 && !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(name+"/", p) || strings.HasPrefix(p, name+"/") }) {
				return fs.SkipDir
			}
			switch d.Name() {
			case "node_modules", "dist", ".git", ".claude", "coverage", "build", ".next", "out", "tmp":
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || (path.Ext(name) != ".ts" && path.Ext(name) != ".tsx") || strings.HasSuffix(name, ".d.ts") {
			return nil
		}
		if len(prefixes) > 0 && !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(name, p) }) {
			return nil
		}
		if !spec.MatchString(name) {
			sources = append(sources, name)
			known[name] = true
			return nil
		}
		r.tests++
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return err
		}
		data = blocks.ReplaceAll(data, []byte(" "))
		data = comments.ReplaceAll(data, []byte("$1"))
		for _, pattern := range []*regexp.Regexp{imports, requires} {
			for _, match := range pattern.FindAllSubmatch(data, -1) {
				refs[resolve(name, string(match[1]))] = true
			}
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	covered := map[string]bool{}
	for ref := range refs {
		covered[sourceFor(ref, known)] = true
	}
	r.sources = len(sources)
	for _, name := range sources {
		if covered[name] {
			continue
		}
		if changes[name] == 0 {
			r.cold++
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return r, err
		}
		r.hot = append(r.hot, entry{name, changes[name], bytes.Count(data, []byte("\n")) + 1})
	}
	slices.SortStableFunc(r.hot, func(a, b entry) int { return cmp.Or(cmp.Compare(b.churn, a.churn), cmp.Compare(b.lines, a.lines)) })
	return r, nil
}

func run(args []string) error {
	flags := flag.NewFlagSet("audit-coverage", flag.ContinueOnError)
	since := flags.String("since", "120d", "Git date or duration in days")
	limit := flags.String("top", "25", "maximum changed files to show")
	var paths, options []string
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			paths = append(paths, args...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			options = append(options, arg)
			if !strings.Contains(arg, "=") && len(args) > 0 {
				options = append(options, args[0])
				args = args[1:]
			}
		} else {
			paths = append(paths, arg)
		}
	}
	if err := flags.Parse(options); err != nil {
		return err
	}
	top, err := strconv.Atoi(*limit)
	if err != nil || top < 0 {
		return fmt.Errorf("expected --top to be non-negative")
	}
	root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return err
	}
	date := regexp.MustCompile(`^([0-9]+)d$`).ReplaceAllString(*since, "${1} days ago")
	log, err := exec.Command("git", "log", "--no-relative", "--since="+date, "--name-only", "--pretty=format:", "-z").Output()
	if err != nil {
		return fmt.Errorf("reading Git history: %w", err)
	}
	changes := map[string]int{}
	for _, name := range bytes.Split(log, []byte{0}) {
		if len(name) > 0 {
			changes[string(name)]++
		}
	}
	r, err := audit(strings.TrimSpace(string(root)), paths, changes)
	if err != nil {
		return err
	}
	fmt.Printf("Coverage-risk audit — %d source files, %d test files, since=%s %s\n", r.sources, r.tests, *since, strings.Join(paths, ", "))
	fmt.Printf("%d modules have no direct test imports (%d with zero churn).\n", len(r.hot)+r.cold, r.cold)
	fmt.Println("  churn  loc   file")
	for _, row := range r.hot[:min(top, len(r.hot))] {
		fmt.Printf("  %5d  %4d  %s\n", row.churn, row.lines, row.file)
	}
	fmt.Println("Check transitive coverage before adding tests.")
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
