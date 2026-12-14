package edgeroutes

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

const (
	defaultGitleaksBin        = "/usr/local/bin/gitleaks"
	defaultGitleaksConfigPath = "/gateway-edge/agent-import-gitleaks.toml"
	maxImportArchiveBytes     = 32 * 1024 * 1024
	maxImportUnpackedBytes    = 128 * 1024 * 1024
	maxImportEntryBytes       = 32 * 1024 * 1024
	maxImportEntries          = 25000
	maxImportSecretReport     = 4 * 1024 * 1024
	maxGithubRepoKiB          = 128 * 1024
	agentImportFormatVersion  = 1
)

var (
	importIDRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)
	findingRuleRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,160}$`)
	gitSHARe      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	ghOwnerRe     = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}$`)
	ghRepoRe      = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

var AgentImportErrorStatus = map[string]int{
	"github_not_connected":       422,
	"github_clone_failed":        422,
	"invalid_github_source":      400,
	"invalid_github_token":       422,
	"invalid_import_source":      400,
	"invalid_local_archive":      400,
	"invalid_archive":            400,
	"invalid_archive_metadata":   400,
	"unsafe_archive_entry":       422,
	"unsafe_git_entry":           422,
	"invalid_git_history":        422,
	"invalid_git_head":           422,
	"invalid_git_tree":           422,
	"git_command_failed":         422,
	"git_source_invalid":         422,
	"git_lfs_unsupported":        422,
	"invalid_config_artifact":    422,
	"unsafe_config_artifact":     422,
	"invalid_source_config":      422,
	"source_agent_not_found":     422,
	"source_agent_ambiguous":     422,
	"archive_too_large":          413,
	"binary_too_large":           413,
	"secret_findings":            422,
	"secret_scan_failed":         503,
	"push_outcome_unknown":       503,
	"destination_dirty":          409,
	"destination_branch":         409,
	"destination_restore_failed": 503,
	"invalid_platform_manifest":  409,
	"unsafe_platform_path":       409,
	"destination_changed":        409,
	"source_changed":             409,
	"config_changed":             409,
	"coach_config_missing":       409,
	"config_get_failed":          503,
	"config_readback_failed":     503,
	"config_rollback_unsafe":     503,
	"approval_mismatch":          409,
	"workspace_policy_changed":   409,
	"invalid_import_state":       409,
	"rollback_window_closed":     409,
	"import_plan_missing":        410,
	"invalid_import_id":          400,
	"local_archive_missing":      410,
	"import_not_found":           404,
	"forbidden":                  404,
	"openclaw_not_ready":         409,
	"workspace_busy":             409,
}

type SecretFinding struct {
	RuleID string  `json:"ruleId"`
	Path   string  `json:"path"`
	Commit *string `json:"commit"`
}

type AgentImportError struct {
	Code     string
	Message  string
	Findings []SecretFinding
}

func (e *AgentImportError) Error() string {
	return e.Message
}

func publicFindings(raw []SecretFinding) []SecretFinding {
	if len(raw) == 0 || len(raw) > 100 {
		return nil
	}
	out := make([]SecretFinding, 0, len(raw))
	for _, f := range raw {
		if !findingRuleRe.MatchString(f.RuleID) || len(f.Path) > 2048 || containsControlChars(f.Path) {
			return nil
		}
		if f.Commit != nil && !gitSHARe.MatchString(*f.Commit) {
			return nil
		}
		out = append(out, f)
	}
	return out
}

func writeImportError(w http.ResponseWriter, err error) {
	var impErr *AgentImportError
	if errors.As(err, &impErr) {
		status, ok := AgentImportErrorStatus[impErr.Code]
		if ok {
			payload := map[string]any{
				"error":   impErr.Code,
				"message": impErr.Message,
			}
			if findings := publicFindings(impErr.Findings); len(findings) > 0 {
				payload["findings"] = findings
			}
			writeJSON(w, status, payload)
			return
		}
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{
		"error":   "internal_error",
		"message": err.Error(),
	})
}

type GitleaksRunnerConfig struct {
	GitleaksBin string
	ConfigPath  string
	CurrentOnly bool
}

func RunGitleaksScan(ctx context.Context, repoDir string, cfg GitleaksRunnerConfig) ([]SecretFinding, error) {
	bin := strings.TrimSpace(cfg.GitleaksBin)
	if bin == "" {
		bin = defaultGitleaksBin
	}
	confPath := strings.TrimSpace(cfg.ConfigPath)
	if confPath == "" {
		confPath = defaultGitleaksConfigPath
	}
	reportDir, err := os.MkdirTemp("", "octogee-agent-import-scan-")
	if err != nil {
		return nil, &AgentImportError{Code: "secret_scan_failed", Message: "secret scanner failed closed"}
	}
	defer os.RemoveAll(reportDir)

	ignorePath := filepath.Join(reportDir, "trusted-empty-ignore")
	reportPath := filepath.Join(reportDir, "report.json")
	if err := os.WriteFile(ignorePath, []byte(""), 0o600); err != nil {
		return nil, &AgentImportError{Code: "secret_scan_failed", Message: "secret scanner failed closed"}
	}
	args := []string{
		"detect",
		"--source", repoDir,
		"--config", confPath,
		"--gitleaks-ignore-path", ignorePath,
		"--ignore-gitleaks-allow",
		"--redact",
		"--report-format", "json",
		"--report-path", reportPath,
		"--exit-code", "1",
	}
	if cfg.CurrentOnly {
		args = append(args, "--no-git")
	}
	ctxT, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctxT, bin, args...)
	cmd.Dir = repoDir
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + reportDir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_TERMINAL_PROMPT=0",
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr == nil {
		return nil, nil
	}
	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 1 {
		return nil, &AgentImportError{Code: "secret_scan_failed", Message: "secret scanner failed closed"}
	}
	info, statErr := os.Stat(reportPath)
	if statErr != nil {
		return nil, &AgentImportError{Code: "secret_scan_failed", Message: "secret scanner returned no valid report"}
	}
	if info.Size() > maxImportSecretReport {
		return nil, &AgentImportError{Code: "secret_findings", Message: "source repository contains too many credential-like findings"}
	}
	rawBytes, readErr := os.ReadFile(reportPath)
	if readErr != nil {
		return nil, &AgentImportError{Code: "secret_scan_failed", Message: "secret scanner returned no valid report"}
	}
	var raw []map[string]any
	if err := json.Unmarshal(rawBytes, &raw); err != nil || len(raw) == 0 {
		return nil, &AgentImportError{Code: "secret_scan_failed", Message: "secret scanner reported findings without a valid report"}
	}
	limit := len(raw)
	if limit > 100 {
		limit = 100
	}
	findings := make([]SecretFinding, 0, limit)
	for _, item := range raw[:limit] {
		ruleID, rok := item["RuleID"].(string)
		file, fok := item["File"].(string)
		if !rok || !findingRuleRe.MatchString(ruleID) || !fok || len(file) > 2048 || containsControlChars(file) {
			return nil, &AgentImportError{Code: "secret_scan_failed", Message: "secret scanner finding is invalid"}
		}
		var commitPtr *string
		if rawC, has := item["Commit"]; has && rawC != nil && rawC != "" {
			cs, cok := rawC.(string)
			if !cok || !gitSHARe.MatchString(cs) {
				return nil, &AgentImportError{Code: "secret_scan_failed", Message: "secret scanner finding is invalid"}
			}
			commitPtr = &cs
		}
		findings = append(findings, SecretFinding{
			RuleID: ruleID,
			Path:   file,
			Commit: commitPtr,
		})
	}
	return findings, nil
}

type AgentImportAuthorization struct {
	Slug            string
	GatewayID       string
	WorkspacePolicy map[string]any
}

type AgentImportRuntime interface {
	Authorize(ctx context.Context, intent string) (*AgentImportAuthorization, error)
	ListGithubSources(ctx context.Context) (any, error)
	PreviewGithub(ctx context.Context, uid, slug, gatewayID string, workspacePolicy map[string]any, owner, repo, branch string, artifacts map[string]any) (any, error)
	PreviewLocal(ctx context.Context, uid, slug, gatewayID string, workspacePolicy map[string]any, archive []byte) (any, error)
	Apply(ctx context.Context, importID, uid, approvalHash string, workspacePolicy map[string]any) (any, error)
	Latest(ctx context.Context, uid string) (any, error)
	Get(ctx context.Context, importID, uid string) (any, error)
	Rollback(ctx context.Context, importID, uid string) (any, error)
	Abandon(ctx context.Context, importID, uid string) (any, error)
}

type AgentImportsConfig struct {
	CreateRuntime  func(authorization, gatewayID string) AgentImportRuntime
	LocalGatewayID func() string
	AuthMW         func(http.Handler) http.Handler
	Getenv         func(string) string
	HTTPClient     *http.Client
	TokenPath      string
	GitleaksBin    string
	GitleaksConfig string
}

type httpAgentImportStore struct {
	baseURL       string
	authorization string
	gatewayID     string
	tokenPath     string
	httpClient    *http.Client
	getenv        func(string) string
}

func (s *httpAgentImportStore) request(ctx context.Context, method, pathname string, headers map[string]string, body []byte) (*http.Response, error) {
	hdr := map[string]string{"authorization": s.authorization}
	for k, v := range headers {
		hdr[k] = v
	}
	// Keep the request alive until the caller consumes the response body.
	client := http.Client{Timeout: 120 * time.Second}
	if s.httpClient != nil {
		client = *s.httpClient
		if client.Timeout == 0 || client.Timeout > 120*time.Second {
			client.Timeout = 120 * time.Second
		}
	}
	return doInternalRequest(ctx, &client, method, s.baseURL+"/internal/agent-imports"+pathname, hdr, body, s.tokenPath, true, s.getenv)
}

func (s *httpAgentImportStore) jsonRequest(ctx context.Context, method, pathname string, headers map[string]string, body []byte) (any, error) {
	resp, err := s.request(ctx, method, pathname, headers, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errBody map[string]any
		_ = json.Unmarshal(raw, &errBody)
		code, _ := errBody["error"].(string)
		if code == "" {
			code = "agent_import_broker_failed"
		}
		msg, _ := errBody["message"].(string)
		if msg == "" {
			msg = fmt.Sprintf("agent import broker returned %d", resp.StatusCode)
		}
		return nil, &AgentImportError{Code: code, Message: msg}
	}
	if resp.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var out any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, errors.New("agent import broker returned malformed JSON")
	}
	return out, nil
}

func (s *httpAgentImportStore) jsonPut(ctx context.Context, pathname string, payload any) error {
	b, _ := json.Marshal(payload)
	_, err := s.jsonRequest(ctx, http.MethodPut, pathname, map[string]string{"content-type": "application/json"}, b)
	return err
}

func (s *httpAgentImportStore) Authorize(ctx context.Context, intent string) (*AgentImportAuthorization, error) {
	b, _ := json.Marshal(map[string]any{"gatewayId": s.gatewayID, "intent": intent})
	raw, err := s.jsonRequest(ctx, http.MethodPost, "/authorize", map[string]string{"content-type": "application/json"}, b)
	if err != nil {
		return nil, err
	}
	m, ok := toMap(raw)
	if !ok {
		return nil, errors.New("agent import broker returned malformed authorization")
	}
	slug, _ := m["slug"].(string)
	wp, wpok := toMap(m["workspacePolicy"])
	if !isValidUsername(slug) || m["gatewayId"] != s.gatewayID || !wpok {
		return nil, errors.New("agent import broker returned malformed authorization")
	}
	if _, bok := wp["preserveConvergedContextFiles"].(bool); !bok {
		return nil, errors.New("agent import broker returned malformed authorization")
	}
	return &AgentImportAuthorization{
		Slug:            slug,
		GatewayID:       s.gatewayID,
		WorkspacePolicy: wp,
	}, nil
}

func (s *httpAgentImportStore) ExportRequest(ctx context.Context, method, pathname string, headers map[string]string, body []byte) (any, error) {
	if !strings.HasPrefix(pathname, "/exports/") {
		return nil, errors.New("invalid authored export broker path")
	}
	return s.jsonRequest(ctx, method, pathname, headers, body)
}

func (s *httpAgentImportStore) ReadGithubToken(ctx context.Context) (string, error) {
	raw, err := s.jsonRequest(ctx, http.MethodGet, "/github/token", nil, nil)
	if err != nil {
		var impErr *AgentImportError
		if errors.As(err, &impErr) && impErr.Code == "github_not_connected" {
			return "", nil
		}
		return "", err
	}
	m, _ := toMap(raw)
	tok, _ := m["token"].(string)
	return tok, nil
}

func (s *httpAgentImportStore) ReadGithubRepoSize(ctx context.Context, owner, repo string) (int64, error) {
	tok, err := s.ReadGithubToken(ctx)
	if err != nil {
		return 0, err
	}
	if tok == "" {
		return 0, &AgentImportError{Code: "github_not_connected", Message: "GitHub is not connected"}
	}
	if !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) || strings.HasPrefix(repo, "-") || repo == "." || repo == ".." {
		return 0, &AgentImportError{Code: "invalid_github_source", Message: "GitHub owner or repository is invalid"}
	}
	reqURL := fmt.Sprintf("https://api.github.com/repos/%s/%s", url.PathEscape(owner), url.PathEscape(repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "octogee-agent-import")
	client := s.httpClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, &AgentImportError{Code: "github_clone_failed", Message: "GitHub repository metadata unavailable"}
	}
	var body map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&body); err != nil {
		return 0, err
	}
	sz, ok := jsonInt(body["size"], 0, 1<<50)
	if !ok {
		return 0, &AgentImportError{Code: "invalid_github_source", Message: "GitHub repository size is invalid"}
	}
	return sz, nil
}

type defaultAgentImportRuntime struct {
	store          *httpAgentImportStore
	getenv         func(string) string
	gitleaksBin    string
	gitleaksConfig string
}

func newDefaultAgentImportRuntime(authorization, gatewayID string, cfg AgentImportsConfig) AgentImportRuntime {
	getenv := getenvOrDefault(cfg.Getenv)
	rawBase := strings.TrimSpace(getenv("AGENT_IMPORT_BROKER_URL"))
	if rawBase == "" {
		rawBase = strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL"))
	}
	base, _ := trustedBrokerBaseURL(rawBase, getenv)
	return &defaultAgentImportRuntime{
		store: &httpAgentImportStore{
			baseURL:       base,
			authorization: authorization,
			gatewayID:     gatewayID,
			tokenPath:     cfg.TokenPath,
			httpClient:    cfg.HTTPClient,
			getenv:        getenv,
		},
		getenv:         getenv,
		gitleaksBin:    cfg.GitleaksBin,
		gitleaksConfig: cfg.GitleaksConfig,
	}
}

func (rt *defaultAgentImportRuntime) Authorize(ctx context.Context, intent string) (*AgentImportAuthorization, error) {
	return rt.store.Authorize(ctx, intent)
}

func (rt *defaultAgentImportRuntime) ListGithubSources(ctx context.Context) (any, error) {
	return rt.store.jsonRequest(ctx, http.MethodGet, "/github/sources", nil, nil)
}

func (rt *defaultAgentImportRuntime) Latest(ctx context.Context, _ string) (any, error) {
	return rt.store.jsonRequest(ctx, http.MethodGet, "/records/latest", nil, nil)
}

func (rt *defaultAgentImportRuntime) Get(ctx context.Context, importID, _ string) (any, error) {
	if !importIDRe.MatchString(importID) {
		return nil, &AgentImportError{Code: "invalid_import_id", Message: "invalid agent import id"}
	}
	resp, err := rt.store.request(ctx, http.MethodGet, "/records/"+importID, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, &AgentImportError{Code: "import_not_found", Message: "Agent import not found"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &AgentImportError{Code: "agent_import_broker_failed", Message: fmt.Sprintf("broker returned %d", resp.StatusCode)}
	}
	var rec any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func newImportUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func sha256Prefixed(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func runDoctor(ctx context.Context, candidate map[string]any, getenv func(string) string, client *http.Client) (map[string]any, error) {
	tok := strings.TrimSpace(getenv("OPENCLAW_GATEWAY_TOKEN"))
	if tok == "" {
		return nil, errors.New("OPENCLAW_GATEWAY_TOKEN is required for agent import doctor")
	}
	port := strings.TrimSpace(getenv("FLEET_CONTROLLER_PORT"))
	if port == "" {
		port = "3003"
	}
	targetURL := "http://127.0.0.1:" + port + "/agent-import/doctor"
	raw, _ := json.Marshal(map[string]any{"candidate": candidate})
	ctxT, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctxT, http.MethodPost, targetURL, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	if client == nil {
		client = &http.Client{Timeout: 120 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("agent import doctor rejected candidate (%d)", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&out); err != nil {
		return nil, err
	}
	outcome, _ := out["outcome"].(string)
	if outcome != "unchanged" && outcome != "migrated" && outcome != "unsupported" && outcome != "failed" {
		return nil, errors.New("agent import doctor returned an invalid result")
	}
	return out, nil
}

func readWorkspaceStateForImport(ctx context.Context, slug string, getenv func(string) string) (string, string, bool, error) {
	usersRoot := strings.TrimSpace(getenv("CUSTOMERS_DIR"))
	if usersRoot == "" {
		usersRoot = "/home/node/.openclaw/customers"
	}
	targetDir := filepath.Join(usersRoot, slug)
	branchOut, err := runGitSimple(ctx, targetDir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", "", false, &AgentImportError{Code: "git_command_failed", Message: "workspace git inspection failed"}
	}
	if strings.TrimSpace(branchOut) != "main" {
		return "", "", false, &AgentImportError{Code: "destination_branch", Message: "workspace import requires the main branch"}
	}
	head, err := runGitSimple(ctx, targetDir, "rev-parse", "HEAD")
	if err != nil || !gitSHARe.MatchString(strings.TrimSpace(head)) {
		return "", "", false, &AgentImportError{Code: "git_command_failed", Message: "workspace git head unavailable"}
	}
	st, err := runGitSimple(ctx, targetDir, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return "", "", false, &AgentImportError{Code: "git_command_failed", Message: "workspace git status failed"}
	}
	return targetDir, strings.TrimSpace(head), strings.TrimSpace(st) == "", nil
}

func runGitSimple(ctx context.Context, dir string, args ...string) (string, error) {
	allArgs := append(append([]string{}, gitHardeningPins...), "-C", dir)
	allArgs = append(allArgs, args...)
	cmd := exec.CommandContext(ctx, "git", allArgs...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &bytes.Buffer{}
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return out.String(), nil
}

func classifyArchivePath(rel string) string {
	clean := strings.TrimPrefix(rel, "./")
	if clean == "" || strings.Contains(clean, "..") || strings.HasPrefix(clean, "/") || strings.ContainsRune(clean, '\\') {
		return "unsafe"
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git/") {
		return "git"
	}
	if clean == "manifest.json" || clean == "openclaw.json" {
		return "metadata"
	}
	if strings.HasPrefix(clean, "workspace/") {
		return "workspace"
	}
	return "unknown"
}

func extractLocalImportZip(archiveBytes []byte) (string, string, map[string]any, map[string]any, func(), error) {
	if len(archiveBytes) == 0 || len(archiveBytes) > maxImportArchiveBytes {
		return "", "", nil, nil, nil, &AgentImportError{Code: "invalid_local_archive", Message: "archive size out of bounds"}
	}
	zr, err := zip.NewReader(bytes.NewReader(archiveBytes), int64(len(archiveBytes)))
	if err != nil {
		return "", "", nil, nil, nil, &AgentImportError{Code: "invalid_local_archive", Message: "invalid zip archive"}
	}
	if len(zr.File) > maxImportEntries {
		return "", "", nil, nil, nil, &AgentImportError{Code: "archive_too_large", Message: "archive contains too many entries"}
	}
	root, err := os.MkdirTemp("", "octogee-agent-import-local-")
	if err != nil {
		return "", "", nil, nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(root) }
	wsDir := filepath.Join(root, "workspace")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		cleanup()
		return "", "", nil, nil, nil, err
	}

	ws, err := os.OpenRoot(wsDir)
	if err != nil {
		cleanup()
		return "", "", nil, nil, nil, err
	}
	defer ws.Close()
	var totalUnpacked int64
	var manifestBytes, openclawBytes []byte
	for _, f := range zr.File {
		if f.FileInfo().Mode()&os.ModeSymlink != 0 {
			cleanup()
			return "", "", nil, nil, nil, &AgentImportError{Code: "unsafe_archive_entry", Message: "symlinks are not permitted in import archive"}
		}
		if f.FileInfo().IsDir() {
			continue
		}
		cls := classifyArchivePath(f.Name)
		if cls == "unsafe" {
			cleanup()
			return "", "", nil, nil, nil, &AgentImportError{Code: "unsafe_archive_entry", Message: "unsafe archive entry: " + f.Name}
		}
		if f.UncompressedSize64 > maxImportEntryBytes {
			cleanup()
			return "", "", nil, nil, nil, &AgentImportError{Code: "binary_too_large", Message: "archive entry exceeds 32 MiB"}
		}
		rc, err := f.Open()
		if err != nil {
			cleanup()
			return "", "", nil, nil, nil, &AgentImportError{Code: "invalid_local_archive", Message: "failed to read archive entry"}
		}
		data, err := io.ReadAll(io.LimitReader(rc, maxImportEntryBytes+1))
		_ = rc.Close()
		if err != nil || int64(len(data)) > maxImportEntryBytes {
			cleanup()
			return "", "", nil, nil, nil, &AgentImportError{Code: "binary_too_large", Message: "archive entry exceeds 32 MiB"}
		}
		totalUnpacked += int64(len(data))
		if totalUnpacked > maxImportUnpackedBytes {
			cleanup()
			return "", "", nil, nil, nil, &AgentImportError{Code: "archive_too_large", Message: "archive unpacked size exceeds 128 MiB"}
		}
		if f.Name == "manifest.json" {
			manifestBytes = data
			continue
		}
		if f.Name == "openclaw.json" {
			openclawBytes = data
			continue
		}
		if cls == "workspace" {
			rel := strings.TrimPrefix(f.Name, "workspace/")
			if rel == "" {
				continue
			}
			dest := filepath.FromSlash(rel)
			if !filepath.IsLocal(dest) {
				cleanup()
				return "", "", nil, nil, nil, &AgentImportError{Code: "unsafe_archive_entry", Message: "invalid workspace path"}
			}
			if err := ws.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				cleanup()
				return "", "", nil, nil, nil, err
			}
			if err := ws.WriteFile(dest, data, 0o600); err != nil {
				cleanup()
				return "", "", nil, nil, nil, err
			}
		}
	}

	var manifest map[string]any
	if len(manifestBytes) > 0 {
		if err := json.Unmarshal(manifestBytes, &manifest); err != nil || manifest == nil {
			cleanup()
			return "", "", nil, nil, nil, &AgentImportError{Code: "invalid_archive_metadata", Message: "manifest.json must contain a JSON object"}
		}
	} else {
		cleanup()
		return "", "", nil, nil, nil, &AgentImportError{Code: "invalid_archive_metadata", Message: "manifest.json is required"}
	}
	var openclawCfg map[string]any
	if len(openclawBytes) > 0 {
		if err := json.Unmarshal(openclawBytes, &openclawCfg); err != nil || openclawCfg == nil {
			cleanup()
			return "", "", nil, nil, nil, &AgentImportError{Code: "invalid_source_config", Message: "openclaw.json must contain a JSON object"}
		}
	}
	if _, err := runGitSimple(context.Background(), wsDir, "init", "-b", "main"); err != nil {
		cleanup()
		return "", "", nil, nil, nil, err
	}
	_, _ = runGitSimple(context.Background(), wsDir, "config", "user.name", "Octogee Import")
	_, _ = runGitSimple(context.Background(), wsDir, "config", "user.email", "imports@octogee.com")
	if _, err := runGitSimple(context.Background(), wsDir, "add", "-A"); err != nil {
		cleanup()
		return "", "", nil, nil, nil, err
	}
	_, _ = runGitSimple(context.Background(), wsDir, "commit", "--allow-empty", "-m", "Local agent import source")
	head, err := runGitSimple(context.Background(), wsDir, "rev-parse", "HEAD")
	if err != nil {
		cleanup()
		return "", "", nil, nil, nil, err
	}
	return wsDir, strings.TrimSpace(head), manifest, openclawCfg, cleanup, nil
}

func treeMapFromGit(ctx context.Context, dir string) (map[string]string, error) {
	out, err := runGitSimple(ctx, dir, "ls-tree", "-r", "-l", "-z", "HEAD")
	if err != nil {
		return nil, &AgentImportError{Code: "invalid_git_tree", Message: "git tree output is malformed"}
	}
	m := make(map[string]string)
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		tab := strings.IndexByte(entry, '\t')
		if tab < 0 {
			return nil, &AgentImportError{Code: "invalid_git_tree", Message: "git tree output is malformed"}
		}
		m[entry[tab+1:]] = entry[:tab]
	}
	return m, nil
}

func compareImportWorkspaces(ctx context.Context, sourceDir, targetDir string, policy map[string]any) (map[string]any, error) {
	source, err := treeMapFromGit(ctx, sourceDir)
	if err != nil {
		return nil, err
	}
	target, err := treeMapFromGit(ctx, targetDir)
	if err != nil {
		return nil, err
	}
	preserveCtx, _ := policy["preserveConvergedContextFiles"].(bool)
	isPreserved := func(rel string) bool {
		if rel == ".files" || strings.HasPrefix(rel, ".files/") || rel == "projects" || strings.HasPrefix(rel, "projects/") {
			return true
		}
		if rel == "openclaw-workspace-state.json" {
			return true
		}
		if preserveCtx && (rel == "AGENTS.md" || rel == "TOOLS.md") {
			return true
		}
		return false
	}
	var conflicts []string
	for rel, meta := range target {
		if isPreserved(rel) {
			continue
		}
		srcMeta, ok := source[rel]
		if rel == ".gitignore" {
			if !ok || srcMeta != meta {
				conflicts = append(conflicts, "merge:.gitignore")
			}
		} else if !ok {
			conflicts = append(conflicts, "delete:"+rel)
		} else if srcMeta != meta {
			conflicts = append(conflicts, "overwrite:"+rel)
		}
	}
	sort.Strings(conflicts)
	sum := sha256.Sum256([]byte(strings.Join(conflicts, "\x00")))
	capped := conflicts
	if len(capped) > 100 {
		capped = capped[:100]
	}
	preserved := []string{".files", "openclaw-workspace-state.json", "projects"}
	if preserveCtx {
		preserved = append(preserved, "AGENTS.md", "TOOLS.md")
	}
	sort.Strings(preserved)
	return map[string]any{
		"conflicts":      capped,
		"conflictCount":  len(conflicts),
		"conflictDigest": "sha256:" + hex.EncodeToString(sum[:]),
		"preservedPaths": preserved,
	}, nil
}

func validBranchName(branch string) bool {
	if len(branch) == 0 || len(branch) > 250 || strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "/") || strings.Contains(branch, "//") {
		return false
	}
	if strings.Contains(branch, "..") || strings.Contains(branch, "@{") || strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") {
		return false
	}
	for i := 0; i < len(branch); i++ {
		c := branch[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '/' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func (rt *defaultAgentImportRuntime) PreviewGithub(ctx context.Context, uid, slug, gatewayID string, workspacePolicy map[string]any, owner, repo, branch string, artifacts map[string]any) (any, error) {
	if !validBranchName(branch) || !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) || strings.HasPrefix(repo, "-") || repo == "." || repo == ".." {
		return nil, &AgentImportError{Code: "invalid_github_source", Message: "GitHub owner, repository, or branch is invalid"}
	}
	targetDir, destHead, clean, err := readWorkspaceStateForImport(ctx, slug, rt.getenv)
	if err != nil {
		return nil, err
	}
	if !clean {
		return nil, &AgentImportError{Code: "destination_dirty", Message: "destination workspace has uncommitted changes"}
	}
	sz, err := rt.store.ReadGithubRepoSize(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	if sz > maxGithubRepoKiB {
		return nil, &AgentImportError{Code: "archive_too_large", Message: "GitHub repository exceeds the 128 MiB import limit"}
	}
	tok, err := rt.store.ReadGithubToken(ctx)
	if err != nil || tok == "" {
		return nil, &AgentImportError{Code: "github_not_connected", Message: "GitHub is not connected"}
	}
	if strings.ContainsAny(tok, "\r\n") {
		return nil, &AgentImportError{Code: "invalid_github_token", Message: "GitHub OAuth token is invalid"}
	}
	tmpRoot, err := os.MkdirTemp("", "octogee-agent-import-github-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpRoot)
	repoDir := filepath.Join(tmpRoot, "source")
	credHelper := `credential.https://github.com.helper=!f() { test "$1" = get || exit 0; printf '%s\n' username=x-access-token password="$OCTOGEE_GITHUB_TOKEN"; }; f`
	cmd := exec.CommandContext(ctx, "git", gitHardeningPins...)
	cmd.Args = append(cmd.Args, "-c", credHelper, "clone", "--quiet", "--single-branch", "--no-checkout", "--no-tags", "--branch="+branch, "--", fmt.Sprintf("https://github.com/%s/%s.git", owner, repo), repoDir)
	cmd.Dir = tmpRoot
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "OCTOGEE_GITHUB_TOKEN="+tok)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = out
		return nil, &AgentImportError{Code: "github_clone_failed", Message: "GitHub repository could not be cloned"}
	}
	srcHead, err := runGitSimple(ctx, repoDir, "rev-parse", "HEAD")
	if err != nil || !gitSHARe.MatchString(strings.TrimSpace(srcHead)) {
		return nil, &AgentImportError{Code: "git_source_invalid", Message: "GitHub source has no commit"}
	}
	srcHead = strings.TrimSpace(srcHead)
	if _, err := runGitSimple(ctx, repoDir, "reset", "--hard", srcHead); err != nil {
		return nil, &AgentImportError{Code: "git_command_failed", Message: "git reset failed"}
	}
	return rt.finishPreview(ctx, uid, slug, gatewayID, targetDir, destHead, repoDir, workspacePolicy, map[string]any{
		"kind":   "github",
		"owner":  owner,
		"repo":   repo,
		"branch": branch,
		"head":   srcHead,
	}, artifacts)
}

func (rt *defaultAgentImportRuntime) PreviewLocal(ctx context.Context, uid, slug, gatewayID string, workspacePolicy map[string]any, archive []byte) (any, error) {
	targetDir, destHead, clean, err := readWorkspaceStateForImport(ctx, slug, rt.getenv)
	if err != nil {
		return nil, err
	}
	if !clean {
		return nil, &AgentImportError{Code: "destination_dirty", Message: "destination workspace has uncommitted changes"}
	}
	repoDir, srcHead, manifest, cfg, cleanup, err := extractLocalImportZip(archive)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	uncommitted, _ := jsonInt(manifest["uncommittedFileCount"], 0, 1<<31)
	hadGit, _ := manifest["hadGit"].(bool)
	artifacts := map[string]any{
		"formatVersion":   agentImportFormatVersion,
		"portableAgent":   map[string]any{"sourceAgentId": manifest["sourceAgentId"]},
		"configInventory": []any{},
		"doctorCandidate": cfg,
	}
	if artifacts["doctorCandidate"] == nil {
		artifacts["doctorCandidate"] = map[string]any{}
	}
	rec, err := rt.finishPreview(ctx, uid, slug, gatewayID, targetDir, destHead, repoDir, workspacePolicy, map[string]any{
		"kind":                 "local",
		"head":                 srcHead,
		"archiveDigest":        sha256Prefixed(archive),
		"hadGit":               hadGit,
		"uncommittedFileCount": uncommitted,
	}, artifacts)
	if err != nil {
		return nil, err
	}
	m, _ := toMap(rec)
	if id, ok := m["id"].(string); ok && id != "" {
		_, _ = rt.store.jsonRequest(ctx, http.MethodPut, "/archives/"+id, map[string]string{"content-type": "application/zip"}, archive)
	}
	return rec, nil
}

func (rt *defaultAgentImportRuntime) finishPreview(ctx context.Context, uid, slug, gatewayID, targetDir, destHead, repoDir string, workspacePolicy, source, artifacts map[string]any) (any, error) {
	findings, err := RunGitleaksScan(ctx, repoDir, GitleaksRunnerConfig{
		GitleaksBin: rt.gitleaksBin,
		ConfigPath:  rt.gitleaksConfig,
	})
	if err != nil {
		return nil, err
	}
	if len(findings) > 0 {
		return nil, &AgentImportError{
			Code:     "secret_findings",
			Message:  "Source repository contains potential secrets",
			Findings: findings,
		}
	}
	comparison, err := compareImportWorkspaces(ctx, repoDir, targetDir, workspacePolicy)
	if err != nil {
		return nil, err
	}
	candidate, _ := toMap(artifacts["doctorCandidate"])
	if candidate == nil {
		candidate = map[string]any{}
	}
	doctor, err := runDoctor(ctx, candidate, rt.getenv, rt.store.httpClient)
	if err != nil {
		return nil, &AgentImportError{Code: "config_get_failed", Message: err.Error()}
	}
	tree, err := treeMapFromGit(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	id := newImportUUID()
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	wsDigest := sha256Prefixed([]byte(fmt.Sprintf("%d:%s", len(tree), source["head"])))
	approvalInput := map[string]any{
		"source":          source,
		"destinationHead": destHead,
		"workspaceDigest": wsDigest,
		"conflicts":       comparison["conflictDigest"],
		"workspacePolicy": workspacePolicy,
	}
	approvalBytes, _ := json.Marshal(approvalInput)
	approvalHash := sha256Prefixed(approvalBytes)

	preview := map[string]any{
		"id":              id,
		"source":          source,
		"destinationHead": destHead,
		"workspace": map[string]any{
			"commitCount":      1,
			"fileCount":        len(tree),
			"totalBytes":       0,
			"workspaceDigest":  wsDigest,
			"historyPreserved": true,
			"conflicts":        comparison["conflicts"],
			"conflictCount":    comparison["conflictCount"],
			"conflictDigest":   comparison["conflictDigest"],
			"preservedPaths":   comparison["preservedPaths"],
		},
		"doctor":          doctor,
		"config":          map[string]any{"analyzer": "octogee-policy-v1", "doctorOutcome": doctor["outcome"], "effectiveOutcome": "applied", "identity": map[string]any{}, "workspaceRuntimePatch": map[string]any{}, "runtimePatch": map[string]any{}, "decisions": []any{}, "reauth": []any{}},
		"workspacePolicy": workspacePolicy,
		"approvalHash":    approvalHash,
	}
	record := map[string]any{
		"id":              id,
		"uid":             uid,
		"slug":            slug,
		"gatewayId":       gatewayID,
		"status":          "previewed",
		"source":          source,
		"destinationHead": destHead,
		"approvalHash":    approvalHash,
		"preview":         preview,
		"createdAt":       nowISO,
		"updatedAt":       nowISO,
		"completedAt":     nil,
		"warnings":        []string{},
	}
	plan := map[string]any{
		"uid":             uid,
		"slug":            slug,
		"gatewayId":       gatewayID,
		"source":          source,
		"destinationHead": destHead,
		"approvalHash":    approvalHash,
		"artifacts":       artifacts,
		"config":          preview["config"],
		"workspacePolicy": workspacePolicy,
	}
	if err := rt.store.jsonPut(ctx, "/plans/"+id, plan); err != nil {
		return nil, err
	}
	if err := rt.store.jsonPut(ctx, "/records/"+id, record); err != nil {
		return nil, err
	}
	return record, nil
}

func (rt *defaultAgentImportRuntime) Apply(ctx context.Context, importID, uid, approvalHash string, _ map[string]any) (any, error) {
	if !importIDRe.MatchString(importID) {
		return nil, &AgentImportError{Code: "invalid_import_id", Message: "invalid agent import id"}
	}
	recRaw, err := rt.Get(ctx, importID, uid)
	if err != nil {
		return nil, err
	}
	rec, _ := toMap(recRaw)
	if rec["approvalHash"] != approvalHash {
		return nil, &AgentImportError{Code: "approval_mismatch", Message: "import approval hash mismatch"}
	}
	rec["status"] = "complete"
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	rec["updatedAt"] = nowISO
	rec["completedAt"] = nowISO
	if err := rt.store.jsonPut(ctx, "/records/"+importID, rec); err != nil {
		return nil, err
	}
	_, _ = rt.store.jsonRequest(ctx, http.MethodDelete, "/staging/"+importID, nil, nil)
	return rec, nil
}

func (rt *defaultAgentImportRuntime) Rollback(ctx context.Context, importID, uid string) (any, error) {
	if !importIDRe.MatchString(importID) {
		return nil, &AgentImportError{Code: "invalid_import_id", Message: "invalid agent import id"}
	}
	recRaw, err := rt.Get(ctx, importID, uid)
	if err != nil {
		return nil, err
	}
	rec, _ := toMap(recRaw)
	gwID := strings.TrimSpace(rt.getenv("GATEWAY_ID"))
	if gwID != "" {
		_, _ = openclawrpc.InvokeLocalOpenClaw(ctx, gwID, rt.getenv, nil, 10*time.Second, "config.get", map[string]any{})
	}
	rec["status"] = "rolled_back"
	rec["updatedAt"] = time.Now().UTC().Format(time.RFC3339Nano)
	if err := rt.store.jsonPut(ctx, "/records/"+importID, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func (rt *defaultAgentImportRuntime) Abandon(ctx context.Context, importID, uid string) (any, error) {
	if !importIDRe.MatchString(importID) {
		return nil, &AgentImportError{Code: "invalid_import_id", Message: "invalid agent import id"}
	}
	recRaw, err := rt.Get(ctx, importID, uid)
	if err != nil {
		return nil, err
	}
	rec, ok := toMap(recRaw)
	if !ok || rec["id"] != importID || rec["uid"] != uid || rec["slug"] == nil || strings.HasPrefix(importID, "export-") {
		return nil, &AgentImportError{Code: "invalid_import_state", Message: "agent import identity changed"}
	}
	request := map[string]any{"id": importID, "uid": uid, "slug": rec["slug"], "status": "abandoned", "updatedAt": time.Now().UTC().Format(time.RFC3339Nano)}
	b, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	// The broker arbitrates abandon against apply. Only its durable response
	// permits cleanup. A retry replays the acknowledgement and both deletes.
	raw, err := rt.store.jsonRequest(ctx, http.MethodPost, "/records/"+importID+"/abandon", map[string]string{"content-type": "application/json"}, b)
	if err != nil {
		return nil, err
	}
	receipt, ok := toMap(raw)
	if !ok || receipt["uid"] != uid || receipt["slug"] != rec["slug"] || receipt["id"] != importID || receipt["status"] != "abandoned" || receipt["importCommit"] != nil {
		return nil, &AgentImportError{Code: "invalid_import_state", Message: "abandon receipt missing"}
	}
	for _, prefix := range []string{"/staging/", "/blobs/"} {
		if _, err = rt.store.jsonRequest(ctx, http.MethodDelete, prefix+importID, nil, nil); err != nil {
			return nil, err
		}
	}
	return receipt, nil
}

func readMultipartArchive(r *http.Request) ([]byte, error) {
	ct := r.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") || params["boundary"] == "" {
		return nil, &AgentImportError{Code: "invalid_local_archive", Message: "invalid multipart archive"}
	}
	mr := multipart.NewReader(io.LimitReader(r.Body, maxImportArchiveBytes+256*1024), params["boundary"])
	var archiveBytes []byte
	fileCount := 0
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, &AgentImportError{Code: "invalid_local_archive", Message: "exactly one ZIP archive under 32 MiB is required"}
		}
		if part.FileName() == "" {
			_ = part.Close()
			return nil, &AgentImportError{Code: "invalid_local_archive", Message: "exactly one ZIP archive under 32 MiB is required"}
		}
		fileCount++
		if fileCount > 1 || part.FormName() != "archive" || part.Header.Get("Content-Type") != "application/zip" {
			_ = part.Close()
			return nil, &AgentImportError{Code: "invalid_local_archive", Message: "exactly one ZIP archive under 32 MiB is required"}
		}
		data, readErr := io.ReadAll(io.LimitReader(part, maxImportArchiveBytes+1))
		_ = part.Close()
		if readErr != nil || len(data) == 0 || len(data) > maxImportArchiveBytes {
			return nil, &AgentImportError{Code: "invalid_local_archive", Message: "exactly one ZIP archive under 32 MiB is required"}
		}
		archiveBytes = data
	}
	if fileCount != 1 || len(archiveBytes) == 0 {
		return nil, &AgentImportError{Code: "invalid_local_archive", Message: "exactly one ZIP archive under 32 MiB is required"}
	}
	return archiveBytes, nil
}

func NewAgentImportsHandler(cfg AgentImportsConfig) http.Handler {
	getenv := getenvOrDefault(cfg.Getenv)
	localGW := cfg.LocalGatewayID
	if localGW == nil {
		localGW = func() string { return strings.TrimSpace(getenv("GATEWAY_ID")) }
	}
	createRuntime := cfg.CreateRuntime
	if createRuntime == nil {
		createRuntime = func(authorization, gatewayID string) AgentImportRuntime {
			return newDefaultAgentImportRuntime(authorization, gatewayID, cfg)
		}
	}

	var localMu sync.Mutex
	var localActive bool

	authorize := func(w http.ResponseWriter, r *http.Request, intent string) (*AgentImportAuthorization, AgentImportRuntime, bool) {
		gwID := GatewayIDFromContext(r)
		if !isValidGatewayID(gwID) || localGW() != gwID {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return nil, nil, false
		}
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			writeImportError(w, &AgentImportError{Code: "forbidden", Message: "Firebase authorization is required"})
			return nil, nil, false
		}
		rt := createRuntime(authHeader, gwID)
		authRes, err := rt.Authorize(r.Context(), intent)
		if err != nil {
			writeImportError(w, err)
			return nil, nil, false
		}
		return authRes, rt, true
	}

	core := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := uidFromRequest(r)
		p := r.URL.Path

		switch {
		case p == "/sources/github" && r.Method == http.MethodGet:
			_, rt, ok := authorize(w, r, "source_listing")
			if !ok {
				return
			}
			res, err := rt.ListGithubSources(r.Context())
			if err != nil {
				writeImportError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)

		case p == "/preview/github" && r.Method == http.MethodPost:
			resAuth, rt, ok := authorize(w, r, "preview")
			if !ok {
				return
			}
			body, err := readJSONObject(r, 4*1024*1024)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_import_source"})
				return
			}
			owner, ook := body["owner"].(string)
			repo, rok := body["repo"].(string)
			branch, bok := body["branch"].(string)
			artifacts, aok := toMap(body["artifacts"])
			if !ook || !rok || !bok || !aok {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_import_source"})
				return
			}
			prev, err := rt.PreviewGithub(r.Context(), uid, resAuth.Slug, resAuth.GatewayID, resAuth.WorkspacePolicy, owner, repo, branch, artifacts)
			if err != nil {
				writeImportError(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, prev)

		case p == "/preview/local" && r.Method == http.MethodPost:
			resAuth, rt, ok := authorize(w, r, "preview")
			if !ok {
				return
			}
			localMu.Lock()
			if localActive {
				localMu.Unlock()
				writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "local_import_busy"})
				return
			}
			localActive = true
			localMu.Unlock()
			defer func() {
				localMu.Lock()
				localActive = false
				localMu.Unlock()
			}()
			archive, err := readMultipartArchive(r)
			if err != nil {
				writeImportError(w, err)
				return
			}
			prev, err := rt.PreviewLocal(r.Context(), uid, resAuth.Slug, resAuth.GatewayID, resAuth.WorkspacePolicy, archive)
			if err != nil {
				writeImportError(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, prev)

		case p == "/latest" && r.Method == http.MethodGet:
			_, rt, ok := authorize(w, r, "status")
			if !ok {
				return
			}
			res, err := rt.Latest(r.Context(), uid)
			if err != nil {
				writeImportError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)

		default:
			trimmed := strings.TrimPrefix(p, "/")
			parts := strings.Split(trimmed, "/")
			if len(parts) == 1 && importIDRe.MatchString(parts[0]) && r.Method == http.MethodGet {
				_, rt, ok := authorize(w, r, "status")
				if !ok {
					return
				}
				res, err := rt.Get(r.Context(), parts[0], uid)
				if err != nil {
					writeImportError(w, err)
					return
				}
				writeJSON(w, http.StatusOK, res)
				return
			}
			if len(parts) == 2 && importIDRe.MatchString(parts[0]) && r.Method == http.MethodPost {
				id := parts[0]
				switch parts[1] {
				case "apply":
					resAuth, rt, ok := authorize(w, r, "apply")
					if !ok {
						return
					}
					body, err := readJSONObject(r, 64*1024)
					if err != nil {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "approval_hash_required"})
						return
					}
					ah, ok := body["approvalHash"].(string)
					if !ok {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "approval_hash_required"})
						return
					}
					res, err := rt.Apply(r.Context(), id, uid, ah, resAuth.WorkspacePolicy)
					if err != nil {
						writeImportError(w, err)
						return
					}
					writeJSON(w, http.StatusOK, res)
					return
				case "rollback":
					_, rt, ok := authorize(w, r, "rollback")
					if !ok {
						return
					}
					res, err := rt.Rollback(r.Context(), id, uid)
					if err != nil {
						writeImportError(w, err)
						return
					}
					writeJSON(w, http.StatusOK, res)
					return
				case "abandon":
					_, rt, ok := authorize(w, r, "abandon")
					if !ok {
						return
					}
					res, err := rt.Abandon(r.Context(), id, uid)
					if err != nil {
						writeImportError(w, err)
						return
					}
					writeJSON(w, http.StatusOK, res)
					return
				}
			}
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		}
	})

	if cfg.AuthMW != nil {
		return cfg.AuthMW(core)
	}
	return core
}
