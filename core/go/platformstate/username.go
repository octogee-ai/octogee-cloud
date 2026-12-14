package platformstate

import (
	"regexp"
	"strings"
)

var validUsernameRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func ValidUsername(s string) bool {
	if len(s) < 2 || len(s) > 24 || !validUsernameRe.MatchString(s) || s == "town-square" || s == "off-topic" {
		return false
	}
	for _, p := range []string{"admin", "api", "channel", "claim", "error", "files", "help", "landing", "login", "mfa", "oauth", "plug", "plugins", "post", "signup", "boards", "playbooks"} {
		if strings.HasPrefix(s, p) {
			return false
		}
	}
	for _, part := range strings.Split(s, "-") {
		switch part {
		case "general", "coach", "admin", "proj", "community":
			return false
		}
	}
	return true
}
