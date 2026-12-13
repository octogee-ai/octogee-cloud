package servicelogger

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

const redactedPlaceholder = "[redacted]"

type levelRank int

const (
	rankDebug levelRank = 10
	rankInfo  levelRank = 20
	rankWarn  levelRank = 30
	rankError levelRank = 40
	rankFatal levelRank = 50
)

var (
	labeledSecretPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b((?:access|refresh|id|oauth)[-_]?token\s*[:=]\s*)[^\s,;&}]+`),
		regexp.MustCompile(`(?i)\b((?:api[-_]?key|client[-_]?secret)\s*[:=]\s*)[^\s,;&}]+`),
		regexp.MustCompile(`(?i)\b((?:password|credential)\s*[:=]\s*)[^\s,;&}]+`),
	}
	secretPatterns = []struct {
		re   *regexp.Regexp
		repl string
	}{
		{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), redactedPlaceholder},
		{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Basic\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redactedPlaceholder},
		{regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Bearer\s+)[-a-z0-9._~+/=]{8,}`), "${1}" + redactedPlaceholder},
		{regexp.MustCompile(`(?i)\b(Bearer\s+)[-a-z0-9._~+/=]{12,}`), "${1}" + redactedPlaceholder},
		{regexp.MustCompile(`(?i)\b(Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redactedPlaceholder},
		{regexp.MustCompile(`(?i)\b(Set-Cookie\s*[:=]\s*)[^\r\n]+`), "${1}" + redactedPlaceholder},
		{regexp.MustCompile(`\bsk-(?:proj-|ant-)?[A-Za-z0-9_-]{16,}`), redactedPlaceholder},
		{regexp.MustCompile(`\bgh[opusr]_[A-Za-z0-9]{20,}`), redactedPlaceholder},
		{regexp.MustCompile(`\bgithub_pat_\w{20,}`), redactedPlaceholder},
		{regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), redactedPlaceholder},
		{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`), redactedPlaceholder},
		{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`), redactedPlaceholder},
	}
	hexCatchallRe    = regexp.MustCompile(`\b[0-9a-fA-F]{40,}\b`)
	longTokenRe      = regexp.MustCompile(`[A-Za-z0-9_-]{40,}`)
	ansiControlRe    = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)
	safeIdentifierRe = regexp.MustCompile(`^[a-zA-Z0-9_.:-]+$`)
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

func isWordBoundaryChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func redactLongTokens(s string) string {
	s = hexCatchallRe.ReplaceAllString(s, redactedPlaceholder)
	locs := longTokenRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		leftOk := start == 0 || !isWordBoundaryChar(s[start-1])
		rightOk := end == len(s) || !isWordBoundaryChar(s[end])
		if leftOk && rightOk && hasAlphaAndDigit(s[start:end]) {
			b.WriteString(s[last:start])
			b.WriteString(redactedPlaceholder)
			last = end
		}
	}
	b.WriteString(s[last:])
	return b.String()
}

func RedactSecrets(value string) string {
	out := value
	for _, re := range labeledSecretPatterns {
		out = re.ReplaceAllString(out, "${1}"+redactedPlaceholder)
	}
	for _, p := range secretPatterns {
		out = p.re.ReplaceAllString(out, p.repl)
	}
	return redactLongTokens(out)
}

type Logger struct {
	service string
	stdout  io.Writer
	stderr  io.Writer
	mu      sync.Mutex
	now     func() time.Time
}

func New(service string) *Logger {
	return &Logger{
		service: service,
		stdout:  os.Stdout,
		stderr:  os.Stderr,
		now:     time.Now,
	}
}

func NewWithWriters(service string, stdout, stderr io.Writer) *Logger {
	return &Logger{
		service: service,
		stdout:  stdout,
		stderr:  stderr,
		now:     time.Now,
	}
}

func parseConfiguredLevel() levelRank {
	lvl := strings.ToLower(os.Getenv("LOG_LEVEL"))
	if lvl == "" {
		lvl = "info"
	}
	switch lvl {
	case "debug":
		return rankDebug
	case "info":
		return rankInfo
	case "warn", "warning":
		return rankWarn
	case "error":
		return rankError
	case "fatal", "critical":
		return rankFatal
	default:
		return rankInfo
	}
}

func severityName(rank levelRank) string {
	switch rank {
	case rankDebug:
		return "DEBUG"
	case rankInfo:
		return "INFO"
	case rankWarn:
		return "WARNING"
	case rankError:
		return "ERROR"
	case rankFatal:
		return "CRITICAL"
	default:
		return "INFO"
	}
}

func (l *Logger) emit(rank levelRank, message string, extra map[string]any) {
	if rank < parseConfiguredLevel() {
		return
	}
	record := map[string]any{
		"severity":  severityName(rank),
		"timestamp": l.now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"service":   l.service,
		"message":   RedactSecrets(ansiControlRe.ReplaceAllString(message, "")),
	}
	if gw := os.Getenv("GATEWAY_ID"); gw != "" && safeIdentifierRe.MatchString(gw) {
		record["gatewayId"] = gw
	}
	for k, v := range extra {
		if s, ok := v.(string); ok {
			record[k] = RedactSecrets(s)
		} else {
			record[k] = v
		}
	}
	line, err := json.Marshal(record)
	if err != nil {
		line = []byte(fmt.Sprintf(`{"severity":%q,"service":%q,"message":%q}`, severityName(rank), l.service, message))
	}
	w := l.stdout
	if rank >= rankWarn {
		w = l.stderr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = w.Write(append(line, '\n'))
}

func (l *Logger) Info(message string) {
	l.emit(rankInfo, message, nil)
}

func (l *Logger) Warn(message string) {
	l.emit(rankWarn, message, nil)
}

func (l *Logger) Error(message string) {
	l.emit(rankError, message, nil)
}

func (l *Logger) ErrorWithFields(message string, fields map[string]any) {
	l.emit(rankError, message, fields)
}
