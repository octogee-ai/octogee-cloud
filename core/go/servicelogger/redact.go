package servicelogger

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const redactedText = "[redacted]"

type secretPattern struct {
	re       *regexp.Regexp
	repl     string
	literals [][]string
	fold     bool
}

var (
	ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-_]`)

	labeledSecretPatterns = []secretPattern{
		{regexp.MustCompile(`(?i)\b((?:access|refresh|id|oauth)[-_]?token\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedText, [][]string{{"token"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)\b((?:api[-_]?key|client[-_]?secret)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedText, [][]string{{"key", "secret"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)\b((?:password|credential)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedText, [][]string{{"password", "credential"}, {":", "="}}, true},
	}

	secretPatterns = []secretPattern{
		{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), redactedText, [][]string{{"-----BEGIN "}, {"-----END "}}, false},
		{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Basic\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redactedText, [][]string{{"authorization"}, {"basic"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Bearer\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redactedText, [][]string{{"authorization"}, {"bearer"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)\b(Bearer\s+)[-a-z0-9._~+/=]{12,}`), "${1}" + redactedText, [][]string{{"bearer"}}, true},
		{regexp.MustCompile(`(?i)\b(Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redactedText, [][]string{{"cookie"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)\b(Set-Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redactedText, [][]string{{"set-cookie"}, {":", "="}}, true},
		{regexp.MustCompile(`\bsk-(?:proj-|ant-)?[A-Za-z0-9_-]{16,}`), redactedText, [][]string{{"sk-"}}, false},
		{regexp.MustCompile(`\bgh[opusr]_[A-Za-z0-9]{20,}`), redactedText, [][]string{{"gho_", "ghp_", "ghu_", "ghs_", "ghr_"}}, false},
		{regexp.MustCompile(`\bgithub_pat_\w{20,}`), redactedText, [][]string{{"github_pat_"}}, false},
		{regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), redactedText, [][]string{{"AKIA", "ASIA"}}, false},
		{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`), redactedText, [][]string{{"xoxb-", "xoxa-", "xoxp-", "xoxr-", "xoxs-"}}, false},
		{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`), redactedText, [][]string{{"eyJ"}, {"."}}, false},
	}

	hexTokenCatchall   = regexp.MustCompile(`\b[0-9a-fA-F]{40,}\b`)
	mixedTokenCatchall = regexp.MustCompile(`\b[A-Za-z0-9_-]{40,}\b`)

	longCredentialPatterns = []secretPattern{
		{regexp.MustCompile(`(?i)((?:token|secret|auth|sig|signature|hmac)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedText, [][]string{{"token", "secret", "auth", "sig", "hmac"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)((?:passw(?:or)?d|pwd|api[-_]?key)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedText, [][]string{{"passw", "pwd", "key"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)((?:credentials?|private[-_]?key)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedText, [][]string{{"credential", "private"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)(cookie[\\"']{0,2}\s*[:=]\s*)\[[^\]\r\n]*\]?`), "${1}" + redactedText, [][]string{{"cookie"}, {":", "="}}, true},
	}

	cookieValuePattern    = secretPattern{regexp.MustCompile(`(?i)(cookie[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})([^"'\\\r\n]+)`), "", [][]string{{"cookie"}, {":", "="}}, true}
	longAuthHeaderPattern = secretPattern{regexp.MustCompile(`(?i)\b(Authorization[\\"']{0,2}\s*[:=]\s*[\\"']{0,2}(?:[a-z]+\s+)?)[^\s"'\\,;]{20,}`), "${1}" + redactedText, [][]string{{"authorization"}, {":", "="}}, true}
	urlCredentialPattern  = secretPattern{regexp.MustCompile(`(?i)\b((?:https?|ssh|git|postgres(?:ql)?|rediss?|mysql|amqps?)://[^\s:/@]+:)[^\s@/]+@`), "${1}" + redactedText + "@", [][]string{{"://"}, {"@"}}, false}
	credentialKeySuffixes = [][]byte{[]byte("authorization"), []byte("cookie"), []byte("credential"), []byte("password"), []byte("privatekey"), []byte("secret"), []byte("token"), []byte("apikey")}
	foldToASCII           = asciiFoldRunes()
)

const longTokenMinLen = 40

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
	matches := cookieValuePattern.re.FindAllStringSubmatchIndex(value, -1)
	if len(matches) == 0 {
		return value
	}
	var out strings.Builder
	last := 0
	for _, m := range matches {
		prefixEnd := m[3]
		valStart, valEnd := m[4], m[5]
		if strings.HasPrefix(value[valStart:valEnd], redactedText) {
			continue
		}
		out.WriteString(value[last:prefixEnd])
		out.WriteString(redactedText)
		last = valEnd
	}
	if last == 0 {
		return value
	}
	out.WriteString(value[last:])
	return out.String()
}

func RedactSecrets(value string, keepLongTokens bool) string {
	folded := foldASCII(value)
	redacted := value
	for _, p := range labeledSecretPatterns {
		redacted = p.apply(redacted, value, folded)
	}
	for _, p := range secretPatterns {
		redacted = p.apply(redacted, value, folded)
	}
	if keepLongTokens {
		for _, p := range longCredentialPatterns {
			redacted = p.apply(redacted, value, folded)
		}
		if cookieValuePattern.present(value, folded) {
			redacted = redactCookieHeaderValue(redacted)
		}
		redacted = longAuthHeaderPattern.apply(redacted, value, folded)
		redacted = urlCredentialPattern.apply(redacted, value, folded)
		return redacted
	}
	redacted = replaceInLongRuns(redacted, func(run string) string { return hexTokenCatchall.ReplaceAllString(run, redactedText) })
	redacted = replaceInLongRuns(redacted, func(run string) string {
		return mixedTokenCatchall.ReplaceAllStringFunc(run, func(match string) string {
			if isMixedAlphaNumeric(match) {
				return redactedText
			}
			return match
		})
	})
	return redacted
}

func (p secretPattern) apply(current, original, folded string) string {
	if !p.present(original, folded) {
		return current
	}
	return p.re.ReplaceAllString(current, p.repl)
}

func (p secretPattern) present(original, folded string) bool {
	haystack := original
	if p.fold {
		haystack = folded
	}
	for _, group := range p.literals {
		if !containsAny(haystack, group) {
			return false
		}
	}
	return true
}

func containsAny(s string, literals []string) bool {
	for _, literal := range literals {
		if strings.Contains(s, literal) {
			return true
		}
	}
	return false
}

func asciiFoldRunes() map[rune]byte {
	out := map[rune]byte{}
	for c := rune('a'); c <= 'z'; c++ {
		for r := unicode.SimpleFold(c); r != c; r = unicode.SimpleFold(r) {
			if r >= utf8.RuneSelf {
				out[r] = byte(c)
			}
		}
	}
	return out
}

func foldASCII(s string) string {
	var out []byte
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 'A' && c <= 'Z' {
				if out == nil {
					out = append(make([]byte, 0, len(s)), s[:i]...)
				}
				c += 'a' - 'A'
			}
			if out != nil {
				out = append(out, c)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if lower, ok := foldToASCII[r]; ok {
			if out == nil {
				out = append(make([]byte, 0, len(s)), s[:i]...)
			}
			out = append(out, lower)
		} else if out != nil {
			out = append(out, s[i:i+size]...)
		}
		i += size
	}
	if out == nil {
		return s
	}
	return string(out)
}

func isTokenByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func replaceInLongRuns(s string, replace func(string) string) string {
	var out strings.Builder
	last := 0
	for i := 0; i < len(s); {
		if !isTokenByte(s[i]) {
			i++
			continue
		}
		start := i
		for i < len(s) && isTokenByte(s[i]) {
			i++
		}
		if i-start < longTokenMinLen {
			continue
		}
		run := s[start:i]
		if replaced := replace(run); replaced != run {
			out.WriteString(s[last:start])
			out.WriteString(replaced)
			last = i
		}
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

func isCredentialField(key string) bool {
	var scratch [64]byte
	normalized := scratch[:0]
	for _, r := range key {
		if r >= utf8.RuneSelf {
			r = unicode.ToLower(r)
		} else if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			normalized = append(normalized, byte(r))
		}
	}
	for _, suffix := range credentialKeySuffixes {
		if bytes.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return false
}

func isSafeIdentity(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !isTokenByte(c) && c != '.' && c != ':' {
			return false
		}
	}
	return true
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
