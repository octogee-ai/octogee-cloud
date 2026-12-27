package mobilegateway

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"regexp"
	"strings"
)

var (
	enrollmentIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	escapedPathRe  = regexp.MustCompile(`(?i)%2f|%5c|%2e|\\|(?:^|/)\.\.?(?:/|$)`)
)

func Digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func Route(rawURL, gatewayID string) (enrollmentID, upstreamPath string, ok bool) {
	raw := rawURL
	if strings.HasPrefix(raw, "/api/g/") {
		raw = raw[len("/api"):]
	}
	prefix := "/g/" + gatewayID + "/openclaw/mobile/"
	if !strings.HasPrefix(raw, prefix) || len(raw) > 16384 {
		return "", "", false
	}
	rest := raw[len(prefix):]
	enrollmentID, suffix := rest, ""
	if i := strings.IndexAny(rest, "/?"); i >= 0 {
		enrollmentID, suffix = rest[:i], rest[i:]
	}
	if !enrollmentIDRe.MatchString(enrollmentID) {
		return "", "", false
	}
	pathname, _, _ := strings.Cut(suffix, "?")
	if strings.HasPrefix(pathname, "//") || strings.IndexFunc(pathname, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 || escapedPathRe.MatchString(pathname) {
		return "", "", false
	}
	if suffix == "" || strings.HasPrefix(suffix, "?") {
		return enrollmentID, "/" + suffix, true
	}
	return enrollmentID, suffix, true
}

func integer(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || math.Abs(f) > 1<<53-1 {
		return 0, false
	}
	return int64(f), true
}
