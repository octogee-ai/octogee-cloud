package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync"
	"time"
)

type logLevel int

const (
	levelDebug logLevel = 10
	levelInfo  logLevel = 20
	levelWarn  logLevel = 30
	levelError logLevel = 40
	levelFatal logLevel = 50
)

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

func parseLogLevel(raw string) (logLevel, error) {
	configured := strings.ToLower(raw)
	if configured == "" {
		configured = "info"
	}
	switch configured {
	case "debug":
		return levelDebug, nil
	case "info":
		return levelInfo, nil
	case "warn", "warning":
		return levelWarn, nil
	case "error":
		return levelError, nil
	case "fatal", "critical":
		return levelFatal, nil
	default:
		return 0, fmt.Errorf("Invalid LOG_LEVEL '%s'", configured)
	}
}

func severityFor(level logLevel) string {
	switch level {
	case levelDebug:
		return "DEBUG"
	case levelInfo:
		return "INFO"
	case levelWarn:
		return "WARNING"
	case levelError:
		return "ERROR"
	case levelFatal:
		return "CRITICAL"
	default:
		return "INFO"
	}
}

type serviceLogger struct {
	service   string
	gatewayID string
	minLevel  logLevel
	stdout    io.Writer
	stderr    io.Writer
	now       func() time.Time
	mu        sync.Mutex
}

func newServiceLogger(service string, env map[string]string, stdout, stderr io.Writer) (*serviceLogger, error) {
	minLevel, err := parseLogLevel(env["LOG_LEVEL"])
	if err != nil {
		return nil, err
	}
	return &serviceLogger{
		service:   service,
		gatewayID: env["GATEWAY_ID"],
		minLevel:  minLevel,
		stdout:    stdout,
		stderr:    stderr,
		now:       time.Now,
	}, nil
}

func (l *serviceLogger) emit(level logLevel, message string, fields map[string]any) {
	if level < l.minLevel {
		return
	}
	record := make(map[string]any, len(fields)+5)
	if l.gatewayID != "" {
		record["gatewayId"] = l.gatewayID
	}
	for k, v := range fields {
		if _, reserved := reservedLogKeys[k]; reserved {
			continue
		}
		record[k] = v
	}
	record["service"] = l.service
	record["severity"] = severityFor(level)
	record["timestamp"] = l.now().UTC().Format("2006-01-02T15:04:05.000Z")
	record["message"] = message

	line, err := json.Marshal(record)
	if err != nil {
		fallback := map[string]any{
			"service":   l.service,
			"severity":  severityFor(level),
			"timestamp": l.now().UTC().Format("2006-01-02T15:04:05.000Z"),
			"message":   message,
		}
		line, _ = json.Marshal(fallback)
	}
	line = append(line, '\n')

	target := l.stdout
	if level >= levelWarn {
		target = l.stderr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = target.Write(line)
}

func (l *serviceLogger) Info(message string, fields map[string]any) {
	l.emit(levelInfo, message, maps.Clone(fields))
}

func (l *serviceLogger) Warn(message string, fields map[string]any) {
	l.emit(levelWarn, message, maps.Clone(fields))
}

func (l *serviceLogger) Error(message string, fields map[string]any) {
	l.emit(levelError, message, maps.Clone(fields))
}
