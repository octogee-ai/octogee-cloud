package placeholderemail

import (
	"os"
	"strings"
)

const DefaultDomain = "users.invalid"

func Domain() string {
	if v := strings.TrimSpace(os.Getenv("OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("PLACEHOLDER_EMAIL_DOMAIN")); v != "" {
		return v
	}
	return DefaultDomain
}

func PlaceholderEmail(localPart string) string {
	return localPart + "@" + Domain()
}

func IsPlaceholderEmail(email string) bool {
	return strings.HasSuffix(email, "@"+Domain())
}
