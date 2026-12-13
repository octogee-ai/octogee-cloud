package sqlitejournals

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/agentruntimedirs"
)

const (
	v9fsSuperMagic       int64 = 0x01021997
	defaultBusyTimeoutMs int   = 30000
	resultSentinel             = "__OCTOGEE_SQLITE_RESULT__"
)

type Options struct {
	StateDir       string
	ConfigPath     string
	FilesystemType func(string) (int64, error)
	BusyTimeoutMs  *int
}

type Result struct {
	Converted []string
}

func defaultFilesystemType(filename string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(filename, &st); err != nil {
		return 0, err
	}
	return int64(st.Type), nil
}

func canonicalDirectory(filename string) (bool, error) {
	info, err := os.Lstat(filename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("OpenClaw journal preflight requires a canonical directory: %s", filename)
	}
	resolved, err := filepath.EvalSymlinks(filename)
	if err != nil || resolved != filename {
		return false, fmt.Errorf("OpenClaw journal preflight requires a canonical directory: %s", filename)
	}
	return true, nil
}

func agentDirOnly(entry any) any {
	rec, ok := entry.(map[string]any)
	if !ok || rec == nil {
		return entry
	}
	out := map[string]any{
		"id": rec["id"],
	}
	if val, has := rec["agentDir"]; has {
		out["agentDir"] = val
	}
	return out
}

func configuredAgentDirectories(opts Options, absStateDir string) ([]string, error) {
	configPath := opts.ConfigPath
	if configPath == "" {
		configPath = filepath.Join(opts.StateDir, "openclaw.json")
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var config map[string]any
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	if config == nil {
		return nil, nil
	}
	agentsRaw, _ := config["agents"].(map[string]any)
	filteredAgents := map[string]any{}
	if agentsRaw != nil {
		if rawList, hasList := agentsRaw["list"]; hasList {
			if list, ok := rawList.([]any); ok {
				mapped := make([]any, len(list))
				for i, item := range list {
					mapped[i] = agentDirOnly(item)
				}
				filteredAgents["list"] = mapped
			} else {
				filteredAgents["list"] = rawList
			}
		}
		if rawEntries, hasEntries := agentsRaw["entries"]; hasEntries {
			if entries, ok := rawEntries.(map[string]any); ok && entries != nil {
				mapped := make(map[string]any, len(entries))
				for id, item := range entries {
					mapped[id] = agentDirOnly(item)
				}
				filteredAgents["entries"] = mapped
			} else {
				filteredAgents["entries"] = rawEntries
			}
		}
	}
	plan, err := agentruntimedirs.ConfiguredUserPortableStatePlanFromConfig(map[string]any{
		"agents": filteredAgents,
	}, absStateDir)
	if err != nil {
		return nil, err
	}
	return plan.AgentDirs, nil
}

func existingStores(root string, configuredDirs []string) ([]string, error) {
	var candidates []string
	stateDir := filepath.Join(root, "state")
	ok, err := canonicalDirectory(stateDir)
	if err != nil {
		return nil, err
	}
	if ok {
		candidates = append(candidates,
			filepath.Join(stateDir, "openclaw.sqlite"),
			filepath.Join(stateDir, "openclaw-quarantine.sqlite"),
		)
	}
	agentsDir := filepath.Join(root, "agents")
	ok, err = canonicalDirectory(agentsDir)
	if err != nil {
		return nil, err
	}
	if ok {
		entries, err := os.ReadDir(agentsDir)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		sort.Strings(names)
		for _, name := range names {
			directory := filepath.Join(agentsDir, name)
			info, err := os.Lstat(directory)
			if err != nil {
				return nil, err
			}
			if info.Mode().IsRegular() {
				continue
			}
			dirOK, err := canonicalDirectory(directory)
			if err != nil {
				return nil, err
			}
			if !dirOK {
				continue
			}
			agentDir := filepath.Join(directory, "agent")
			agentOK, err := canonicalDirectory(agentDir)
			if err != nil {
				return nil, err
			}
			if agentOK {
				candidates = append(candidates, filepath.Join(agentDir, "openclaw-agent.sqlite"))
			}
		}
	}
	for _, relative := range configuredDirs {
		directory := filepath.Join(root, filepath.FromSlash(relative))
		dirOK, err := canonicalDirectory(directory)
		if err != nil {
			return nil, err
		}
		if dirOK {
			candidates = append(candidates, filepath.Join(directory, "openclaw-agent.sqlite"))
		}
	}
	seen := make(map[string]struct{}, len(candidates))
	var existing []string
	for _, filename := range candidates {
		if _, dup := seen[filename]; dup {
			continue
		}
		seen[filename] = struct{}{}
		info, err := os.Lstat(filename)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("OpenClaw journal preflight requires a canonical regular file: %s", filename)
		}
		resolved, err := filepath.EvalSymlinks(filename)
		if err != nil || resolved != filename {
			return nil, fmt.Errorf("OpenClaw journal preflight requires a canonical regular file: %s", filename)
		}
		existing = append(existing, filename)
	}
	return existing, nil
}

func requireCanonicalSidecars(filename string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		sidecar := filename + suffix
		info, err := os.Lstat(sidecar)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("OpenClaw journal preflight requires a canonical regular sidecar: %s", sidecar)
		}
		resolved, err := filepath.EvalSymlinks(sidecar)
		if err != nil || resolved != sidecar {
			return fmt.Errorf("OpenClaw journal preflight requires a canonical regular sidecar: %s", sidecar)
		}
	}
	return nil
}

func runSqliteQuery(filename string, timeout int, pragmaSQL string) ([]string, error) {
	uri := (&url.URL{
		Scheme:   "file",
		Path:     filename,
		RawQuery: "mode=rw",
	}).String()
	sql := fmt.Sprintf("PRAGMA trusted_schema = OFF; PRAGMA busy_timeout = %s; SELECT '%s'; %s", strconv.Itoa(timeout), resultSentinel, pragmaSQL)
	cmd := exec.Command("sqlite3", "-bail", "-batch", "-noheader", "-init", "/dev/null", "--", uri, sql)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText == "" {
			errText = err.Error()
		}
		return nil, errors.New(errText)
	}
	rawLines := strings.Split(strings.TrimRight(stdout.String(), "\r\n"), "\n")
	sentinelIdx := -1
	for i, line := range rawLines {
		if strings.TrimRight(line, "\r") == resultSentinel {
			sentinelIdx = i
			break
		}
	}
	if sentinelIdx < 0 {
		return nil, fmt.Errorf("unexpected sqlite3 output for %s", filename)
	}
	var rows []string
	for _, line := range rawLines[sentinelIdx+1:] {
		cleaned := strings.TrimRight(line, "\r")
		if cleaned != "" {
			rows = append(rows, cleaned)
		}
	}
	return rows, nil
}

func convertWalStore(filename string, timeout int) (bool, error) {
	if err := requireCanonicalSidecars(filename); err != nil {
		return false, err
	}
	modeRows, err := runSqliteQuery(filename, timeout, "PRAGMA journal_mode;")
	if err != nil {
		return false, fmt.Errorf("OpenClaw journal preflight failed for %s: %w", filename, err)
	}
	if len(modeRows) != 1 || modeRows[0] != "wal" {
		return false, nil
	}
	integrityRows, err := runSqliteQuery(filename, timeout, "PRAGMA integrity_check;")
	if err != nil {
		return false, fmt.Errorf("OpenClaw journal preflight failed for %s: %w", filename, err)
	}
	if len(integrityRows) != 1 || integrityRows[0] != "ok" {
		return false, fmt.Errorf("OpenClaw journal preflight failed for %s: OpenClaw database integrity check failed", filename)
	}
	deleteRows, err := runSqliteQuery(filename, timeout, "PRAGMA journal_mode = DELETE;")
	if err != nil {
		return false, fmt.Errorf("OpenClaw journal preflight failed for %s: %w", filename, err)
	}
	if len(deleteRows) != 1 || deleteRows[0] != "delete" {
		return false, fmt.Errorf("OpenClaw journal preflight failed for %s: OpenClaw database retained journal mode %s", filename, strings.Join(deleteRows, ","))
	}
	return true, nil
}

func Prepare(opts Options) (Result, error) {
	absStateDir, err := filepath.Abs(opts.StateDir)
	if err != nil {
		return Result{}, err
	}
	root, err := filepath.EvalSymlinks(absStateDir)
	if err != nil {
		return Result{}, err
	}
	fsType := opts.FilesystemType
	if fsType == nil {
		fsType = defaultFilesystemType
	}
	timeout := defaultBusyTimeoutMs
	if opts.BusyTimeoutMs != nil {
		if *opts.BusyTimeoutMs < 0 {
			return Result{}, errors.New("Invalid OpenClaw journal busy timeout")
		}
		timeout = *opts.BusyTimeoutMs
	}
	configuredDirs, err := configuredAgentDirectories(opts, absStateDir)
	if err != nil {
		return Result{}, err
	}
	stores, err := existingStores(root, configuredDirs)
	if err != nil {
		return Result{}, err
	}
	var converted []string
	for _, filename := range stores {
		kind, err := fsType(filename)
		if err != nil {
			return Result{}, err
		}
		if kind != v9fsSuperMagic {
			continue
		}
		didConvert, err := convertWalStore(filename, timeout)
		if err != nil {
			return Result{}, err
		}
		if didConvert {
			converted = append(converted, filename)
		}
	}
	return Result{Converted: converted}, nil
}

func RunWithIO(lookup func(string) string, stderr io.Writer) int {
	if lookup == nil {
		lookup = os.Getenv
	}
	stateDir := lookup("OPENCLAW_STATE_DIR")
	if stateDir == "" {
		stateDir = lookup("OPENCLAW_DIR")
	}
	if stateDir == "" {
		stateDir = "/home/node/.openclaw"
	}
	result, err := Prepare(Options{
		StateDir:   stateDir,
		ConfigPath: lookup("OPENCLAW_CONFIG_PATH"),
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err.Error())
		return 1
	}
	_, _ = fmt.Fprintf(stderr, "[openclaw-journal] prepared %d existing WAL store(s) for 9p storage\n", len(result.Converted))
	return 0
}

func Run(args []string) int {
	return RunWithIO(os.Getenv, os.Stderr)
}
