package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type LogLevel int

const (
	LevelDebug LogLevel = 10
	LevelInfo  LogLevel = 20
	LevelWarn  LogLevel = 30
	LevelError LogLevel = 40
	LevelFatal LogLevel = 50
)

var levelSeverity = map[LogLevel]string{
	LevelDebug: "DEBUG",
	LevelInfo:  "INFO",
	LevelWarn:  "WARNING",
	LevelError: "ERROR",
	LevelFatal: "CRITICAL",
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

var vtControlPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]`)

const redactedLogPlaceholder = "[REDACTED]"

var sensitiveKeySuffixes = []string{
	"authorization",
	"apikey",
	"secret",
	"token",
	"password",
}

func isSensitiveLogKey(key string) bool {
	var b strings.Builder
	b.Grow(len(key))
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c + ('a' - 'A'))
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			b.WriteByte(c)
		}
	}
	norm := b.String()
	for _, suffix := range sensitiveKeySuffixes {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

func redactLogValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			if isSensitiveLogKey(k) {
				out[k] = redactedLogPlaceholder
			} else {
				out[k] = redactLogValue(elem)
			}
		}
		return out
	case map[string]string:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			if isSensitiveLogKey(k) {
				out[k] = redactedLogPlaceholder
			} else {
				out[k] = elem
			}
		}
		return out
	case http.Header:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			if isSensitiveLogKey(k) {
				out[k] = redactedLogPlaceholder
			} else {
				cp := make([]string, len(elem))
				copy(cp, elem)
				out[k] = cp
			}
		}
		return out
	case map[string][]string:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			if isSensitiveLogKey(k) {
				out[k] = redactedLogPlaceholder
			} else {
				cp := make([]string, len(elem))
				copy(cp, elem)
				out[k] = cp
			}
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = redactLogValue(elem)
		}
		return out
	default:
		return v
	}
}

type Logger struct {
	service   string
	gatewayID string
	level     LogLevel
	out       io.Writer
	now       func() time.Time
	mu        sync.Mutex
}

func parseLogLevel(raw string) (LogLevel, error) {
	if raw == "" {
		return LevelInfo, nil
	}
	switch strings.ToLower(raw) {
	case "debug":
		return LevelDebug, nil
	case "info":
		return LevelInfo, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "error":
		return LevelError, nil
	case "fatal", "critical":
		return LevelFatal, nil
	default:
		return 0, fmt.Errorf("invalid LOG_LEVEL %q", raw)
	}
}

func NewLogger(service string, getenv func(string) string, out io.Writer) (*Logger, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if out == nil {
		out = os.Stdout
	}
	level, err := parseLogLevel(getenv("LOG_LEVEL"))
	if err != nil {
		return nil, err
	}
	return &Logger{
		service:   service,
		gatewayID: getenv("GATEWAY_ID"),
		level:     level,
		out:       out,
		now:       time.Now,
	}, nil
}

func (l *Logger) Debug(message string, fields map[string]any) {
	l.emit(LevelDebug, message, fields)
}

func (l *Logger) Info(message string, fields map[string]any) {
	l.emit(LevelInfo, message, fields)
}

func (l *Logger) Warn(message string, fields map[string]any) {
	l.emit(LevelWarn, message, fields)
}

func (l *Logger) Error(message string, fields map[string]any) {
	l.emit(LevelError, message, fields)
}

func (l *Logger) Fatal(message string, fields map[string]any) {
	l.emit(LevelFatal, message, fields)
}

func (l *Logger) emit(level LogLevel, message string, fields map[string]any) {
	if level < l.level {
		return
	}
	entry := make(map[string]any, len(fields))
	if l.gatewayID != "" {
		entry["gatewayId"] = l.gatewayID
	}
	for k, v := range fields {
		if _, reserved := reservedLogKeys[k]; reserved {
			continue
		}
		if isSensitiveLogKey(k) {
			entry[k] = redactedLogPlaceholder
		} else {
			entry[k] = redactLogValue(v)
		}
	}
	entry["timestamp"] = l.now().UTC().Format("2006-01-02T15:04:05.000Z")
	entry["severity"] = levelSeverity[level]
	entry["service"] = l.service
	entry["message"] = vtControlPattern.ReplaceAllString(message, "")

	line, err := json.Marshal(entry)
	if err != nil {
		fallback := maps.Clone(map[string]any{
			"timestamp": entry["timestamp"],
			"severity":  entry["severity"],
			"service":   l.service,
			"message":   fmt.Sprintf("%v", entry["message"]),
		})
		line, _ = json.Marshal(fallback)
	}
	line = append(line, '\n')

	l.mu.Lock()
	_, _ = l.out.Write(line)
	l.mu.Unlock()
}
