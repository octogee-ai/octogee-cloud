package sqlitecli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultBusyTimeoutMs = 30000
	resultSentinel       = "__OCTOGEE_SQLITE_RESULT__"
	jsonSentinelLine     = `[{"__s":"` + resultSentinel + `"}]`
)

var sqliteMagicHeader = []byte("SQLite format 3\x00")

type Options struct {
	ReadOnly      bool
	Create        bool
	BusyTimeoutMs *int
	LookupEnv     func(string) string
}

func TextLiteral(s string) string {
	if !strings.ContainsAny(s, "\x00\r\n") {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	var parts []string
	start := 0
	for i := 0; i < len(s); i++ {
		var ctrl string
		switch s[i] {
		case 0:
			ctrl = "char(0)"
		case '\n':
			ctrl = "char(10)"
		case '\r':
			ctrl = "char(13)"
		default:
			continue
		}
		if i > start {
			parts = append(parts, "'"+strings.ReplaceAll(s[start:i], "'", "''")+"'")
		}
		parts = append(parts, ctrl)
		start = i + 1
	}
	if start < len(s) {
		parts = append(parts, "'"+strings.ReplaceAll(s[start:], "'", "''")+"'")
	}
	return "(" + strings.Join(parts, " || ") + ")"
}

func QuoteIdentifier(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func IsBusyError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "database is locked") ||
		strings.Contains(lower, "database table is locked") ||
		strings.Contains(lower, "sqlite_busy")
}

func resolveBinary(lookup func(string) string) string {
	if lookup == nil {
		lookup = os.Getenv
	}
	if pathVal := lookup("PATH"); pathVal != "" {
		for _, dir := range filepath.SplitList(pathVal) {
			if dir == "" {
				continue
			}
			candidate := filepath.Join(dir, "sqlite3")
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return candidate
			}
		}
	}
	for _, candidate := range []string{"/usr/bin/sqlite3", "/usr/local/bin/sqlite3"} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate
		}
	}
	return "sqlite3"
}

func buildEnv(lookup func(string) string) []string {
	if lookup == nil {
		lookup = os.Getenv
	}
	pathVal := lookup("PATH")
	var envList []string
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if ok && k != "PATH" {
			envList = append(envList, entry)
		}
	}
	if pathVal != "" {
		envList = append(envList, "PATH="+pathVal)
	}
	return envList
}

func fileURI(absPath, mode string) string {
	return (&url.URL{
		Scheme:   "file",
		Path:     absPath,
		RawQuery: "mode=" + mode,
	}).String()
}

func isWALHeaderWithoutShm(absPath string) bool {
	if _, err := os.Stat(absPath + "-shm"); err == nil {
		return false
	}
	f, err := os.Open(absPath)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var hdr [20]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false
	}
	if !bytes.Equal(hdr[:16], sqliteMagicHeader) {
		return false
	}
	if hdr[18] != 2 && hdr[19] != 2 {
		return false
	}
	return true
}

func busyTimeout(opts Options) int {
	if opts.BusyTimeoutMs != nil {
		return *opts.BusyTimeoutMs
	}
	return DefaultBusyTimeoutMs
}

func runRaw(ctx context.Context, bin string, env []string, args []string, stdin string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return nil, errors.New(detail)
	}
	return stdout.Bytes(), nil
}

func runWithMode(ctx context.Context, dbPath string, jsonMode bool, sqlBody string, opts Options) ([]byte, error) {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	bin := resolveBinary(opts.LookupEnv)
	env := buildEnv(opts.LookupEnv)
	timeout := strconv.Itoa(busyTimeout(opts))

	buildArgs := func(mode string) []string {
		args := []string{"-bail", "-batch"}
		if jsonMode {
			args = append(args, "-json")
		}
		args = append(args, "-init", "/dev/null", "--", fileURI(absPath, mode))
		return args
	}

	buildInput := func(queryOnly bool) string {
		var sb strings.Builder
		sb.WriteString("PRAGMA trusted_schema = OFF;\n")
		if queryOnly {
			sb.WriteString("PRAGMA query_only = ON;\n")
		}
		sb.WriteString("PRAGMA busy_timeout = ")
		sb.WriteString(timeout)
		sb.WriteString(";\n")
		if jsonMode {
			sb.WriteString("SELECT '")
			sb.WriteString(resultSentinel)
			sb.WriteString("' AS __s;\n")
		}
		sb.WriteString(sqlBody)
		if !strings.HasSuffix(strings.TrimSpace(sqlBody), ";") {
			sb.WriteString(";")
		}
		sb.WriteString("\n")
		return sb.String()
	}

	if opts.ReadOnly {
		out, err := runRaw(ctx, bin, env, buildArgs("ro"), buildInput(true))
		if err == nil {
			return out, nil
		}
		if isWALHeaderWithoutShm(absPath) {
			return runRaw(ctx, bin, env, buildArgs("rw"), buildInput(true))
		}
		return nil, err
	}

	mode := "rw"
	if opts.Create {
		mode = "rwc"
	}
	return runRaw(ctx, bin, env, buildArgs(mode), buildInput(false))
}

func extractJSONPayload(raw []byte) ([]byte, error) {
	text := string(raw)
	idx := strings.Index(text, jsonSentinelLine)
	if idx < 0 {
		return nil, errors.New("unexpected sqlite3 JSON output")
	}
	after := strings.TrimSpace(text[idx+len(jsonSentinelLine):])
	if after == "" {
		return nil, nil
	}
	return []byte(after), nil
}

func QueryJSON[T any](ctx context.Context, dbPath, querySQL string, opts Options) ([]T, error) {
	raw, err := runWithMode(ctx, dbPath, true, querySQL, opts)
	if err != nil {
		return nil, err
	}
	payload, err := extractJSONPayload(raw)
	if err != nil {
		return nil, err
	}
	if len(payload) == 0 {
		return []T{}, nil
	}
	var rows []T
	if err := json.Unmarshal(payload, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func QueryRows(ctx context.Context, dbPath, querySQL string, opts Options) ([]map[string]any, error) {
	return QueryJSON[map[string]any](ctx, dbPath, querySQL, opts)
}

func Exec(ctx context.Context, dbPath, execSQL string, opts Options) error {
	opts.ReadOnly = false
	_, err := runWithMode(ctx, dbPath, false, execSQL, opts)
	return err
}

func Backup(ctx context.Context, sourcePath, targetPath string, busyTimeoutMs int, lookup func(string) string) error {
	absSource, err := filepath.Abs(sourcePath)
	if err != nil {
		return err
	}
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return err
	}
	if strings.ContainsAny(absTarget, "\x00\r\n\"") {
		return errors.New("invalid backup target path")
	}
	bin := resolveBinary(lookup)
	env := buildEnv(lookup)
	stdin := fmt.Sprintf(".timeout %d\n.backup \"%s\"\n", busyTimeoutMs, strings.ReplaceAll(absTarget, `\`, `\\`))

	argsRO := []string{"-bail", "-batch", "-init", "/dev/null", "--", fileURI(absSource, "ro")}
	if _, err := runRaw(ctx, bin, env, argsRO, stdin); err == nil {
		return nil
	} else if isWALHeaderWithoutShm(absSource) {
		argsRW := []string{"-bail", "-batch", "-init", "/dev/null", "--", fileURI(absSource, "rw")}
		_, rwErr := runRaw(ctx, bin, env, argsRW, stdin)
		return rwErr
	} else {
		return err
	}
}

func TableExists(ctx context.Context, dbPath, tableName string, opts Options) (bool, error) {
	opts.ReadOnly = true
	rows, err := QueryRows(
		ctx,
		dbPath,
		"SELECT 1 AS ok FROM sqlite_master WHERE type = 'table' AND name = "+TextLiteral(tableName)+" LIMIT 1",
		opts,
	)
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

func TableColumns(ctx context.Context, dbPath, tableName string, opts Options) ([]string, error) {
	opts.ReadOnly = true
	type colInfo struct {
		Name string `json:"name"`
	}
	rows, err := QueryJSON[colInfo](
		ctx,
		dbPath,
		"PRAGMA table_info("+QuoteIdentifier(tableName)+")",
		opts,
	)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out, nil
}
