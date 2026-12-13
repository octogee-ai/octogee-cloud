package logger

import (
	"encoding/json"
	"io"
	"os"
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
)

type Logger struct {
	service string
	level   Level
	mu      sync.Mutex
	out     io.Writer
	errOut  io.Writer
}

func ParseLevel(raw string) Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return LevelDebug
	case "", "info":
		return LevelInfo
	case "warn", "warning":
		return LevelWarn
	case "error", "fatal", "critical":
		return LevelError
	default:
		return LevelInfo
	}
}

func New(service string) *Logger {
	return &Logger{
		service: service,
		level:   ParseLevel(os.Getenv("LOG_LEVEL")),
		out:     os.Stdout,
		errOut:  os.Stderr,
	}
}

func NewWithWriters(service string, level Level, out, errOut io.Writer) *Logger {
	return &Logger{
		service: service,
		level:   level,
		out:     out,
		errOut:  errOut,
	}
}

func (l *Logger) Debug(message string, fields map[string]any) {
	l.emit(LevelDebug, "DEBUG", message, fields)
}

func (l *Logger) Info(message string, fields map[string]any) {
	l.emit(LevelInfo, "INFO", message, fields)
}

func (l *Logger) Warn(message string, fields map[string]any) {
	l.emit(LevelWarn, "WARNING", message, fields)
}

func (l *Logger) Error(message string, fields map[string]any) {
	l.emit(LevelError, "ERROR", message, fields)
}

func (l *Logger) emit(level Level, severity string, message string, fields map[string]any) {
	if l == nil || level < l.level {
		return
	}
	record := make(map[string]any, len(fields)+4)
	for key, value := range fields {
		switch key {
		case "severity", "level", "timestamp", "time", "message", "msg", "service", "pid", "hostname":
			continue
		default:
			record[key] = value
		}
	}
	record["service"] = l.service
	record["severity"] = severity
	record["timestamp"] = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	record["message"] = message
	line, err := json.Marshal(record)
	if err != nil {
		return
	}
	line = append(line, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if level >= LevelWarn {
		if l.errOut != nil {
			_, _ = l.errOut.Write(line)
		}
		return
	}
	if l.out != nil {
		_, _ = l.out.Write(line)
	}
}
