package repocheck

import (
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const ignoreWindow = 60 * 24 * time.Hour

var issue = regexp.MustCompile(`#\d+`)

// plainDate holds a TOML date without a time, and stays empty for any other value.
type plainDate string

func (d *plainDate) UnmarshalTOML(value any) error {
	if date, ok := value.(time.Time); ok && date.Location().String() == "date-local" {
		*d = plainDate(date.Format(time.DateOnly))
	}
	return nil
}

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
			IgnoreUntil plainDate `toml:"ignoreUntil"`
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
		if entry.IgnoreUntil == "" {
			problems = append(problems, "osv-scanner.toml: "+name+" has no ignoreUntil date, such as 2026-01-31")
		} else if string(entry.IgnoreUntil) > now.Add(ignoreWindow).Format(time.DateOnly) {
			problems = append(problems, "osv-scanner.toml: "+name+" is ignored for more than 60 days")
		}
	}
	return problems
}
