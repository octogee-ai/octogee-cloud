package repocheck

import (
	"regexp"
	"strings"
	"time"
)

const ignoreWindow = 60 * 24 * time.Hour

var (
	table      = regexp.MustCompile(`(?m)^\s*\[\[\s*IgnoredVulns\s*\]\]`)
	named      = regexp.MustCompile(`(?m)^[^#\n]*IgnoredVulns`)
	advisory   = regexp.MustCompile(`(?m)^\s*id\s*=\s*"[^"\s]+"\s*(?:#.*)?$`)
	expiry     = regexp.MustCompile(`(?m)^\s*ignoreUntil\s*=\s*(\d{4}-\d{2}-\d{2})\s*(?:#.*)?$`)
	issueCited = regexp.MustCompile(`(?m)^\s*reason\s*=\s*"[^"\n]*#\d+[^"\n]*"\s*(?:#.*)?$`)
	nextTable  = regexp.MustCompile(`(?m)^\s*\[`)
)

func ignoredAdvisories(r Repository) ([]string, error) {
	source, err := r.read("osv-scanner.toml")
	if err != nil {
		return nil, err
	}
	return IgnoredAdvisories(source, time.Now()), nil
}

// IgnoredAdvisories returns the scanner exceptions that name no advisory or issue, or that do not expire within 60 days.
func IgnoredAdvisories(config string, now time.Time) []string {
	var problems []string
	entries := table.Split(config, -1)[1:]
	if len(named.FindAllString(config, -1)) != len(entries) {
		problems = append(problems, "osv-scanner.toml: write each ignored advisory as its own [[IgnoredVulns]] table")
	}
	for _, entry := range entries {
		entry = nextTable.Split(entry, 2)[0]
		name := strings.TrimSpace(advisory.FindString(entry))
		if name == "" {
			name = "an ignored advisory"
			problems = append(problems, "osv-scanner.toml: "+name+" has no id")
		}
		if !issueCited.MatchString(entry) {
			problems = append(problems, "osv-scanner.toml: "+name+" has no reason that cites an issue, such as #1234")
		}
		var until time.Time
		if date := expiry.FindStringSubmatch(entry); date != nil {
			until, _ = time.Parse(time.DateOnly, date[1])
		}
		if until.IsZero() {
			problems = append(problems, "osv-scanner.toml: "+name+" has no valid ignoreUntil date")
		} else if until.After(now.Add(ignoreWindow)) {
			problems = append(problems, "osv-scanner.toml: "+name+" is ignored for more than 60 days")
		}
	}
	return problems
}
