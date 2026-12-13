package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"
)

const redactedValue = "[redacted]"

type LogContext = map[string]any

type LogFn func(msg string, fields ...LogContext)

type ServiceLogger struct {
	service  string
	debugMin bool
	bindings LogContext
	stdout   io.Writer
	stderr   io.Writer
	mu       *sync.Mutex
	now      func() time.Time
}

type LoggerOption func(*ServiceLogger)

func WithDebugDefault(debug bool) LoggerOption {
	return func(l *ServiceLogger) {
		l.debugMin = debug
	}
}

func WithOutputWriters(stdout, stderr io.Writer) LoggerOption {
	return func(l *ServiceLogger) {
		l.stdout = stdout
		l.stderr = stderr
	}
}

func WithClock(now func() time.Time) LoggerOption {
	return func(l *ServiceLogger) {
		l.now = now
	}
}

var levelRank = map[string]int{
	"debug":    10,
	"info":     20,
	"warn":     30,
	"warning":  30,
	"error":    40,
	"fatal":    50,
	"critical": 50,
}

var severityName = map[string]string{
	"debug": "DEBUG",
	"info":  "INFO",
	"warn":  "WARNING",
	"error": "ERROR",
	"fatal": "CRITICAL",
}

var reservedLogKeys = map[string]bool{
	"severity":  true,
	"level":     true,
	"timestamp": true,
	"time":      true,
	"message":   true,
	"msg":       true,
	"service":   true,
	"pid":       true,
	"hostname":  true,
}

var (
	vtCSIRe      = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	vtOSCRe      = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	vtOtherEscRe = regexp.MustCompile(`\x1b[@-Z\\-_]`)
)

func StripVTControlCharacters(value string) string {
	s := vtOSCRe.ReplaceAllString(value, "")
	s = vtCSIRe.ReplaceAllString(s, "")
	s = vtOtherEscRe.ReplaceAllString(s, "")
	return s
}

type replacementRule struct {
	re   *regexp.Regexp
	repl string
}

var labeledSecretPatterns = []replacementRule{
	{regexp.MustCompile(`(?i)\b((?:access|refresh|id|oauth)[-_]?token\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedValue},
	{regexp.MustCompile(`(?i)\b((?:api[-_]?key|client[-_]?secret)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedValue},
	{regexp.MustCompile(`(?i)\b((?:password|credential)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedValue},
}

var secretPatterns = []replacementRule{
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), redactedValue},
	{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Basic\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redactedValue},
	{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Bearer\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redactedValue},
	{regexp.MustCompile(`(?i)\b(Bearer\s+)[-a-z0-9._~+/=]{12,}`), "${1}" + redactedValue},
	{regexp.MustCompile(`(?i)\b(Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redactedValue},
	{regexp.MustCompile(`(?i)\b(Set-Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redactedValue},
	{regexp.MustCompile(`\bsk-(?:proj-|ant-)?[A-Za-z0-9_-]{16,}`), redactedValue},
	{regexp.MustCompile(`\bgh[opusr]_[A-Za-z0-9]{20,}`), redactedValue},
	{regexp.MustCompile(`\bgithub_pat_\w{20,}`), redactedValue},
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), redactedValue},
	{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`), redactedValue},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`), redactedValue},
}

var (
	longHexRe        = regexp.MustCompile(`\b[0-9a-fA-F]{40,}\b`)
	longTokenRunRe   = regexp.MustCompile(`\b[A-Za-z0-9_-]{40,}\b`)
	longCredPatterns = []replacementRule{
		{regexp.MustCompile(`(?i)((?:token|secret|auth|sig|signature|hmac)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedValue},
		{regexp.MustCompile(`(?i)((?:passw(?:or)?d|pwd|api[-_]?key)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedValue},
		{regexp.MustCompile(`(?i)((?:credentials?|private[-_]?key)[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})[^\s"'\\,;&}]{20,}`), "${1}" + redactedValue},
		{regexp.MustCompile(`(?i)(cookie[\\"']{0,2}\s*[:=]\s*)\[[^\]\r\n]*\]?`), "${1}" + redactedValue},
	}
	cookieScalarRe = regexp.MustCompile(`(?i)(cookie[\\"']{0,2}\s*[:=]\s*[\\"']{0,2})([^"'\\\r\n]+)`)
	longAuthRe     = regexp.MustCompile(`(?i)\b(Authorization[\\"']{0,2}\s*[:=]\s*[\\"']{0,2}(?:[a-z]+\s+)?)[^\s"'\\,;]{20,}`)
	urlUserInfoRe  = regexp.MustCompile(`(?i)\b((?:https?|ssh|git|postgres(?:ql)?|rediss?|mysql|amqps?)://[^\s:/@]+:)[^\s@/]+@`)
)

func hasAlphaAndDigit(s string) bool {
	hasAlpha := false
	hasDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasAlpha = true
		} else if c >= '0' && c <= '9' {
			hasDigit = true
		}
		if hasAlpha && hasDigit {
			return true
		}
	}
	return false
}

func RedactSecrets(value string, keepLongTokens bool) string {
	s := value
	for _, rule := range labeledSecretPatterns {
		s = rule.re.ReplaceAllString(s, rule.repl)
	}
	for _, rule := range secretPatterns {
		s = rule.re.ReplaceAllString(s, rule.repl)
	}
	if keepLongTokens {
		for _, rule := range longCredPatterns {
			s = rule.re.ReplaceAllString(s, rule.repl)
		}
		s = cookieScalarRe.ReplaceAllStringFunc(s, func(m string) string {
			parts := cookieScalarRe.FindStringSubmatch(m)
			if len(parts) < 3 || strings.HasPrefix(parts[2], redactedValue) {
				return m
			}
			return parts[1] + redactedValue
		})
		s = longAuthRe.ReplaceAllString(s, "${1}"+redactedValue)
		s = urlUserInfoRe.ReplaceAllString(s, "${1}"+redactedValue+"@")
		return s
	}
	s = longHexRe.ReplaceAllString(s, redactedValue)
	s = longTokenRunRe.ReplaceAllStringFunc(s, func(m string) string {
		if hasAlphaAndDigit(m) {
			return redactedValue
		}
		return m
	})
	return s
}

var nonAlnumRe = regexp.MustCompile(`[^a-z0-9]`)

func isCredentialField(key string) bool {
	normalized := nonAlnumRe.ReplaceAllString(strings.ToLower(key), "")
	for _, suffix := range []string{"authorization", "cookie", "credential", "password", "privatekey", "secret", "token"} {
		if normalized == suffix || strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return strings.HasSuffix(normalized, "apikey")
}

func RedactStructuredSecrets(value any, keepLongTokens bool) any {
	if value == nil {
		return nil
	}
	switch v := value.(type) {
	case string:
		return RedactSecrets(v, keepLongTokens)
	case error:
		return map[string]any{
			"name":    fmt.Sprintf("%T", v),
			"message": RedactSecrets(v.Error(), keepLongTokens),
		}
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = RedactStructuredSecrets(item, keepLongTokens)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, field := range v {
			if isCredentialField(k) {
				out[k] = redactedValue
			} else {
				out[k] = RedactStructuredSecrets(field, keepLongTokens)
			}
		}
		return out
	case map[string]string:
		out := make(map[string]any, len(v))
		for k, field := range v {
			if isCredentialField(k) {
				out[k] = redactedValue
			} else {
				out[k] = RedactSecrets(field, keepLongTokens)
			}
		}
		return out
	}

	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		out := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			out[i] = RedactStructuredSecrets(rv.Index(i).Interface(), keepLongTokens)
		}
		return out
	case reflect.Map:
		out := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			k := fmt.Sprint(iter.Key().Interface())
			if isCredentialField(k) {
				out[k] = redactedValue
			} else {
				out[k] = RedactStructuredSecrets(iter.Value().Interface(), keepLongTokens)
			}
		}
		return out
	}
	return value
}

var (
	operationalIDRe = regexp.MustCompile(`^[a-zA-Z0-9_.:-]+$`)
	migrationIDRe   = regexp.MustCompile(`^mig-[a-zA-Z0-9_.:-]+$`)
)

func CreateServiceLogger(service string, opts ...LoggerOption) *ServiceLogger {
	l := &ServiceLogger{
		service:  service,
		bindings: LogContext{},
		stdout:   os.Stdout,
		stderr:   os.Stderr,
		mu:       &sync.Mutex{},
		now:      time.Now,
	}
	for _, opt := range opts {
		opt(l)
	}
	return l
}

func (l *ServiceLogger) Child(fields LogContext) *ServiceLogger {
	merged := make(LogContext, len(l.bindings)+len(fields))
	for k, v := range l.bindings {
		merged[k] = v
	}
	for k, v := range fields {
		merged[k] = v
	}
	return &ServiceLogger{
		service:  l.service,
		debugMin: l.debugMin,
		bindings: merged,
		stdout:   l.stdout,
		stderr:   l.stderr,
		mu:       l.mu,
		now:      l.now,
	}
}

func (l *ServiceLogger) Debug(message string, fields ...LogContext) {
	l.emit("debug", message, fields...)
}
func (l *ServiceLogger) Info(message string, fields ...LogContext) {
	l.emit("info", message, fields...)
}
func (l *ServiceLogger) Warn(message string, fields ...LogContext) {
	l.emit("warn", message, fields...)
}
func (l *ServiceLogger) Error(message string, fields ...LogContext) {
	l.emit("error", message, fields...)
}
func (l *ServiceLogger) Fatal(message string, fields ...LogContext) {
	l.emit("fatal", message, fields...)
}

func (l *ServiceLogger) emit(level, message string, fieldSets ...LogContext) {
	configured := strings.ToLower(os.Getenv("LOG_LEVEL"))
	if configured == "" {
		if l.debugMin {
			configured = "debug"
		} else {
			configured = "info"
		}
	}
	minRank, ok := levelRank[configured]
	if !ok {
		panic(fmt.Sprintf("Invalid LOG_LEVEL '%s'", configured))
	}
	if levelRank[level] < minRank {
		return
	}

	merged := make(LogContext)
	if gwID := os.Getenv("GATEWAY_ID"); gwID != "" {
		merged["gatewayId"] = gwID
	}
	for k, v := range l.bindings {
		merged[k] = v
	}
	for _, fields := range fieldSets {
		for k, v := range fields {
			if !reservedLogKeys[k] {
				merged[k] = v
			}
		}
	}

	keepLongTokens := os.Getenv("LOG_KEEP_LONG_IDENTIFIERS") == "true"
	redacted := RedactStructuredSecrets(merged, keepLongTokens).(map[string]any)
	for _, key := range []string{"builderSlug", "gatewayId", "operationId", "sourceGateway", "targetGateway", "requestId"} {
		if s, ok := merged[key].(string); ok && operationalIDRe.MatchString(s) {
			redacted[key] = s
		}
	}
	if s, ok := merged["migrationId"].(string); ok && migrationIDRe.MatchString(s) {
		redacted["migrationId"] = s
	}

	record := make(map[string]any, len(redacted)+4)
	for k, v := range redacted {
		if !reservedLogKeys[k] {
			record[k] = v
		}
	}
	record["severity"] = severityName[level]
	record["timestamp"] = l.now().UTC().Format("2006-01-02T15:04:05.000Z")
	record["service"] = l.service
	record["message"] = RedactSecrets(StripVTControlCharacters(message), keepLongTokens)

	line, err := json.Marshal(record)
	if err != nil {
		line = []byte(fmt.Sprintf(`{"severity":%q,"timestamp":%q,"service":%q,"message":%q}`,
			severityName[level], l.now().UTC().Format("2006-01-02T15:04:05.000Z"), l.service, RedactSecrets(StripVTControlCharacters(message), keepLongTokens)))
	}

	target := l.stdout
	if level == "warn" || level == "error" || level == "fatal" {
		target = l.stderr
	}
	l.mu.Lock()
	_, _ = target.Write(append(line, '\n'))
	l.mu.Unlock()
}
