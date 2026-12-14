package servicelogger

import (
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
)

var (
	chainLabeledSecretPatterns = []struct {
		re   *regexp.Regexp
		repl string
	}{
		{regexp.MustCompile(`(?i)\b((?:access|refresh|id|oauth)[-_]?token\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)\b((?:api[-_]?key|client[-_]?secret)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)\b((?:password|credential)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedText},
	}

	chainSecretPatterns = []struct {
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

	chainHexTokenCatchall   = regexp.MustCompile(`\b[0-9a-fA-F]{40,}\b`)
	chainMixedTokenCatchall = regexp.MustCompile(`\b[A-Za-z0-9_-]{40,}\b`)

	chainLongCredentialPatterns = []struct {
		re   *regexp.Regexp
		repl string
	}{
		{regexp.MustCompile(`(?i)((?:token|secret|auth|sig|signature|hmac)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)((?:passw(?:or)?d|pwd|api[-_]?key)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)((?:credentials?|private[-_]?key)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedText},
		{regexp.MustCompile(`(?i)(cookie[\\"']{0,2}\s*[:=]\s*)\[[^\]\r\n]*\]?`), "${1}" + redactedText},
	}

	chainCookieValuePattern    = regexp.MustCompile(`(?i)(cookie[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})([^"'\\\r\n]+)`)
	chainLongAuthHeaderPattern = regexp.MustCompile(`(?i)\b(Authorization[\\"']{0,2}\s*[:=]\s*[\\"']{0,2}(?:[a-z]+\s+)?)[^\s"'\\,;]{20,}`)
	chainURLCredentialPattern  = regexp.MustCompile(`(?i)\b((?:https?|ssh|git|postgres(?:ql)?|rediss?|mysql|amqps?)://[^\s:/@]+:)[^\s@/]+@`)
	chainNonAlnumPattern       = regexp.MustCompile(`[^a-z0-9]`)
	chainCredentialKeySuffixes = []string{"authorization", "cookie", "credential", "password", "privatekey", "secret", "token"}
)

func chainRedactCookieHeaderValue(value string) string {
	matches := chainCookieValuePattern.FindAllStringSubmatchIndex(value, -1)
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

func redactWithFullRegexChain(value string, keepLongTokens bool) string {
	redacted := value
	for _, p := range chainLabeledSecretPatterns {
		redacted = p.re.ReplaceAllString(redacted, p.repl)
	}
	for _, p := range chainSecretPatterns {
		redacted = p.re.ReplaceAllString(redacted, p.repl)
	}
	if keepLongTokens {
		for _, p := range chainLongCredentialPatterns {
			redacted = p.re.ReplaceAllString(redacted, p.repl)
		}
		redacted = chainRedactCookieHeaderValue(redacted)
		redacted = chainLongAuthHeaderPattern.ReplaceAllString(redacted, "${1}"+redactedText)
		redacted = chainURLCredentialPattern.ReplaceAllString(redacted, "${1}"+redactedText+"@")
		return redacted
	}
	redacted = chainHexTokenCatchall.ReplaceAllString(redacted, redactedText)
	redacted = chainMixedTokenCatchall.ReplaceAllStringFunc(redacted, func(match string) string {
		if chainIsMixedAlphaNumeric(match) {
			return redactedText
		}
		return match
	})
	return redacted
}

func isCredentialFieldByRegex(key string) bool {
	normalized := chainNonAlnumPattern.ReplaceAllString(strings.ToLower(key), "")
	for _, suffix := range chainCredentialKeySuffixes {
		if normalized == suffix || strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return strings.HasSuffix(normalized, "apikey")
}

func chainIsMixedAlphaNumeric(s string) bool {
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

var redactionCorpus = []string{
	"",
	"plain text with nothing secret in it, version 2.4.1 shipped on Tuesday",
	"GET /api/g/gw-alpha/workspace/files/notes/today.md 200 3ms",
	"access_token=abc123def456 refresh-token: xyz OAuthToken = q idtoken=1",
	"API_KEY=abc client-secret: shh apikey=z clientsecret=y",
	"Password=hunter2 credential: c0ffee, password = spaced",
	"-----BEGIN RSA PRIVATE KEY-----\nMIIEow\n-----END RSA PRIVATE KEY----- tail",
	"-----BEGIN PRIVATE KEY----- unterminated",
	"Authorization: Basic dXNlcjpwYXNzd29yZA== Authorization=Bearer abcdefgh.ijk",
	"bearer abcdefghijklmnop BEARER   short1 Bearer\tabcdefghijklmnopq",
	"Cookie: session=abc; theme=dark\nnext line",
	"set-cookie=id=1; Path=/\r\nX: y",
	"sk-abcdefghijklmnop1234 sk-proj-ABCDEFGHIJKLMNOP sk-ant-abcdefghijklmnop_-",
	"github_pat_11ABCDEFG0123456789_abcdefghijklmnop",
	"AKIAABCDEFGHIJKLMNOP ASIA0123456789ABCDEF AKIAABCDEFGHIJKLMNOPQ",
	"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c",
	"https://user:pass@example.com/x postgresql://app:pw@db:5432/x REDISS://a:b@h ssh://u:p@h/x",
	"commit 0123456789abcdef0123456789abcdef01234567 and ABCDEFabcdef0123456789ABCDEFabcdef01234567",
	"mig-placement-9c0d0bb72a5b3330e28eb4c448c0e0d8-attempt-1",
	"run aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa without digits",
	"-0123456789abcdef0123456789abcdef0123456789- _0123456789abcdef0123456789abcdef0123456789_",
	"x-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1-y a1-----------------------------------------b",
	"\u017Fecret=value \u212Aey=value pa\u017F\u017Fword=value acce\u017F\u017F_to\u212Aen=value Authori\u017Fation: Ba\u017Fic dXNlcjpwYXNz",
	"\u212Aey=v café token=ünïcödé api_key=\xff\xfe invalid utf8 \xff",
	"token=[redacted] password=[redacted] Bearer [redacted] cookie: [redacted]",
	"https://example.com/path@notcreds http://user@host ftp://u:p@h",
	`{"signature":"abcdefghijklmnopqrstuvwxyz","hmac": "0123456789abcdefghijkl","pwd":'abcdefghijklmnopqrstuv'}`,
	`passwd=abcdefghijklmnopqrstuvwxyz private_key: "abcdefghijklmnopqrstuvwxyz" credentials=abcdefghijklmnopqrstuvwxyz`,
	`auth=abcdefghijklmnopqrstuvwxyz sig=abcdefghijklmnopqrstuvwxyz Authorization: token abcdefghijklmnopqrstuvwxyz`,
	`cookie=[a=b; c=d] Cookie: "session=abc; x=y" cookie=\"quoted\" Cookie = value-without-quotes`,
	`Authorization=abcdefghijklmnopqrstuvwxyz0123 authorization: Digest abcdefghijklmnopqrstuvwxyz`,
	strings.Repeat("abc123", 20) + " " + strings.Repeat("-", 50) + strings.Repeat("a1", 30),
	"id_token=x", "id_token: x", "Authorization=Basic abcdefgh", "Authorization=Bearer abcdefgh", "Set-Cookie=a", "api-key:x", "client_secret=x", "credential=x", "Authorization: Basic abcdefgh", "Authorization: Bearer abcdefgh",
	"bearer abcdefghijkl", "Cookie: a", "Set-Cookie: a", "sk-abcdefghijklmnop", "sk-proj-abcdefghijklmnop", "sk-ant-abcdefghijklmnop",
	"gho_abcdefghijklmnopqrst", "ghp_abcdefghijklmnopqrst", "ghu_abcdefghijklmnopqrst", "ghs_abcdefghijklmnopqrst", "ghr_abcdefghijklmnopqrst",
	"github_pat_abcdefghijklmnopqrst", "AKIAABCDEFGHIJKLMNOP", "ASIAABCDEFGHIJKLMNOP",
	"xoxa-abcdefghij", "xoxb-abcdefghij", "xoxp-abcdefghij", "xoxr-abcdefghij", "xoxs-abcdefghij",
	"eyJabcdefgh.abcdefgh.abcdefgh", "http://u:p@h", "git://u:p@h", "mysql://u:p@h", "amqps://u:p@h", "redis://u:p@h",
	"-----BEGIN PRIVATE KEY-----\n-----END PRIVATE KEY-----",
	"\u212Aey=x", "\u017Fecret=x", "pa\u017F\u017Fword=x", "to\u212Aen=x", "Authori\u017Fation: Ba\u017Fic abcdefgh", "Bearer \u017Fabcdefghijkl", "Coo\u212Aie: a",
	"\u017Fig=abcdefghijklmnopqrstuvwxyz", "hmac=abcdefghijklmnopqrstuvwxyz", "pwd=abcdefghijklmnopqrstuvwxyz", "api_\u212Aey=abcdefghijklmnopqrstuvwxyz", "private-key=abcdefghijklmnopqrstuvwxyz", "Authori\u017Fation=abcdefghijklmnopqrstuvwxyz",
	"0123456789abcdef0123456789abcdef01234567", "abcdefghij0123456789abcdefghij0123456789",
	"passwd=abcdefghijklmnopqrstuvwxyz", `"apiKey":"abcdefghijklmnopqrstuvwxyz"`, `"PWD":"abcdefghijklmnopqrstuvwxyz"`, `"PASSWD":"abcdefghijklmnopqrstuvwxyz"`,
	"PRIVATE_KEY=abcdefghijklmnopqrstuvwxyz", `CREDENTIALS="abcdefghijklmnopqrstuvwxyz"`, `{"cookie":["a=b","c=d"]}`, `{"COOKIE":"session=abc"}`, `"Cookie": [x]`, `{"COOKIE":["ab"]}`, `"cookie"=[ab]`, `"cookie"=[a"b]`, "cookie=abc", `"cookie"="session"`,
	`"TOKEN":"abcdefghijklmnopqrstuvwxyz"`, `"Authorization":"Token abcdefghijklmnopqrstuvwxyz"`,
}

func TestRedactSecretsMatchesFullRegexChain(t *testing.T) {
	for _, keep := range []bool{false, true} {
		for _, in := range redactionCorpus {
			if got, want := RedactSecrets(in, keep), redactWithFullRegexChain(in, keep); got != want {
				t.Errorf("keep=%v RedactSecrets(%q)\n got %q\nwant %q", keep, in, got, want)
			}
		}
	}
}

var redactionFragments = []string{
	" ", "\n", "\r\n", "\t", "=", ":", ": ", ",", ";", "&", "}", "@", "/", "//", "://", ".", "-", "_", "+", "[", "]", "\"", "'", "\\",
	"token", "Token", "access", "refresh", "id", "oauth", "api", "key", "KEY", "client", "secret", "password", "credential",
	"Authorization", "authorization", "Basic", "Bearer", "bearer", "Cookie", "Set-Cookie", "cookie",
	"auth", "sig", "signature", "hmac", "passwd", "pwd", "private", "credentials",
	"-----BEGIN ", "RSA ", "PRIVATE KEY-----", "-----END ", "sk-", "proj-", "ant-", "gh", "p_", "o_", "github_pat_",
	"AKIA", "ASIA", "xox", "b-", "eyJ", "https", "postgres", "ql", "user", "pass",
	"0123456789abcdef", "ABCDEF", "abcdefghij", "ABCDEFGHIJ", "0123456789", "zzzzzzzzzzzzzzzzzzzz",
	"\u017F", "\u212A", "é", "\xff", "[redacted]",
}

func randomRedactionInput(r *rand.Rand) string {
	var b strings.Builder
	for n := r.IntN(24); n >= 0; n-- {
		b.WriteString(redactionFragments[r.IntN(len(redactionFragments))])
	}
	return b.String()
}

func TestRedactSecretsMatchesFullRegexChainOnGeneratedInputs(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 4000; i++ {
		in := randomRedactionInput(r)
		keep := i%2 == 0
		if got, want := RedactSecrets(in, keep), redactWithFullRegexChain(in, keep); got != want {
			t.Fatalf("keep=%v RedactSecrets(%q)\n got %q\nwant %q", keep, in, got, want)
		}
	}
}

func FuzzRedactSecretsMatchesFullRegexChain(f *testing.F) {
	for _, in := range redactionCorpus {
		f.Add(in, false)
		f.Add(in, true)
	}
	f.Fuzz(func(t *testing.T, in string, keep bool) {
		if got, want := RedactSecrets(in, keep), redactWithFullRegexChain(in, keep); got != want {
			t.Fatalf("RedactSecrets(%q)\n got %q\nwant %q", in, got, want)
		}
	})
}

func TestIsCredentialFieldMatchesRegexNormalization(t *testing.T) {
	keys := []string{"token", "accessToken", "API_KEY", "x-api-key", "Authorization", "set_cookie", "privateKey", "PRIVATE-KEY", "secretName", "clientSecret",
		"api\u212Aey", "API\u212AEY", "password\u0130", "\u0130token", "tok\xffen", "credentials", "name", "", "ünïcödé_secret", strings.Repeat("x", 100) + "Token"}
	for _, key := range keys {
		if got, want := isCredentialField(key), isCredentialFieldByRegex(key); got != want {
			t.Errorf("isCredentialField(%q) = %v, want %v", key, got, want)
		}
	}
}
