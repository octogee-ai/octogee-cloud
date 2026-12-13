package servicelogger

import (
	"fmt"
	"regexp"
	"strings"
)

const redactedText = "[redacted]"

var (
	ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-_]`)

	labeledSecretPatterns = []struct {
		re   *regexp.Regexp
		repl string
	}{
		{regexp.MustCompile(`(?i)\b((?:access|refresh|id|oauth)[-_]?token\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)\b((?:api[-_]?key|client[-_]?secret)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)\b((?:password|credential)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedText},
	}

	secretPatterns = []struct {
		re   *regexp.Regexp
		repl string
	}{
		{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), redactedText},
		{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Basic\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Bearer\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)\b(Bearer\s+)[-a-z0-9._~+/=]{12,}`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)\b(Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)\b(Set-Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redactedText},
		{regexp.MustCompile(`\bsk-(?:proj-|ant-)?[A-Za-z0-9_-]{16,}`), redactedText},
		{regexp.MustCompile(`\bgh[opusr]_[A-Za-z0-9]{20,}`), redactedText},
		{regexp.MustCompile(`\bgithub_pat_\w{20,}`), redactedText},
		{regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), redactedText},
		{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`), redactedText},
		{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`), redactedText},
	}

	hexTokenCatchall   = regexp.MustCompile(`\b[0-9a-fA-F]{40,}\b`)
	mixedTokenCatchall = regexp.MustCompile(`\b[A-Za-z0-9_-]{40,}\b`)

	longCredentialPatterns = []struct {
		re   *regexp.Regexp
		repl string
	}{
		{regexp.MustCompile(`(?i)((?:token|secret|auth|sig|signature|hmac)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)((?:passw(?:or)?d|pwd|api[-_]?key)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)((?:credentials?|private[-_]?key)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)(cookie[\\"']{0,2}\s*[:=]\s*)\[[^\]\r\n]*\]?`), "${1}" + redactedText},
	}

	cookieValuePattern     = regexp.MustCompile(`(?i)(cookie[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})([^"'\\\r\n]+)`)
	longAuthHeaderPattern  = regexp.MustCompile(`(?i)\b(Authorization[\\"']{0,2}\s*[:=]\s*[\\"']{0,2}(?:[a-z]+\s+)?)[^\s"'\\,;]{20,}`)
	urlCredentialPattern   = regexp.MustCompile(`(?i)\b((?:https?|ssh|git|postgres(?:ql)?|rediss?|mysql|amqps?)://[^\s:/@]+:)[^\s@/]+@`)
	nonAlnumPattern        = regexp.MustCompile(`[^a-z0-9]`)
	credentialKeySuffixes  = []string{"authorization", "cookie", "credential", "password", "privatekey", "secret", "token"}
	safeIdentityValueRegex = regexp.MustCompile(`^[a-zA-Z0-9_.:-]+$`)
	safeMigrationIDRegex   = regexp.MustCompile(`^mig-[a-zA-Z0-9_.:-]+$`)
)

func StripVTControlCharacters(value string) string {
	return ansiEscapePattern.ReplaceAllString(value, "")
}

func isMixedAlphaNumeric(s string) bool {
	hasLetter := false
	hasDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasLetter = true
		} else if c >= '0' && c <= '9' {
			hasDigit = true
		}
		if hasLetter && hasDigit {
			return true
		}
	}
	return false
}

func redactCookieHeaderValue(value string) string {
	matches := cookieValuePattern.FindAllStringSubmatchIndex(value, -1)
	if len(matches) == 0 {
		return value
	}
	var out strings.Builder
	last := 0
	for _, m := range matches {
		prefixStart, prefixEnd := m[2], m[3]
		valStart, valEnd := m[4], m[5]
		if strings.HasPrefix(value[valStart:valEnd], redactedText) {
			continue
		}
		out.WriteString(value[last:prefixEnd])
		out.WriteString(redactedText)
		last = valEnd
		_ = prefixStart
	}
	if last == 0 {
		return value
	}
	out.WriteString(value[last:])
	return out.String()
}

func RedactSecrets(value string, keepLongTokens bool) string {
	redacted := value
	for _, p := range labeledSecretPatterns {
		redacted = p.re.ReplaceAllString(redacted, p.repl)
	}
	for _, p := range secretPatterns {
		redacted = p.re.ReplaceAllString(redacted, p.repl)
	}
	if keepLongTokens {
		for _, p := range longCredentialPatterns {
			redacted = p.re.ReplaceAllString(redacted, p.repl)
		}
		redacted = redactCookieHeaderValue(redacted)
		redacted = longAuthHeaderPattern.ReplaceAllString(redacted, "${1}"+redactedText)
		redacted = urlCredentialPattern.ReplaceAllString(redacted, "${1}"+redactedText+"@")
		return redacted
	}
	redacted = hexTokenCatchall.ReplaceAllString(redacted, redactedText)
	redacted = mixedTokenCatchall.ReplaceAllStringFunc(redacted, func(match string) string {
		if isMixedAlphaNumeric(match) {
			return redactedText
		}
		return match
	})
	return redacted
}

func isCredentialField(key string) bool {
	normalized := nonAlnumPattern.ReplaceAllString(strings.ToLower(key), "")
	for _, suffix := range credentialKeySuffixes {
		if normalized == suffix || strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return strings.HasSuffix(normalized, "apikey")
}

func RedactStructuredSecrets(value any, keepLongTokens bool) any {
	switch v := value.(type) {
	case nil:
		return nil
	case string:
		return RedactSecrets(v, keepLongTokens)
	case error:
		return map[string]any{
			"name":    "Error",
			"message": RedactSecrets(v.Error(), keepLongTokens),
		}
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = RedactStructuredSecrets(item, keepLongTokens)
		}
		return out
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = RedactSecrets(item, keepLongTokens)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			if isCredentialField(k) {
				out[k] = redactedText
			} else {
				out[k] = RedactStructuredSecrets(item, keepLongTokens)
			}
		}
		return out
	case map[string]string:
		out := make(map[string]any, len(v))
		for k, item := range v {
			if isCredentialField(k) {
				out[k] = redactedText
			} else {
				out[k] = RedactSecrets(item, keepLongTokens)
			}
		}
		return out
	default:
		if s, ok := v.(fmt.Stringer); ok {
			return RedactSecrets(s.String(), keepLongTokens)
		}
		return v
	}
}
