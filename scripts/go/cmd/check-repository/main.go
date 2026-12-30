// Command check-repository runs named repository checks on a checkout, also on one that contains this repository.
package main

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/repocheck"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	names := slices.Sorted(maps.Keys(repocheck.Checks))
	if len(args) < 2 {
		fmt.Fprintf(stderr, "usage: check-repository ROOT CHECK...\nchecks: %s\n", strings.Join(names, ", "))
		return 2
	}
	repository, err := repocheck.Open(args[0])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	failed := false
	for _, name := range args[1:] {
		check, known := repocheck.Checks[name]
		if !known {
			fmt.Fprintf(stderr, "unknown check %q; checks: %s\n", name, strings.Join(names, ", "))
			return 2
		}
		problems, err := check(repository)
		if err != nil {
			problems = append(problems, err.Error())
		}
		for _, problem := range problems {
			failed = true
			fmt.Fprintf(stderr, "%s: %s\n", name, problem)
		}
	}
	if failed {
		return 1
	}
	fmt.Fprintf(stdout, "%s: no problems in %s\n", strings.Join(args[1:], ", "), args[0])
	return 0
}
