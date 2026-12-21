package migration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultOpenShellCLIBinary  = "openshell"
	defaultOpenShellCLITimeout = 30 * time.Second
)

var (
	openShellWorkspaceRe   = regexp.MustCompile(`^ocw-[a-f0-9]{15}$`)
	openShellSandboxNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

// ExpectedSharedOpenShellWorkspace derives the deterministic OpenShell
// workspace name ("ocw-" + sha256(agentID)[:15]) matching
// gateway/apply-gateway-class-policy.mjs and tests/openshell-qualification/constants.ts.
func ExpectedSharedOpenShellWorkspace(agentID string) (string, error) {
	trimmed := strings.TrimSpace(agentID)
	if trimmed == "" || trimmed != agentID || strings.ContainsAny(agentID, " \t\r\n\v\f\x00") {
		return "", fmt.Errorf("invalid OpenShell agentID %q", agentID)
	}
	sum := sha256.Sum256([]byte(agentID))
	return "ocw-" + hex.EncodeToString(sum[:])[:15], nil
}

// ValidateOpenShellWorkspaceName rejects any value that is not a canonical
// isolated Shared workspace identifier.
func ValidateOpenShellWorkspaceName(workspace string) error {
	if !openShellWorkspaceRe.MatchString(workspace) {
		return fmt.Errorf("invalid OpenShell workspace %q (expected ^ocw-[a-f0-9]{15}$)", workspace)
	}
	return nil
}

// DeriveUserOpenShellAgentIDs deterministically returns sorted unique agent IDs
// for a user's main coach and any project coaches.
func DeriveUserOpenShellAgentIDs(slug string, projectSlugs []string) []string {
	s := strings.TrimSpace(slug)
	if s == "" {
		return nil
	}
	ids := []string{"octogee-" + s + "-coach"}
	for _, rawProj := range projectSlugs {
		proj := strings.TrimSpace(rawProj)
		if proj == "" {
			continue
		}
		ids = append(ids, "octogee-"+s+"-proj-"+proj+"-coach")
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// OpenShellWorkspaceCleaner drains sandboxes and removes isolated OpenShell
// workspaces during customer erasure or retirement.
type OpenShellWorkspaceCleaner interface {
	PurgeWorkspace(ctx context.Context, workspace string) error
	VerifyWorkspaceAbsent(ctx context.Context, workspace string) (bool, error)
}

// CommandRunner executes a command directly without invoking a shell.
type CommandRunner func(ctx context.Context, bin string, args, env []string) (stdout, stderr []byte, err error)

// CliOpenShellWorkspaceCleaner invokes the openshell CLI directly with bounded
// timeouts, strict argument validation, and fail-closed error handling.
type CliOpenShellWorkspaceCleaner struct {
	Binary          string
	Gateway         string
	GatewayEndpoint string
	ClientTLSDir    string
	Timeout         time.Duration
	Env             []string
	Run             CommandRunner
}

func validateOpenShellGatewayEndpoint(endpoint string) (string, error) {
	if strings.ContainsAny(endpoint, "\r\n\x00") {
		return "", errors.New("invalid OpenShell gateway endpoint: contains control characters")
	}
	trimmed := strings.TrimSpace(endpoint)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\v\f") {
		return "", errors.New("invalid OpenShell gateway endpoint: empty or contains whitespace")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid OpenShell gateway endpoint: %w", err)
	}
	if parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("invalid OpenShell gateway endpoint: must be https://host:port without userinfo, query, or fragment")
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", errors.New("invalid OpenShell gateway endpoint: path must be empty")
	}
	portStr := parsed.Port()
	if portStr == "" {
		return "", errors.New("invalid OpenShell gateway endpoint: explicit port is required")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("invalid OpenShell gateway endpoint: invalid port")
	}
	return "https://" + parsed.Host, nil
}

func validateOpenShellCLIFlagValue(val, label string) error {
	if strings.ContainsAny(val, "\r\n\x00") || strings.HasPrefix(val, "-") || strings.ContainsAny(val, " \t\v\f") {
		return fmt.Errorf("invalid OpenShell %s %q", label, val)
	}
	return nil
}

func isOpenShellTargetNotFound(stdout, stderr []byte, err error, targetKind, targetName string) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, exec.ErrNotFound) {
		return false
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		return false
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(targetName))
	if target == "" {
		return false
	}
	respText := strings.TrimSpace(string(stdout) + "\n" + string(stderr))
	if respText == "" {
		return false
	}
	combined := strings.ToLower(respText)
	if strings.Contains(combined, "unauthorized") ||
		strings.Contains(combined, "unauthenticated") ||
		strings.Contains(combined, "permission denied") ||
		strings.Contains(combined, "forbidden") ||
		strings.Contains(combined, "deadline exceeded") ||
		strings.Contains(combined, "connection refused") ||
		strings.Contains(combined, "no such host") ||
		strings.Contains(combined, "tls") ||
		strings.Contains(combined, "certificate") ||
		strings.Contains(combined, "config") ||
		strings.Contains(combined, "unknown command") ||
		strings.Contains(combined, "unknown flag") ||
		strings.Contains(combined, "executable file not found") {
		return false
	}
	if strings.Contains(combined, "gateway ") && strings.Contains(combined, "not found") {
		return false
	}
	_ = targetKind
	if !strings.Contains(combined, target) {
		return false
	}
	return strings.Contains(combined, "not found") ||
		strings.Contains(combined, "does not exist") ||
		strings.Contains(combined, "not_found")
}

func (c *CliOpenShellWorkspaceCleaner) baseArgs() ([]string, error) {
	endpoint, err := validateOpenShellGatewayEndpoint(c.GatewayEndpoint)
	if err != nil {
		return nil, err
	}
	args := []string{}
	if gw := strings.TrimSpace(c.Gateway); gw != "" {
		if err := validateOpenShellCLIFlagValue(gw, "gateway"); err != nil {
			return nil, err
		}
		args = append(args, "--gateway", gw)
	}
	args = append(args, "--gateway-endpoint", endpoint)
	return args, nil
}

func (c *CliOpenShellWorkspaceCleaner) exec(ctx context.Context, args []string) ([]byte, []byte, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultOpenShellCLITimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	bin := strings.TrimSpace(c.Binary)
	if bin == "" {
		bin = defaultOpenShellCLIBinary
	}
	if strings.ContainsAny(bin, "\r\n\x00") {
		return nil, nil, errors.New("invalid OpenShell CLI binary path")
	}
	runEnv := slices.Clone(c.Env)
	if tlsDir := strings.TrimSpace(c.ClientTLSDir); tlsDir != "" {
		if !strings.HasPrefix(tlsDir, "/") || strings.ContainsAny(tlsDir, " \t\r\n\v\f\x00") {
			return nil, nil, fmt.Errorf("invalid OpenShell client TLS directory %q", tlsDir)
		}
		runEnv = append(runEnv, "XDG_CONFIG_HOME="+tlsDir)
	}
	if c.Run != nil {
		return c.Run(runCtx, bin, args, runEnv)
	}
	cmd := exec.CommandContext(runCtx, bin, args...)
	if len(runEnv) > 0 {
		cmd.Env = append(cmd.Environ(), runEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func parseOpenShellNameList(raw []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty openshell JSON array output")
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		var names []string
		for _, item := range items {
			var s string
			if json.Unmarshal(item, &s) == nil {
				if trimmedName := strings.TrimSpace(s); trimmedName != "" {
					names = append(names, trimmedName)
				}
				continue
			}
			var obj struct {
				Name string `json:"name"`
				ID   string `json:"id"`
			}
			if err := json.Unmarshal(item, &obj); err != nil {
				return nil, err
			}
			name := strings.TrimSpace(obj.Name)
			if name == "" {
				name = strings.TrimSpace(obj.ID)
			}
			if name != "" {
				names = append(names, name)
			}
		}
		return names, nil
	}
	return nil, errors.New("unexpected non-JSON openshell list output")
}

func (c *CliOpenShellWorkspaceCleaner) PurgeWorkspace(ctx context.Context, workspace string) error {
	if err := ValidateOpenShellWorkspaceName(workspace); err != nil {
		return err
	}
	base, err := c.baseArgs()
	if err != nil {
		return err
	}

	// 1. Drain all sandboxes in the workspace before deleting the workspace itself.
	listArgs := append(slices.Clone(base), "--workspace", workspace, "sandbox", "list", "--output", "json")
	stdout, stderr, err := c.exec(ctx, listArgs)
	if err != nil {
		if isOpenShellTargetNotFound(stdout, stderr, err, "workspace", workspace) {
			return nil
		}
		return fmt.Errorf("openshell sandbox list %s: %w", workspace, err)
	}
	sandboxes, err := parseOpenShellNameList(stdout)
	if err != nil {
		return fmt.Errorf("openshell sandbox list %s: %w", workspace, err)
	}
	for _, sbx := range sandboxes {
		if !openShellSandboxNameRe.MatchString(sbx) {
			return fmt.Errorf("openshell sandbox list %s returned invalid sandbox name %q", workspace, sbx)
		}
		delArgs := append(slices.Clone(base), "--workspace", workspace, "sandbox", "delete", sbx)
		out, errOut, delErr := c.exec(ctx, delArgs)
		if delErr != nil && !isOpenShellTargetNotFound(out, errOut, delErr, "sandbox", sbx) {
			return fmt.Errorf("openshell sandbox delete %s in %s: %w", sbx, workspace, delErr)
		}
	}

	// 2. Delete the workspace record itself (idempotent on explicit not found).
	wsDelArgs := append(slices.Clone(base), "workspace", "delete", workspace)
	out, errOut, wsErr := c.exec(ctx, wsDelArgs)
	if wsErr != nil && !isOpenShellTargetNotFound(out, errOut, wsErr, "workspace", workspace) {
		return fmt.Errorf("openshell workspace delete %s: %w", workspace, wsErr)
	}
	return nil
}

func (c *CliOpenShellWorkspaceCleaner) VerifyWorkspaceAbsent(ctx context.Context, workspace string) (bool, error) {
	if err := ValidateOpenShellWorkspaceName(workspace); err != nil {
		return false, err
	}
	base, err := c.baseArgs()
	if err != nil {
		return false, err
	}
	listArgs := append(slices.Clone(base), "workspace", "list", "--output", "json")
	stdout, _, err := c.exec(ctx, listArgs)
	if err != nil {
		return false, fmt.Errorf("openshell workspace list: %w", err)
	}
	names, parseErr := parseOpenShellNameList(stdout)
	if parseErr != nil {
		return false, fmt.Errorf("openshell workspace list: %w", parseErr)
	}
	for _, name := range names {
		if name == workspace {
			return false, nil
		}
	}
	return true, nil
}
