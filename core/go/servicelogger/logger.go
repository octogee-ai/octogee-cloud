package servicelogger

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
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

func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO"
	case LevelWarn:
		return "WARN"
	case LevelError:
		return "ERROR"
	default:
		return "INFO"
	}
}

func ParseLevel(raw string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return LevelDebug, nil
	case "info":
		return LevelInfo, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "error":
		return LevelError, nil
	default:
		return LevelInfo, fmt.Errorf("invalid LOG_LEVEL %q", raw)
	}
}

type Fields = map[string]any

type contextKey struct{}

func WithContext(ctx context.Context, fields Fields) context.Context {
	if len(fields) == 0 {
		return ctx
	}
	merged := Fields{}
	if existing, ok := ctx.Value(contextKey{}).(Fields); ok {
		maps.Copy(merged, existing)
	}
	maps.Copy(merged, fields)
	return context.WithValue(ctx, contextKey{}, merged)
}

func ContextFields(ctx context.Context) Fields {
	if ctx == nil {
		return nil
	}
	existing, ok := ctx.Value(contextKey{}).(Fields)
	if !ok || len(existing) == 0 {
		return nil
	}
	out := make(Fields, len(existing))
	maps.Copy(out, existing)
	return out
}

var reservedKeys = map[string]struct{}{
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

var safeIdentityKeys = [...]string{
	"builderSlug",
	"gatewayId",
	"operationId",
	"sourceGateway",
	"targetGateway",
	"requestId",
}

type Option func(*config)

type config struct {
	debug          bool
	level          *Level
	outWriter      io.Writer
	errWriter      io.Writer
	now            func() time.Time
	getenv         func(string) string
	keepLongTokens *bool
}

func WithDebug(debug bool) Option {
	return func(c *config) {
		c.debug = debug
	}
}

func WithLevel(level Level) Option {
	return func(c *config) {
		c.level = &level
	}
}

func WithWriter(w io.Writer) Option {
	return func(c *config) {
		c.outWriter = w
		c.errWriter = w
	}
}

func WithWriters(outWriter, errWriter io.Writer) Option {
	return func(c *config) {
		c.outWriter = outWriter
		c.errWriter = errWriter
	}
}

func WithClock(now func() time.Time) Option {
	return func(c *config) {
		c.now = now
	}
}

func WithEnvLookup(getenv func(string) string) Option {
	return func(c *config) {
		c.getenv = getenv
	}
}

func WithKeepLongTokens(keep bool) Option {
	return func(c *config) {
		c.keepLongTokens = &keep
	}
}

type Logger struct {
	service  string
	bindings Fields
	cfg      *config
	mu       *sync.Mutex
}

func New(service string, opts ...Option) *Logger {
	cfg := &config{
		outWriter: os.Stdout,
		errWriter: os.Stderr,
		now:       time.Now,
		getenv:    os.Getenv,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	return &Logger{
		service:  service,
		bindings: Fields{},
		cfg:      cfg,
		mu:       &sync.Mutex{},
	}
}

func (l *Logger) Child(fields Fields) *Logger {
	merged := make(Fields, len(l.bindings)+len(fields))
	maps.Copy(merged, l.bindings)
	maps.Copy(merged, fields)
	return &Logger{
		service:  l.service,
		bindings: merged,
		cfg:      l.cfg,
		mu:       l.mu,
	}
}

func (l *Logger) Debug(message string, fields ...Fields) {
	l.emit(context.Background(), LevelDebug, message, mergeFields(fields...))
}

func (l *Logger) Info(message string, fields ...Fields) {
	l.emit(context.Background(), LevelInfo, message, mergeFields(fields...))
}

func (l *Logger) Warn(message string, fields ...Fields) {
	l.emit(context.Background(), LevelWarn, message, mergeFields(fields...))
}

func (l *Logger) Error(message string, fields ...Fields) {
	l.emit(context.Background(), LevelError, message, mergeFields(fields...))
}

func (l *Logger) DebugContext(ctx context.Context, message string, fields ...Fields) {
	l.emit(ctx, LevelDebug, message, mergeFields(fields...))
}

func (l *Logger) InfoContext(ctx context.Context, message string, fields ...Fields) {
	l.emit(ctx, LevelInfo, message, mergeFields(fields...))
}

func (l *Logger) WarnContext(ctx context.Context, message string, fields ...Fields) {
	l.emit(ctx, LevelWarn, message, mergeFields(fields...))
}

func (l *Logger) ErrorContext(ctx context.Context, message string, fields ...Fields) {
	l.emit(ctx, LevelError, message, mergeFields(fields...))
}

func mergeFields(groups ...Fields) Fields {
	if len(groups) == 0 {
		return nil
	}
	if len(groups) == 1 {
		return groups[0]
	}
	merged := Fields{}
	for _, group := range groups {
		maps.Copy(merged, group)
	}
	return merged
}

func (l *Logger) minimumLevel() (Level, error) {
	if l.cfg.level != nil {
		return *l.cfg.level, nil
	}
	if raw := l.cfg.getenv("LOG_LEVEL"); raw != "" {
		return ParseLevel(raw)
	}
	if l.cfg.debug {
		return LevelDebug, nil
	}
	return LevelInfo, nil
}

func (l *Logger) keepLongTokens() bool {
	if l.cfg.keepLongTokens != nil {
		return *l.cfg.keepLongTokens
	}
	return l.cfg.getenv("LOG_KEEP_LONG_IDENTIFIERS") == "true"
}

func (l *Logger) emit(ctx context.Context, level Level, message string, fields Fields) {
	minLevel, err := l.minimumLevel()
	if err != nil {
		panic(err)
	}
	if level < minLevel {
		return
	}

	var contextFields Fields
	if ctx != nil {
		contextFields, _ = ctx.Value(contextKey{}).(Fields)
	}
	record := make(Fields, len(l.bindings)+len(contextFields)+len(fields)+5)
	if gatewayID := l.cfg.getenv("GATEWAY_ID"); gatewayID != "" {
		record["gatewayId"] = gatewayID
	}
	for _, source := range [...]Fields{l.bindings, contextFields, fields} {
		for k, v := range source {
			if _, reserved := reservedKeys[k]; !reserved {
				record[k] = v
			}
		}
	}

	var preserved [len(safeIdentityKeys) + 1]string
	for i, key := range safeIdentityKeys {
		if raw, ok := record[key].(string); ok && isSafeIdentity(raw) {
			preserved[i] = raw
		}
	}
	if migrationID, ok := record["migrationId"].(string); ok && strings.HasPrefix(migrationID, "mig-") && isSafeIdentity(migrationID[len("mig-"):]) {
		preserved[len(safeIdentityKeys)] = migrationID
	}

	keepLong := l.keepLongTokens()
	for k, v := range record {
		if isCredentialField(k) {
			record[k] = redactedText
		} else {
			record[k] = RedactStructuredSecrets(v, keepLong)
		}
	}
	for i, key := range safeIdentityKeys {
		if preserved[i] != "" {
			record[key] = preserved[i]
		}
	}
	if migrationID := preserved[len(safeIdentityKeys)]; migrationID != "" {
		record["migrationId"] = migrationID
	}

	record["timestamp"] = l.cfg.now().UTC().Format("2006-01-02T15:04:05.000Z")
	record["severity"] = level.String()
	record["service"] = l.service
	record["message"] = RedactSecrets(StripVTControlCharacters(message), keepLong)

	line, err := json.Marshal(record)
	if err != nil {
		fallback := map[string]any{
			"timestamp":    l.cfg.now().UTC().Format("2006-01-02T15:04:05.000Z"),
			"severity":     level.String(),
			"service":      l.service,
			"message":      RedactSecrets(StripVTControlCharacters(message), keepLong),
			"marshalError": err.Error(),
		}
		line, _ = json.Marshal(fallback)
	}
	line = append(line, '\n')

	writer := l.cfg.outWriter
	if level >= LevelWarn {
		writer = l.cfg.errWriter
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = writer.Write(line)
}
