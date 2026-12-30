package provisioner

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type UsageCostBreakdown struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
}

type UsageData struct {
	Input         float64            `json:"input"`
	Output        float64            `json:"output"`
	CacheRead     float64            `json:"cacheRead"`
	CacheWrite    float64            `json:"cacheWrite"`
	TotalTokens   float64            `json:"totalTokens"`
	CostUSD       float64            `json:"costUsd"`
	Model         string             `json:"model"`
	CostBreakdown UsageCostBreakdown `json:"costBreakdown"`
}

type UsageEvent struct {
	AgentID  string
	Role     string
	AgentDir string
	FilePath string
	Usage    UsageData
}

func ExtractRole(agentID string) string {
	for _, role := range []string{"coach"} {
		if strings.HasSuffix(agentID, "-"+role) {
			return role
		}
	}
	return "coach"
}

func ParseLineForUsage(line string) (*UsageData, bool) {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(line), &parsed); err != nil || parsed == nil {
		return nil, false
	}
	if t, _ := parsed["type"].(string); t != "message" {
		return nil, false
	}
	msg, ok := parsed["message"].(map[string]any)
	if !ok || msg == nil {
		return nil, false
	}
	if role, _ := msg["role"].(string); role != "assistant" {
		return nil, false
	}
	usage, ok := msg["usage"].(map[string]any)
	if !ok || usage == nil {
		return nil, false
	}
	cost, _ := usage["cost"].(map[string]any)
	if cost == nil {
		cost = map[string]any{}
	}
	model, _ := msg["model"].(string)
	if model == "" {
		model = "unknown"
	}
	return &UsageData{
		Input:       numberOrZero(usage["input"]),
		Output:      numberOrZero(usage["output"]),
		CacheRead:   numberOrZero(usage["cacheRead"]),
		CacheWrite:  numberOrZero(usage["cacheWrite"]),
		TotalTokens: numberOrZero(usage["totalTokens"]),
		CostUSD:     numberOrZero(cost["total"]),
		Model:       model,
		CostBreakdown: UsageCostBreakdown{
			Input:      numberOrZero(cost["input"]),
			Output:     numberOrZero(cost["output"]),
			CacheRead:  numberOrZero(cost["cacheRead"]),
			CacheWrite: numberOrZero(cost["cacheWrite"]),
		},
	}, true
}

func numberOrZero(v any) float64 {
	if n, ok := jsonNumberFloat(v); ok {
		return n
	}
	return 0
}

func FindSessionFiles(agentsDir, agentPrefix string) []string {
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, agentPrefix) {
			continue
		}
		sessionsDir := filepath.Join(agentsDir, name, "sessions")
		sEntries, err := os.ReadDir(sessionsDir)
		if err != nil {
			continue
		}
		sort.Slice(sEntries, func(i, j int) bool { return sEntries[i].Name() < sEntries[j].Name() })
		for _, sf := range sEntries {
			sfName := sf.Name()
			if strings.HasSuffix(sfName, ".jsonl") && !strings.HasSuffix(sfName, ".lock") {
				files = append(files, filepath.Join(sessionsDir, sfName))
			}
		}
	}
	return files
}

type watchedUsageFile struct {
	path     string
	position int64
	agentID  string
	role     string
}

type UsageEventTailerOptions struct {
	AgentPrefix  string
	AgentsDir    string
	Submit       func(context.Context, UsageEvent) error
	Log          func(string)
	GatewayID    string
	PollInterval time.Duration
}

type UsageEventTailer struct {
	opts              UsageEventTailerOptions
	mu                sync.Mutex
	watched           map[string]*watchedUsageFile
	lastPollFileCount int
	hasPolled         bool
}

func NewUsageEventTailer(opts UsageEventTailerOptions) *UsageEventTailer {
	if opts.GatewayID == "" {
		opts.GatewayID = "local"
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 30 * time.Second
	}
	if opts.Log == nil {
		opts.Log = func(string) {}
	}
	return &UsageEventTailer{
		opts:    opts,
		watched: make(map[string]*watchedUsageFile),
	}
}

func (u *UsageEventTailer) PollOnce(ctx context.Context) {
	pollFiles := FindSessionFiles(u.opts.AgentsDir, u.opts.AgentPrefix)
	if len(pollFiles) > 0 && (!u.hasPolled || len(pollFiles) != u.lastPollFileCount) {
		u.opts.Log(fmt.Sprintf("usage-poll: tracking %d session files", len(pollFiles)))
	}
	u.lastPollFileCount = len(pollFiles)
	u.hasPolled = true
	for _, filePath := range pollFiles {
		if ctx.Err() != nil {
			return
		}
		if err := u.processFile(ctx, filePath); err != nil {
			u.opts.Log(fmt.Sprintf("usage: error processing %s: %v", filePath, err))
		}
	}
}

func agentIdentityFromSessionPath(filePath string) (agentID, agentDir, role string) {
	clean := filepath.Clean(filePath)
	parts := strings.Split(clean, string(filepath.Separator))
	agentIdx := -1
	for i, part := range parts {
		if part == "agents" && i+1 < len(parts) {
			agentIdx = i + 1
			break
		}
	}
	agentID = "unknown"
	if agentIdx >= 0 {
		agentID = parts[agentIdx]
		agentDir = strings.Join(parts[:agentIdx+1], string(filepath.Separator))
		if strings.HasPrefix(clean, string(filepath.Separator)) && !strings.HasPrefix(agentDir, string(filepath.Separator)) {
			agentDir = string(filepath.Separator) + agentDir
		}
	}
	role = ExtractRole(agentID)
	return agentID, agentDir, role
}

func (u *UsageEventTailer) processFile(ctx context.Context, filePath string) error {
	agentID, agentDir, role := agentIdentityFromSessionPath(filePath)
	stats, err := os.Stat(filePath)
	if err != nil {
		return err
	}
	u.mu.Lock()
	watched, exists := u.watched[filePath]
	if !exists {
		u.watched[filePath] = &watchedUsageFile{
			path:     filePath,
			position: stats.Size(),
			agentID:  agentID,
			role:     role,
		}
		u.mu.Unlock()
		u.opts.Log(fmt.Sprintf("usage: watching %s (%s)", agentID, filepath.Base(filePath)))
		return nil
	}
	startPos := watched.position
	u.mu.Unlock()

	if stats.Size() <= startPos {
		return nil
	}
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(startPos, io.SeekStart); err != nil {
		return err
	}
	limitReader := io.LimitReader(f, stats.Size()-startPos)
	scanner := bufio.NewScanner(limitReader)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		usage, ok := ParseLineForUsage(line)
		if ok && u.opts.Submit != nil {
			if err := u.opts.Submit(ctx, UsageEvent{
				AgentID:  agentID,
				Role:     role,
				AgentDir: agentDir,
				FilePath: filePath,
				Usage:    *usage,
			}); err != nil {
				return err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	u.mu.Lock()
	watched.position = stats.Size()
	u.mu.Unlock()
	return nil
}

func StartUsageEventTailer(ctx context.Context, opts UsageEventTailerOptions) func() {
	tailer := NewUsageEventTailer(opts)
	tailer.opts.Log(fmt.Sprintf("usage-tracker: starting - agents dir: %s, prefix: %s, gateway: %s", tailer.opts.AgentsDir, tailer.opts.AgentPrefix, tailer.opts.GatewayID))
	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tailer.PollOnce(runCtx)
		ticker := time.NewTicker(tailer.opts.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				tailer.PollOnce(runCtx)
			}
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

type OpenClawBuildInfo struct {
	Version string
	Commit  string
}

func readJSONBuildMetadata(filePath string) (version, commit string) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return "", ""
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return "", ""
	}
	if v, ok := doc["version"].(string); ok {
		version = strings.TrimSpace(v)
	}
	if version == "" {
		if v, ok := doc["openclawVersion"].(string); ok {
			version = strings.TrimSpace(v)
		}
	}
	if c, ok := doc["commit"].(string); ok {
		commit = strings.TrimSpace(c)
	}
	return version, commit
}

// OpenClawBuildInfoOptions configures on-disk build metadata lookup.
// When BuildMetadataPaths is nil, standard OpenClaw install locations are checked.
type OpenClawBuildInfoOptions struct {
	BinaryPath         string
	LookupEnv          func(string) string
	BuildMetadataPaths []string
}

// ReadFastOpenClawBuildInfo resolves OpenClaw version and commit from env vars
// and on-disk build-info.json / package.json metadata without spawning a subprocess.
func ReadFastOpenClawBuildInfo(binaryPath string, lookup func(string) string) OpenClawBuildInfo {
	return ReadFastOpenClawBuildInfoWithOptions(OpenClawBuildInfoOptions{
		BinaryPath: binaryPath,
		LookupEnv:  lookup,
	})
}

// ReadFastOpenClawBuildInfoWithOptions resolves OpenClaw version and commit using
// the configured metadata candidate paths when non-nil.
func ReadFastOpenClawBuildInfoWithOptions(opts OpenClawBuildInfoOptions) OpenClawBuildInfo {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	info := OpenClawBuildInfo{
		Version: strings.TrimSpace(lookup("OPENCLAW_VERSION")),
		Commit:  strings.TrimSpace(lookup("OPENCLAW_FORK_SHA")),
	}
	if info.Version != "" && info.Commit != "" {
		return info
	}

	var candidates []string
	if opts.BuildMetadataPaths != nil {
		candidates = append(candidates, opts.BuildMetadataPaths...)
	} else {
		candidates = []string{
			"/opt/openclaw-aot/runtime/dist/build-info.json",
			"/opt/openclaw-aot/dist/build-info.json",
		}
		if strings.TrimSpace(opts.BinaryPath) != "" {
			resolved := opts.BinaryPath
			if realPath, err := filepath.EvalSymlinks(opts.BinaryPath); err == nil && realPath != "" {
				resolved = realPath
			}
			dir := filepath.Dir(resolved)
			candidates = append(candidates,
				filepath.Join(dir, "runtime", "dist", "build-info.json"),
				filepath.Join(dir, "dist", "build-info.json"),
				filepath.Join(dir, "package.json"),
			)
		}
		candidates = append(candidates,
			"/usr/local/lib/node_modules/openclaw/dist/build-info.json",
			"/usr/local/lib/node_modules/openclaw/package.json",
		)
	}

	seen := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if _, dup := seen[candidate]; dup {
			continue
		}
		seen[candidate] = struct{}{}
		v, c := readJSONBuildMetadata(candidate)
		if info.Version == "" && v != "" {
			info.Version = v
		}
		if info.Commit == "" && c != "" {
			info.Commit = c
		}
		if info.Version != "" && info.Commit != "" {
			break
		}
	}
	return info
}

func ProbeOpenClawVersion(binaryPath string) string {
	if strings.TrimSpace(binaryPath) == "" {
		binaryPath = "/usr/local/bin/openclaw"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binaryPath, "--version").Output()
	if err != nil {
		return "unknown"
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return "unknown"
	}
	return trimmed
}
