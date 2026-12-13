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
	service string
	level   Level
	fields  Fields
	stdout  io.Writer
	stderr  io.Writer
	mu      *sync.Mutex
	now     func() time.Time
}

type RedactOptions struct {
	KeepLongTokens bool
}

var (
	vtSeqRe         = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	pemPrivateKeyRe = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	authBasicRe     = regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Basic\s+)[-a-z0-9._~+/=]{8,}`)
	authBearerRe    = regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Bearer\s+)[-a-z0-9._~+/=]{8,}`)
	bearerRe        = regexp.MustCompile(`(?i)\b(Bearer\s+)[-a-z0-9._~+/=]{12,}`)
	cookieRe        = regexp.MustCompile(`(?i)\b(Cookie\s*[:=]\s*)[^\r\n]+`)
	setCookieRe     = regexp.MustCompile(`(?i)\b(Set-Cookie\s*[:=]\s*)[^\r\n]+`)
	skRe            = regexp.MustCompile(`\bsk-(?:proj-|ant-)?[A-Za-z0-9_-]{16,}`)
	ghRe            = regexp.MustCompile(`\bgh[opusr]_[A-Za-z0-9]{20,}`)
	ghPatRe         = regexp.MustCompile(`\bgithub_pat_\w{20,}`)
	awsKeyRe        = regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)
	slackKeyRe      = regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`)
	jwtRe           = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	labeledTokRe    = regexp.MustCompile(`(?i)\b((?:access|refresh|id|oauth)[-_]?token\s*[:=]\s*)[^\s,;&}]+`)
	labeledApiRe    = regexp.MustCompile(`(?i)\b((?:api[-_]?key|client[-_]?secret)\s*[:=]\s*)[^\s,;&}]+`)
	labeledPwdRe    = regexp.MustCompile(`(?i)\b((?:password|credential)\s*[:=]\s*)[^\s,;&}]+`)
	longHexRe       = regexp.MustCompile(`\b[0-9a-fA-F]{40,}\b`)
	longTokenRe     = regexp.MustCompile(`\b[A-Za-z0-9_-]{40,}\b`)
	urlPassRe       = regexp.MustCompile(`(?i)\b((?:https?|ssh|git|postgres(?:ql)?|rediss?|mysql|amqps?)://[^\s:/@]+:)[^\s@/]+@`)
	safeIdentRe     = regexp.MustCompile(`^[a-zA-Z0-9_.:-]+$`)
	migIdentRe      = regexp.MustCompile(`^mig-[a-zA-Z0-9_.:-]+$`)
	launchPathRe    = regexp.MustCompile(`((?:/api)?/g/[^/]+/openclaw/launch/)[^/?#]+`)
	previewPathRe   = regexp.MustCompile(`(/p/)[0-9a-f]{32}(?:/|$)`)
)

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
}

var preservedIdentKeys = []string{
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
	return &Logger{
		service: service,
		level:   lvl,
		fields:  Fields{},
		stdout:  os.Stdout,
		stderr:  os.Stderr,
		mu:      &sync.Mutex{},
		now:     time.Now,
	}
}

func NewLoggerWithWriters(service string, level Level, stdout, stderr io.Writer) *Logger {
	return &Logger{
		service: service,
		level:   level,
		fields:  Fields{},
		stdout:  stdout,
		stderr:  stderr,
		mu:      &sync.Mutex{},
		now:     time.Now,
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
	return &Logger{
		service: l.service,
		level:   l.level,
		fields:  merged,
		stdout:  l.stdout,
		stderr:  l.stderr,
		mu:      l.mu,
		now:     l.now,
	}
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
	s := labeledTokRe.ReplaceAllString(value, "${1}"+redacted)
	s = labeledApiRe.ReplaceAllString(s, "${1}"+redacted)
	s = labeledPwdRe.ReplaceAllString(s, "${1}"+redacted)
	s = pemPrivateKeyRe.ReplaceAllString(s, redacted)
	s = authBasicRe.ReplaceAllString(s, "${1}"+redacted)
	s = authBearerRe.ReplaceAllString(s, "${1}"+redacted)
	s = bearerRe.ReplaceAllString(s, "${1}"+redacted)
	s = cookieRe.ReplaceAllString(s, "${1}"+redacted)
	s = setCookieRe.ReplaceAllString(s, "${1}"+redacted)
	s = skRe.ReplaceAllString(s, redacted)
	s = ghRe.ReplaceAllString(s, redacted)
	s = ghPatRe.ReplaceAllString(s, redacted)
	s = awsKeyRe.ReplaceAllString(s, redacted)
	s = slackKeyRe.ReplaceAllString(s, redacted)
	s = jwtRe.ReplaceAllString(s, redacted)
	s = urlPassRe.ReplaceAllString(s, "${1}"+redacted+"@")
	if !opts.KeepLongTokens {
		s = longHexRe.ReplaceAllString(s, redacted)
		s = longTokenRe.ReplaceAllStringFunc(s, func(tok string) string {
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
		})
	}
	return s
}

func isCredentialField(key string) bool {
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	norm := b.String()
	for _, suffix := range []string{"authorization", "cookie", "credential", "password", "privatekey", "secret", "token"} {
		if norm == suffix || strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return strings.HasSuffix(norm, "apikey")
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

func (l *Logger) emit(ctx context.Context, level Level, message string, fields Fields) {
	if l == nil || level < l.level {
		return
	}
	opts := RedactOptions{KeepLongTokens: os.Getenv("LOG_KEEP_LONG_IDENTIFIERS") == "true"}
	merged := make(map[string]any)
	if gw := strings.TrimSpace(os.Getenv("GATEWAY_ID")); gw != "" {
		merged["gatewayId"] = gw
	}
	for k, v := range l.fields {
		if !reservedLogKeys[k] {
			merged[k] = v
		}
	}
	for k, v := range ContextFields(ctx) {
		if !reservedLogKeys[k] {
			merged[k] = v
		}
	}
	for k, v := range fields {
		if !reservedLogKeys[k] {
			merged[k] = v
		}
	}
	redactedFields, _ := RedactStructuredSecrets(merged, opts).(map[string]any)
	if redactedFields == nil {
		redactedFields = make(map[string]any)
	}
	for _, k := range preservedIdentKeys {
		if raw, ok := merged[k].(string); ok && safeIdentRe.MatchString(raw) {
			redactedFields[k] = raw
		}
	}
	if mig, ok := merged["migrationId"].(string); ok && migIdentRe.MatchString(mig) {
		redactedFields["migrationId"] = mig
	}
	redactedFields["service"] = l.service
	redactedFields["severity"] = severityFor(level)
	redactedFields["timestamp"] = l.now().UTC().Format(time.RFC3339Nano)
	redactedFields["message"] = RedactSecrets(vtSeqRe.ReplaceAllString(message, ""), opts)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(redactedFields); err != nil {
		return
	}
	line := buf.Bytes()
	w := l.stdout
	if level >= LevelWarn {
		w = l.stderr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = w.Write(line)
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
	s := launchPathRe.ReplaceAllString(path, "${1}<redacted>")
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
