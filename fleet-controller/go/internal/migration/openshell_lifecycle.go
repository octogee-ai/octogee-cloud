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
	openShellWorkspaceRe    = regexp.MustCompile(`^ocw-[a-f0-9]{15}$`)
	openShellGatewayIDRe    = regexp.MustCompile(`^shared-[a-z0-9]+$`)
	openShellResourceNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

// ExpectedSharedOpenShellWorkspace derives the deterministic OpenShell
// workspace name ("ocw-" + sha256(agentID)[:15]) matching
// gateway-supervisor/go/internal/classpolicy and scripts/go/internal/openshellqualification.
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
	// GatewayID is the Shared member subject, distinct from the CLI gateway alias.
	GatewayID    string
	ClientTLSDir string
	Timeout      time.Duration
	Env          []string
	Run          CommandRunner
	sleep        func(context.Context, time.Duration) error
}

func (c *CliOpenShellWorkspaceCleaner) wait(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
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
	if parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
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
	runEnv := append([]string{"HOME=/tmp"}, c.Env...)
	tlsDir := c.ClientTLSDir
	if !strings.HasPrefix(tlsDir, "/") || strings.ContainsAny(tlsDir, " \t\r\n\v\f\x00") {
		return nil, nil, errors.New("OpenShell cleanup requires an absolute client TLS directory")
	}
	runEnv = append(runEnv, "XDG_CONFIG_HOME="+tlsDir)
	if c.Run != nil {
		return c.Run(runCtx, bin, args, runEnv)
	}
	cmd := exec.CommandContext(runCtx, bin, args...)
	// Do not inherit the controller's service credentials or a different CLI context.
	cmd.Env = runEnv
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

type openShellWorkspace struct {
	Name   string            `json:"name"`
	ID     string            `json:"id"`
	Labels map[string]string `json:"labels"`
}

type openShellSandbox struct {
	Name      string `json:"name"`
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Phase     string `json:"phase"`
}

type openShellMember struct {
	Subject string `json:"subject"`
	Role    string `json:"role"`
}

func (c *CliOpenShellWorkspaceCleaner) command(ctx context.Context, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	base, err := c.baseArgs()
	if err != nil {
		return nil, err
	}
	out, _, err := c.exec(ctx, append(base, args...))
	if err != nil {
		return nil, fmt.Errorf("openshell %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

// A successful CLI exit is insufficient. The pinned CLI returns an envelope,
// and a partial page must never be used as proof of absence or ownership.
func openShellList[T any](ctx context.Context, c *CliOpenShellWorkspaceCleaner, field string, args ...string) ([]T, error) {
	raw, err := c.command(ctx, append(args, "-o", "json")...)
	if err != nil {
		return nil, err
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("invalid OpenShell %s response: %w", field, err)
	}
	for _, key := range []string{"next_page_token", "nextPageToken"} {
		if token, ok := envelope[key]; ok && string(token) != `""` && string(token) != "null" {
			return nil, fmt.Errorf("incomplete OpenShell %s list", field)
		}
	}
	var rows []T
	if err := json.Unmarshal(envelope[field], &rows); err != nil || rows == nil {
		return nil, fmt.Errorf("missing or invalid OpenShell %s list", field)
	}
	return rows, nil
}

func (c *CliOpenShellWorkspaceCleaner) lookup(ctx context.Context, name string) (*openShellWorkspace, error) {
	if err := ValidateOpenShellWorkspaceName(name); err != nil {
		return nil, err
	}
	rows, err := openShellList[openShellWorkspace](ctx, c, "workspaces", "workspace", "list")
	if err != nil {
		return nil, err
	}
	var target *openShellWorkspace
	seen := make(map[string]bool, len(rows))
	for i, w := range rows {
		if !openShellResourceNameRe.MatchString(w.Name) || seen[w.Name] {
			return nil, errors.New("invalid or duplicate OpenShell workspace name")
		}
		seen[w.Name] = true
		if w.Name == name {
			target = &rows[i]
		}
	}
	return target, nil
}

func (c *CliOpenShellWorkspaceCleaner) VerifyWorkspaceAbsent(ctx context.Context, workspace string) (bool, error) {
	w, err := c.lookup(ctx, workspace)
	return err == nil && w == nil, err
}

// Pin the first validated identities for this attempt. Subsequent polls may
// lose sandboxes, but must not silently acquire a new or replaced one.
func (c *CliOpenShellWorkspaceCleaner) sandboxes(ctx context.Context, workspace string, previous map[string]string) ([]openShellSandbox, map[string]string, error) {
	rows, err := openShellList[openShellSandbox](ctx, c, "sandboxes", "--workspace", workspace, "sandbox", "list")
	if err != nil {
		return nil, nil, err
	}
	current := make(map[string]string, len(rows))
	ids := make(map[string]bool, len(rows))
	for _, s := range rows {
		if s.Workspace != workspace || !openShellResourceNameRe.MatchString(s.Name) ||
			strings.TrimSpace(s.ID) == "" || current[s.Name] != "" || ids[s.ID] ||
			(previous != nil && previous[s.Name] != s.ID) {
			return nil, nil, fmt.Errorf("unexpected OpenShell sandbox identity in %s", workspace)
		}
		switch s.Phase {
		case "Pending", "Provisioning", "Creating", "Starting", "Ready", "Stopping", "Stopped", "Failed", "Error", "Deleting":
		default:
			return nil, nil, fmt.Errorf("unexpected OpenShell sandbox phase in %s", workspace)
		}
		current[s.Name] = s.ID
		ids[s.ID] = true
	}
	return rows, current, nil
}

func (c *CliOpenShellWorkspaceCleaner) PurgeWorkspace(ctx context.Context, workspace string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	const maxDeletePolls = 10
	var workspaceID, gateway string
	var previous map[string]string
	var pendingID, pendingAction string
	var revoked, deleting bool
	var deletePolls int
	deleteBackoff := 100 * time.Millisecond
	for {
		w, err := c.lookup(ctx, workspace)
		if err != nil {
			return err
		}
		if w == nil {
			return nil
		}
		subject := w.Labels["gateway"]
		if strings.TrimSpace(w.ID) == "" || w.Labels["owner"] != workspace ||
			!openShellGatewayIDRe.MatchString(subject) || (c.GatewayID != "" && c.GatewayID != subject) ||
			(workspaceID != "" && (workspaceID != w.ID || gateway != subject)) {
			return fmt.Errorf("unexpected OpenShell workspace identity or owner for %s", workspace)
		}
		workspaceID, gateway = w.ID, subject
		if deleting {
			if deletePolls >= maxDeletePolls {
				return fmt.Errorf("OpenShell workspace %s remains after deletion", workspace)
			}
			deletePolls++
			if err := c.wait(ctx, deleteBackoff); err != nil {
				return fmt.Errorf("OpenShell workspace %s remains after deletion: %w", workspace, err)
			}
			if deleteBackoff < time.Second {
				deleteBackoff = min(deleteBackoff*2, time.Second)
			}
			continue
		}

		rows, current, err := c.sandboxes(ctx, workspace, previous)
		if err != nil {
			return err
		}
		previous = current
		members, err := openShellList[openShellMember](ctx, c, "members", "workspace", "member", "list", "--workspace", workspace)
		if err != nil {
			return err
		}
		if len(members) > 0 {
			if revoked || len(members) != 1 || members[0].Subject != gateway || members[0].Role != "user" {
				return fmt.Errorf("unexpected OpenShell workspace membership for %s", workspace)
			}
			if _, err := c.command(ctx, "workspace", "member", "remove", "--workspace", workspace, "--subject", gateway); err != nil {
				return err
			}
			revoked = true
			continue
		}
		revoked = true

		if len(rows) == 0 {
			if _, err := c.command(ctx, "workspace", "delete", workspace); err != nil {
				return err
			}
			deleting = true
			continue
		}
		s := rows[0]
		// Listing order can change. Finish the outstanding operation first.
		for _, candidate := range rows {
			if candidate.ID == pendingID {
				s = candidate
				break
			}
		}
		if s.Phase == "Ready" && s.ID != pendingID {
			if _, err := c.command(ctx, "--workspace", workspace, "sandbox", "stop", s.Name); err != nil {
				return err
			}
			pendingID, pendingAction = s.ID, "stop"
			continue
		}
		if (s.Phase == "Stopped" || s.Phase == "Failed" || s.Phase == "Error") && (s.ID != pendingID || pendingAction == "stop") {
			if _, err := c.command(ctx, "--workspace", workspace, "sandbox", "delete", s.Name); err != nil {
				return err
			}
			pendingID, pendingAction = s.ID, "delete"
			continue
		}
		if err := c.wait(ctx, time.Second); err != nil {
			return fmt.Errorf("waiting for OpenShell sandbox %s in %s: %w", s.Name, workspace, err)
		}
	}
}
