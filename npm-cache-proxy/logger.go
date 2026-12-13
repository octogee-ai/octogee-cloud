package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const redactedValue = "[redacted]"

type logLevel int

const (
	levelDebug logLevel = 10
	levelInfo  logLevel = 20
	levelWarn  logLevel = 30
	levelError logLevel = 40
	levelFatal logLevel = 50
)

var levelSeverity = map[logLevel]string{
	levelDebug: "DEBUG",
	levelInfo:  "INFO",
	levelWarn:  "WARNING",
	levelError: "ERROR",
	levelFatal: "CRITICAL",
}

var reservedLogKeys = map[string]struct{}{
	"severity":  {},
	"level":     {},
	"timestamp": {},
	"time":      {},
	"message":   {},
	"msg":       {},
	"service":   {},
	"pid":       {},
	"hostname":  {},
}

var secretPatterns = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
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

var longHexTokenPattern = regexp.MustCompile(`\b[0-9a-fA-F]{40,}\b`)
var longMixedTokenPattern = regexp.MustCompile(`\b[A-Za-z0-9_-]{40,}\b`)

var labeledSecretPatterns = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile(`(?i)\b((?:access|refresh|id|oauth)[-_]?token\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedValue},
	{regexp.MustCompile(`(?i)\b((?:api[-_]?key|client[-_]?secret)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedValue},
	{regexp.MustCompile(`(?i)\b((?:password|credential)\s*[:=]\s*)[^\s,;&}]+`), "${1}" + redactedValue},
}

var safeIdentifierPattern = regexp.MustCompile(`^[a-zA-Z0-9_.:-]+$`)
var vtControlPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

type ServiceLogger struct {
	service string
	out     io.Writer
	errOut  io.Writer
	now     func() time.Time
	mu      sync.Mutex
}

func NewServiceLogger(service string, out, errOut io.Writer) *ServiceLogger {
	if out == nil {
		out = os.Stdout
	}
	if errOut == nil {
		errOut = os.Stderr
	}
	return &ServiceLogger{
		service: service,
		out:     out,
		errOut:  errOut,
		now:     time.Now,
	}
}

func parseLogLevel(raw string) (logLevel, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return levelInfo, nil
	case "debug":
		return levelDebug, nil
	case "warn", "warning":
		return levelWarn, nil
	case "error":
		return levelError, nil
	case "fatal", "critical":
		return levelFatal, nil
	default:
		return 0, fmt.Errorf("Invalid LOG_LEVEL '%s'", raw)
	}
}

func redactSecrets(value string) string {
	for _, p := range labeledSecretPatterns {
		value = p.pattern.ReplaceAllString(value, p.replacement)
	}
	for _, p := range secretPatterns {
		value = p.pattern.ReplaceAllString(value, p.replacement)
	}
	value = longHexTokenPattern.ReplaceAllString(value, redactedValue)
	value = longMixedTokenPattern.ReplaceAllStringFunc(value, func(token string) string {
		hasAlpha := false
		hasDigit := false
		for i := 0; i < len(token); i++ {
			c := token[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				hasAlpha = true
			} else if c >= '0' && c <= '9' {
				hasDigit = true
			}
		}
		if hasAlpha && hasDigit {
			return redactedValue
		}
		return token
	})
	return value
}

func isCredentialField(key string) bool {
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte(c + ('a' - 'A'))
		} else if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	normalized := b.String()
	for _, suffix := range []string{"authorization", "cookie", "credential", "password", "privatekey", "secret", "token"} {
		if normalized == suffix || strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return strings.HasSuffix(normalized, "apikey")
}

func redactValueRecursive(v any) any {
	switch typed := v.(type) {
	case string:
		return redactSecrets(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = redactValueRecursive(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, val := range typed {
			if isCredentialField(k) {
				out[k] = redactedValue
			} else {
				out[k] = redactValueRecursive(val)
			}
		}
		return out
	default:
		return v
	}
}

func (l *ServiceLogger) emit(level logLevel, message string, fields map[string]any) {
	configuredRaw := os.Getenv("LOG_LEVEL")
	configured, err := parseLogLevel(configuredRaw)
	if err != nil {
		panic(err)
	}
	if level < configured {
		return
	}

	entry := make(map[string]any, len(fields)+4)
	if gw := os.Getenv("GATEWAY_ID"); gw != "" {
		if safeIdentifierPattern.MatchString(gw) {
			entry["gatewayId"] = gw
		} else {
			entry["gatewayId"] = redactSecrets(gw)
		}
	}
	for k, v := range fields {
		if _, reserved := reservedLogKeys[k]; reserved {
			continue
		}
		if isCredentialField(k) {
			entry[k] = redactedValue
		} else {
			entry[k] = redactValueRecursive(v)
		}
	}
	for _, k := range []string{"builderSlug", "gatewayId", "operationId", "sourceGateway", "targetGateway", "requestId"} {
		if raw, ok := fields[k].(string); ok && safeIdentifierPattern.MatchString(raw) {
			entry[k] = raw
		}
	}

	entry["severity"] = levelSeverity[level]
	entry["timestamp"] = l.now().UTC().Format("2006-01-02T15:04:05.000Z")
	entry["service"] = l.service
	entry["message"] = redactSecrets(vtControlPattern.ReplaceAllString(message, ""))

	encoded, err := json.Marshal(entry)
	if err != nil {
		return
	}
	encoded = append(encoded, '\n')

	target := l.out
	if level >= levelWarn {
		target = l.errOut
	}
	l.mu.Lock()
	_, _ = target.Write(encoded)
	l.mu.Unlock()
}

func (l *ServiceLogger) Debug(message string, fields map[string]any) {
	l.emit(levelDebug, message, fields)
}

func (l *ServiceLogger) Info(message string, fields map[string]any) {
	l.emit(levelInfo, message, fields)
}

func (l *ServiceLogger) Warn(message string, fields map[string]any) {
	l.emit(levelWarn, message, fields)
}

func (l *ServiceLogger) Error(message string, fields map[string]any) {
	l.emit(levelError, message, fields)
}

func (l *ServiceLogger) Fatal(message string, fields map[string]any) {
	l.emit(levelFatal, message, fields)
}
