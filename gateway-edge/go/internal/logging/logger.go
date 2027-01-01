package logging

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type Level int

const (
	LevelDebug Level = 10
	LevelInfo  Level = 20
	LevelWarn  Level = 30
	LevelError Level = 40
	LevelFatal Level = 50
)

type ctxKey struct{}

type Fields map[string]any

type Logger struct {
	service   string
	level     Level
	fields    Fields
	stdout    io.Writer
	stderr    io.Writer
	mu        *sync.Mutex
	now       func() time.Time
	redact    RedactOptions
	gatewayID string
}

type RedactOptions struct {
	KeepLongTokens bool
}

type secretPattern struct {
	re       *regexp.Regexp
	repl     string
	literals [][]string
	fold     bool
}

var (
	vtSeqRe        = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	secretPatterns = []secretPattern{
		{regexp.MustCompile(`(?i)\b((?:access|refresh|id|oauth)[-_]?token\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redacted, [][]string{{"token"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)\b((?:api[-_]?key|client[-_]?secret)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redacted, [][]string{{"key", "secret"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)\b((?:password|credential)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redacted, [][]string{{"password", "credential"}, {":", "="}}, true},
		{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), redacted, [][]string{{"-----BEGIN "}, {"-----END "}}, false},
		{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Basic\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redacted, [][]string{{"authorization"}, {"basic"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Bearer\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redacted, [][]string{{"authorization"}, {"bearer"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)\b(Bearer\s+)[-a-z0-9._~+/=]{12,}`), "${1}" + redacted, [][]string{{"bearer"}}, true},
		{regexp.MustCompile(`(?i)\b(Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redacted, [][]string{{"cookie"}, {":", "="}}, true},
		{regexp.MustCompile(`(?i)\b(Set-Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redacted, [][]string{{"set-cookie"}, {":", "="}}, true},
		{regexp.MustCompile(`\bsk-(?:proj-|ant-)?[A-Za-z0-9_-]{16,}`), redacted, [][]string{{"sk-"}}, false},
		{regexp.MustCompile(`\bgh[opusr]_[A-Za-z0-9]{20,}`), redacted, [][]string{{"gho_", "ghp_", "ghu_", "ghs_", "ghr_"}}, false},
		{regexp.MustCompile(`\bgithub_pat_\w{20,}`), redacted, [][]string{{"github_pat_"}}, false},
		{regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), redacted, [][]string{{"AKIA", "ASIA"}}, false},
		{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`), redacted, [][]string{{"xoxb-", "xoxa-", "xoxp-", "xoxr-", "xoxs-"}}, false},
		{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`), redacted, [][]string{{"eyJ"}, {"."}}, false},
		{regexp.MustCompile(`(?i)\b((?:https?|ssh|git|postgres(?:ql)?|rediss?|mysql|amqps?)://[^\s:/@]+:)[^\s@/]+@`), "${1}" + redacted + "@", [][]string{{"://"}, {"@"}}, false},
	}
	longHexRe     = regexp.MustCompile(`\b[0-9a-fA-F]{40,}\b`)
	longTokenRe   = regexp.MustCompile(`\b[A-Za-z0-9_-]{40,}\b`)
	launchPathRe  = regexp.MustCompile(`((?:/api)?/g/[^/]+/openclaw/launch/)[^/?#]+`)
	previewPathRe = regexp.MustCompile(`(/p/)[0-9a-f]{32}(?:/|$)`)
	foldToASCII   = asciiFoldRunes()
)

const longTokenMinLen = 40

const redacted = "[redacted]"

var reservedLogKeys = map[string]bool{
	"severity": true, "level": true, "timestamp": true, "time": true,
	"message": true, "msg": true, "service": true, "pid": true, "hostname": true,
}

var routinePaths = map[string]bool{
	"/health": true, "/healthz": true, "/ready": true, "/readyz": true,
	"/api/health": true, "/metrics": true,
	"/internal/fleet/assignment-roster":          true,
	"/internal/byok/agent-model-token":           true,
	"/internal/openclaw/activity/agent-identity": true,
	"/internal/projects/flush":                   true,
}

var preservedIdentKeys = [...]string{
	"builderSlug", "gatewayId", "operationId", "sourceGateway", "targetGateway", "requestId",
}

func ParseLevel(raw string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return LevelInfo, nil
	case "debug":
		return LevelDebug, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "error":
		return LevelError, nil
	case "fatal", "critical":
		return LevelFatal, nil
	default:
		return LevelInfo, fmt.Errorf("invalid LOG_LEVEL %q", raw)
	}
}

func NewServiceLogger(service string) *Logger {
	lvl, err := ParseLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		lvl = LevelInfo
	}
	return NewLoggerWithWriters(service, lvl, os.Stdout, os.Stderr)
}

func NewLoggerWithWriters(service string, level Level, stdout, stderr io.Writer) *Logger {
	return &Logger{
		service:   service,
		level:     level,
		fields:    Fields{},
		stdout:    stdout,
		stderr:    stderr,
		mu:        &sync.Mutex{},
		now:       time.Now,
		redact:    RedactOptions{KeepLongTokens: os.Getenv("LOG_KEEP_LONG_IDENTIFIERS") == "true"},
		gatewayID: strings.TrimSpace(os.Getenv("GATEWAY_ID")),
	}
}

func (l *Logger) Child(fields Fields) *Logger {
	merged := make(Fields, len(l.fields)+len(fields))
	for k, v := range l.fields {
		merged[k] = v
	}
	for k, v := range fields {
		merged[k] = v
	}
	child := *l
	child.fields = merged
	return &child
}

func WithContext(ctx context.Context, fields Fields) context.Context {
	existing, _ := ctx.Value(ctxKey{}).(Fields)
	merged := make(Fields, len(existing)+len(fields))
	for k, v := range existing {
		merged[k] = v
	}
	for k, v := range fields {
		merged[k] = v
	}
	return context.WithValue(ctx, ctxKey{}, merged)
}

func ContextFields(ctx context.Context) Fields {
	if ctx == nil {
		return nil
	}
	f, _ := ctx.Value(ctxKey{}).(Fields)
	return f
}

func RedactSecrets(value string, opts RedactOptions) string {
	s := value
	folded := foldASCII(value)
	for _, p := range secretPatterns {
		if p.present(value, folded) {
			s = p.re.ReplaceAllString(s, p.repl)
		}
	}
	if !opts.KeepLongTokens {
		s = replaceInLongRuns(s, func(run string) string { return longHexRe.ReplaceAllString(run, redacted) })
		s = replaceInLongRuns(s, func(run string) string { return longTokenRe.ReplaceAllStringFunc(run, redactMixedToken) })
	}
	return s
}

func (p secretPattern) present(value, folded string) bool {
	haystack := value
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

func redactMixedToken(tok string) string {
	hasAlpha := false
	hasDigit := false
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasAlpha = true
		} else if c >= '0' && c <= '9' {
			hasDigit = true
		}
	}
	if hasAlpha && hasDigit {
		return redacted
	}
	return tok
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

var credentialFieldSuffixes = [][]byte{[]byte("authorization"), []byte("cookie"), []byte("credential"), []byte("password"), []byte("privatekey"), []byte("secret"), []byte("token"), []byte("apikey")}

func isCredentialField(key string) bool {
	var scratch [64]byte
	norm := scratch[:0]
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			norm = append(norm, c)
		}
	}
	for _, suffix := range credentialFieldSuffixes {
		if bytes.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

func RedactStructuredSecrets(value any, opts RedactOptions) any {
	switch v := value.(type) {
	case string:
		return RedactSecrets(v, opts)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = RedactStructuredSecrets(item, opts)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			if isCredentialField(k) {
				out[k] = redacted
			} else {
				out[k] = RedactStructuredSecrets(item, opts)
			}
		}
		return out
	case Fields:
		out := make(map[string]any, len(v))
		for k, item := range v {
			if isCredentialField(k) {
				out[k] = redacted
			} else {
				out[k] = RedactStructuredSecrets(item, opts)
			}
		}
		return out
	case error:
		return map[string]any{"message": RedactSecrets(v.Error(), opts)}
	default:
		return v
	}
}

func severityFor(level Level) string {
	switch level {
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO"
	case LevelWarn:
		return "WARNING"
	case LevelError:
		return "ERROR"
	case LevelFatal:
		return "CRITICAL"
	default:
		return "INFO"
	}
}

const maxPooledLineBuffer = 64 << 10

var lineBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func (l *Logger) emit(ctx context.Context, level Level, message string, fields Fields) {
	if l == nil || level < l.level {
		return
	}
	contextFields := ContextFields(ctx)
	record := map[string]any{}
	if l.gatewayID != "" {
		record["gatewayId"] = l.gatewayID
	}
	for _, source := range [...]Fields{l.fields, contextFields, fields} {
		for k, v := range source {
			if !reservedLogKeys[k] {
				record[k] = v
			}
		}
	}
	var preserved [len(preservedIdentKeys) + 1]string
	for i, k := range preservedIdentKeys {
		if raw, ok := record[k].(string); ok && isSafeIdent(raw) {
			preserved[i] = raw
		}
	}
	if mig, ok := record["migrationId"].(string); ok && strings.HasPrefix(mig, "mig-") && isSafeIdent(mig[len("mig-"):]) {
		preserved[len(preservedIdentKeys)] = mig
	}
	for k, v := range record {
		if isCredentialField(k) {
			record[k] = redacted
		} else {
			record[k] = RedactStructuredSecrets(v, l.redact)
		}
	}
	for i, k := range preservedIdentKeys {
		if preserved[i] != "" {
			record[k] = preserved[i]
		}
	}
	if mig := preserved[len(preservedIdentKeys)]; mig != "" {
		record["migrationId"] = mig
	}
	if strings.Contains(message, "\x1b") {
		message = vtSeqRe.ReplaceAllString(message, "")
	}
	record["service"] = l.service
	record["severity"] = severityFor(level)
	record["timestamp"] = l.now().UTC().Format(time.RFC3339Nano)
	record["message"] = RedactSecrets(message, l.redact)

	buf := lineBuffers.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledLineBuffer {
			lineBuffers.Put(buf)
		}
	}()
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(record); err != nil {
		return
	}
	w := l.stdout
	if level >= LevelWarn {
		w = l.stderr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = w.Write(buf.Bytes())
}

func isSafeIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isTokenByte(c) && c != '.' && c != ':' {
			return false
		}
	}
	return true
}

func (l *Logger) Debug(message string, fields ...Fields) {
	l.emit(context.Background(), LevelDebug, message, firstFields(fields))
}

func (l *Logger) Info(message string, fields ...Fields) {
	l.emit(context.Background(), LevelInfo, message, firstFields(fields))
}

func (l *Logger) Warn(message string, fields ...Fields) {
	l.emit(context.Background(), LevelWarn, message, firstFields(fields))
}

func (l *Logger) Error(message string, fields ...Fields) {
	l.emit(context.Background(), LevelError, message, firstFields(fields))
}

func (l *Logger) Fatal(message string, fields ...Fields) {
	l.emit(context.Background(), LevelFatal, message, firstFields(fields))
}

func (l *Logger) LogCtx(ctx context.Context, level Level, message string, fields ...Fields) {
	l.emit(ctx, level, message, firstFields(fields))
}

func firstFields(list []Fields) Fields {
	if len(list) == 0 {
		return nil
	}
	return list[0]
}

func RedactRequestPath(path string) string {
	s := path
	if strings.Contains(s, "/openclaw/launch/") {
		s = launchPathRe.ReplaceAllString(s, "${1}<redacted>")
	}
	if !strings.Contains(s, "/p/") {
		return s
	}
	return previewPathRe.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasSuffix(m, "/") {
			return "/p/<redacted>/"
		}
		return "/p/<redacted>"
	})
}

type BridgeLog func(message string, severity ...string)

func NewBridgeLog(l *Logger) BridgeLog {
	return func(message string, severity ...string) {
		formatted := l.now().UTC().Format(time.RFC3339Nano) + " " + message
		if len(severity) > 0 && severity[0] == "warn" {
			l.Warn(formatted)
			return
		}
		l.Info(formatted)
	}
}

func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

type StatusRecorder struct {
	http.ResponseWriter
	Status  int
	Matched bool
}

func (s *StatusRecorder) WriteHeader(code int) {
	if s.Status == 0 {
		s.Status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *StatusRecorder) Write(p []byte) (int, error) {
	if s.Status == 0 {
		s.Status = http.StatusOK
	}
	if s.Header().Get("Content-Type") == "" {
		s.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	return s.ResponseWriter.Write(p)
}

func (s *StatusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

func RequestLoggerMiddleware(l *Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := newRequestID()
		reqPath := r.URL.Path
		redactedPath := RedactRequestPath(reqPath)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		rec := &StatusRecorder{ResponseWriter: w}
		ctx := WithContext(r.Context(), Fields{
			"category":  "request",
			"requestId": reqID,
		})
		next.ServeHTTP(rec, r.WithContext(ctx))
		status := rec.Status
		if status == 0 {
			status = http.StatusOK
		}
		durationMs := time.Since(start).Milliseconds()
		lvl := LevelInfo
		switch {
		case status >= 500:
			lvl = LevelError
		case status >= 400 && routinePaths[reqPath]:
			lvl = LevelWarn
		case status == 404 && !rec.Matched:
			if strings.HasPrefix(reqPath, "/internal/") {
				lvl = LevelWarn
			} else {
				lvl = LevelDebug
			}
		case status >= 400:
			lvl = LevelWarn
		case routinePaths[reqPath]:
			lvl = LevelDebug
		}
		l.LogCtx(ctx, lvl, fmt.Sprintf("%s %s %d %dms", r.Method, redactedPath, status, durationMs), Fields{
			"category":   "request",
			"requestId":  reqID,
			"method":     r.Method,
			"path":       redactedPath,
			"status":     status,
			"durationMs": durationMs,
		})
	})
}
