package repocheck

import (
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const ignoreWindow = 60 * 24 * time.Hour

var issue = regexp.MustCompile(`#\d+`)

func ignoredAdvisories(r Repository) ([]string, error) {
	source, err := r.read("osv-scanner.toml")
	if err != nil {
		return nil, err
	}
	return IgnoredAdvisories(source, time.Now()), nil
}

// IgnoredAdvisories returns the scanner exceptions that name no advisory or issue, or that do not expire within 60 days.
func IgnoredAdvisories(source string, now time.Time) []string {
	var config struct {
		IgnoredVulns []struct {
			ID          string    `toml:"id"`
			IgnoreUntil time.Time `toml:"ignoreUntil"`
			Reason      string    `toml:"reason"`
		}
	}
	if _, err := toml.Decode(source, &config); err != nil {
		return []string{"osv-scanner.toml: " + err.Error()}
	}
	var problems []string
	for _, entry := range config.IgnoredVulns {
		name := strings.TrimSpace(entry.ID)
		if name == "" {
			name = "an ignored advisory"
			problems = append(problems, "osv-scanner.toml: "+name+" has no id")
		}
		if !issue.MatchString(entry.Reason) {
			problems = append(problems, "osv-scanner.toml: "+name+" has no reason that cites an issue, such as #1234")
		}
		if entry.IgnoreUntil.IsZero() {
			problems = append(problems, "osv-scanner.toml: "+name+" has no ignoreUntil date")
		} else if entry.IgnoreUntil.Format(time.DateOnly) > now.Add(ignoreWindow).Format(time.DateOnly) {
			problems = append(problems, "osv-scanner.toml: "+name+" is ignored for more than 60 days")
		}
	}
	return problems
}
