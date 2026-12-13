package hosts

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

const DefaultPlaceholderEmailDomain = "users.invalid"

var domainNameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)

func PlaceholderEmailDomain(envOverride ...func(string) string) (string, error) {
	getenv := os.Getenv
	if len(envOverride) > 0 && envOverride[0] != nil {
		getenv = envOverride[0]
	}
	raw := strings.TrimSpace(getenv("OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN"))
	if raw == "" {
		raw = strings.TrimSpace(getenv("PLACEHOLDER_EMAIL_DOMAIN"))
	}
	if raw == "" {
		return DefaultPlaceholderEmailDomain, nil
	}
	if !domainNameRe.MatchString(raw) {
		return "", fmt.Errorf("not a placeholder email domain: %q", raw)
	}
	return raw, nil
}

func PlaceholderEmail(localPart string, envOverride ...func(string) string) (string, error) {
	domain, err := PlaceholderEmailDomain(envOverride...)
	if err != nil {
		return "", err
	}
	return localPart + "@" + domain, nil
}

func IsPlaceholderEmail(email string, envOverride ...func(string) string) bool {
	domain, err := PlaceholderEmailDomain(envOverride...)
	if err != nil {
		return false
	}
	return strings.HasSuffix(email, "@"+domain)
}
