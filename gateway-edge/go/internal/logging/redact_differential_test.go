package logging

import (
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
)

var regexChain = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?i)\b((?:access|refresh|id|oauth)[-_]?token\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redacted},
	{regexp.MustCompile(`(?i)\b((?:api[-_]?key|client[-_]?secret)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redacted},
	{regexp.MustCompile(`(?i)\b((?:password|credential)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redacted},
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), redacted},
	{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Basic\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redacted},
	{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Bearer\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redacted},
	{regexp.MustCompile(`(?i)\b(Bearer\s+)[-a-z0-9._~+/=]{12,}`), "${1}" + redacted},
	{regexp.MustCompile(`(?i)\b(Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redacted},
	{regexp.MustCompile(`(?i)\b(Set-Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redacted},
	{regexp.MustCompile(`\bsk-(?:proj-|ant-)?[A-Za-z0-9_-]{16,}`), redacted},
	{regexp.MustCompile(`\bgh[opusr]_[A-Za-z0-9]{20,}`), redacted},
	{regexp.MustCompile(`\bgithub_pat_\w{20,}`), redacted},
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), redacted},
	{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`), redacted},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`), redacted},
	{regexp.MustCompile(`(?i)\b((?:https?|ssh|git|postgres(?:ql)?|rediss?|mysql|amqps?)://[^\s:/@]+:)[^\s@/]+@`), "${1}" + redacted + "@"},
}

var (
	regexChainLongHex   = regexp.MustCompile(`\b[0-9a-fA-F]{40,}\b`)
	regexChainLongToken = regexp.MustCompile(`\b[A-Za-z0-9_-]{40,}\b`)
)

func redactWithFullRegexChain(value string, opts RedactOptions) string {
	s := value
	for _, p := range regexChain {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	if !opts.KeepLongTokens {
		s = regexChainLongHex.ReplaceAllString(s, redacted)
		s = regexChainLongToken.ReplaceAllStringFunc(s, func(tok string) string {
			hasAlpha := strings.ContainsAny(tok, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
			hasDigit := strings.ContainsAny(tok, "0123456789")
			if hasAlpha && hasDigit {
				return redacted
			}
			return tok
		})
	}
	return s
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
	"ghp_ABCDEFGHIJKLMNOPQRSTUVWX gho_abcdefghijklmnopqrst12 ghx_abcdefghijklmnopqrstu",
	"github_pat_11ABCDEFG0123456789_abcdefghijklmnop",
	"AKIAABCDEFGHIJKLMNOP ASIA0123456789ABCDEF AKIAABCDEFGHIJKLMNOPQ",
	"xoxb-1234567890-abcdef xoxp-123 xoxz-1234567890abc",
	"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c",
	"https://user:pass@example.com/x postgresql://app:pw@db:5432/x REDISS://a:b@h ssh://u:p@h/x",
	"commit 0123456789abcdef0123456789abcdef01234567 and ABCDEFabcdef0123456789ABCDEFabcdef01234567",
	"mig-placement-9c0d0bb72a5b3330e28eb4c448c0e0d8-attempt-1",
	"run aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa without digits",
	"-0123456789abcdef0123456789abcdef0123456789- _0123456789abcdef0123456789abcdef0123456789_",
	"x-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1-y a1-----------------------------------------b",
	"ſecret=value \u212Aey=value pa\u017F\u017Fword=value acce\u017F\u017F_to\u212Aen=value Authori\u017Fation: Ba\u017Fic dXNlcjpwYXNz",
	"\u212Aey=v café token=ünïcödé api_key=\xff\xfe invalid utf8 \xff",
	"token=[redacted] password=[redacted] Bearer [redacted]",
	"Cookie=x Set-Cookie: y sk-short ghp_short eyJshort.x.y",
	"https://example.com/path@notcreds http://user@host ftp://u:p@h",
	strings.Repeat("abc123", 20) + " " + strings.Repeat("-", 50) + strings.Repeat("a1", 30),
	"id_token=x", "id_token: x", "Authorization=Basic abcdefgh", "Authorization=Bearer abcdefgh", "Set-Cookie=a", "api-key:x", "client_secret=x", "credential=x", "Authorization: Basic abcdefgh", "Authorization: Bearer abcdefgh",
	"bearer abcdefghijkl", "Cookie: a", "Set-Cookie: a", "sk-abcdefghijklmnop", "sk-proj-abcdefghijklmnop", "sk-ant-abcdefghijklmnop",
	"gho_abcdefghijklmnopqrst", "ghp_abcdefghijklmnopqrst", "ghu_abcdefghijklmnopqrst", "ghs_abcdefghijklmnopqrst", "ghr_abcdefghijklmnopqrst",
	"github_pat_abcdefghijklmnopqrst", "AKIAABCDEFGHIJKLMNOP", "ASIAABCDEFGHIJKLMNOP",
	"xoxa-abcdefghij", "xoxb-abcdefghij", "xoxp-abcdefghij", "xoxr-abcdefghij", "xoxs-abcdefghij",
	"eyJabcdefgh.abcdefgh.abcdefgh", "http://u:p@h", "git://u:p@h", "mysql://u:p@h", "amqps://u:p@h", "redis://u:p@h",
	"-----BEGIN PRIVATE KEY-----\n-----END PRIVATE KEY-----",
	"Key=x", "ſecret=x", "paſſword=x", "toKen=x", "Authoriſation: Baſic abcdefgh", "Bearer ſabcdefghijkl", "CooKie: a",
	"0123456789abcdef0123456789abcdef01234567", "abcdefghij0123456789abcdefghij0123456789",
}

func TestRedactSecretsMatchesFullRegexChain(t *testing.T) {
	for _, keep := range []bool{false, true} {
		opts := RedactOptions{KeepLongTokens: keep}
		for _, in := range redactionCorpus {
			if got, want := RedactSecrets(in, opts), redactWithFullRegexChain(in, opts); got != want {
				t.Errorf("keep=%v RedactSecrets(%q)\n got %q\nwant %q", keep, in, got, want)
			}
		}
	}
}

var redactionFragments = []string{
	" ", "\n", "\r\n", "\t", "=", ":", ": ", ",", ";", "&", "}", "@", "/", "//", "://", ".", "-", "_", "+", "[", "]", "\"", "'",
	"token", "Token", "access", "refresh", "id", "oauth", "api", "key", "KEY", "client", "secret", "password", "credential",
	"Authorization", "authorization", "Basic", "Bearer", "bearer", "Cookie", "Set-Cookie", "cookie",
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
		opts := RedactOptions{KeepLongTokens: i%2 == 0}
		if got, want := RedactSecrets(in, opts), redactWithFullRegexChain(in, opts); got != want {
			t.Fatalf("keep=%v RedactSecrets(%q)\n got %q\nwant %q", opts.KeepLongTokens, in, got, want)
		}
	}
}

func FuzzRedactSecretsMatchesFullRegexChain(f *testing.F) {
	for _, in := range redactionCorpus {
		f.Add(in, false)
		f.Add(in, true)
	}
	f.Fuzz(func(t *testing.T, in string, keep bool) {
		opts := RedactOptions{KeepLongTokens: keep}
		if got, want := RedactSecrets(in, opts), redactWithFullRegexChain(in, opts); got != want {
			t.Fatalf("RedactSecrets(%q)\n got %q\nwant %q", in, got, want)
		}
	})
}

func TestIdentityAndPathHelpersMatchTheirRegexes(t *testing.T) {
	safeIdent := regexp.MustCompile(`^[a-zA-Z0-9_.:-]+$`)
	migIdent := regexp.MustCompile(`^mig-[a-zA-Z0-9_.:-]+$`)
	launchPath := regexp.MustCompile(`((?:/api)?/g/[^/]+/openclaw/launch/)[^/?#]+`)
	previewPath := regexp.MustCompile(`(/p/)[0-9a-f]{32}(?:/|$)`)
	values := []string{"", "gw-alpha", "a.b:c_d-e", "mig-", "mig-x", "mig-x y", "with space", "é", "a\n", "x/y",
		"/api/g/gw1/openclaw/launch/ticket", "/g/gw1/openclaw/launch/t?x=1", "/p/0123456789abcdef0123456789abcdef", "/p/0123456789abcdef0123456789abcdef/app",
		"/x/p/0123456789abcdef0123456789abcdefg", "/api/g/gw1/openclaw/launch/", "/health"}
	for _, v := range values {
		if got, want := isSafeIdent(v), safeIdent.MatchString(v); got != want {
			t.Errorf("isSafeIdent(%q) = %v, want %v", v, got, want)
		}
		if got, want := strings.HasPrefix(v, "mig-") && isSafeIdent(v[len("mig-"):]), migIdent.MatchString(v); got != want {
			t.Errorf("migration identity check(%q) = %v, want %v", v, got, want)
		}
		want := previewPath.ReplaceAllStringFunc(launchPath.ReplaceAllString(v, "${1}<redacted>"), func(m string) string {
			if strings.HasSuffix(m, "/") {
				return "/p/<redacted>/"
			}
			return "/p/<redacted>"
		})
		if got := RedactRequestPath(v); got != want {
			t.Errorf("RedactRequestPath(%q) = %q, want %q", v, got, want)
		}
	}
}
