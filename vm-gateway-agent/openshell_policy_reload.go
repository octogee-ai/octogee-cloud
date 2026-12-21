package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	openShellPolicyReloadTimeout = 15 * time.Second
	openShellGatewayContainer    = "octogee-gateway"
	openShellBinaryPath          = "/usr/local/bin/openshell"
	openShellLocalEndpoint       = "https://127.0.0.1:17670"
	openShellContainerPolicyPath = OpenShellContainerConfigDir + "/" + OpenShellPolicyFilename
)

var openShellSandboxNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

type dockerExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

func demuxDockerStream(raw []byte) (stdout, stderr string) {
	if len(raw) < 8 {
		return string(raw), ""
	}
	var outBuf, errBuf strings.Builder
	offset := 0
	for offset+8 <= len(raw) {
		streamType := raw[offset]
		if streamType != 0 && streamType != 1 && streamType != 2 {
			return string(raw), ""
		}
		if raw[offset+1] != 0 || raw[offset+2] != 0 || raw[offset+3] != 0 {
			return string(raw), ""
		}
		frameLen := int(binary.BigEndian.Uint32(raw[offset+4 : offset+8]))
		offset += 8
		if frameLen < 0 || offset+frameLen > len(raw) {
			return string(raw), ""
		}
		chunk := raw[offset : offset+frameLen]
		offset += frameLen
		if streamType == 2 {
			errBuf.Write(chunk)
		} else {
			outBuf.Write(chunk)
		}
	}
	if offset != len(raw) {
		return string(raw), ""
	}
	return outBuf.String(), errBuf.String()
}

func runDockerExec(ctx context.Context, engine DockerEngine, container, user string, cmd []string) (dockerExecResult, error) {
	createBody := map[string]any{
		"AttachStdout": true,
		"AttachStderr": true,
		"Tty":          false,
		"User":         user,
		"Cmd":          cmd,
	}
	createResp, err := engine.Request(ctx, http.MethodPost, "/containers/"+encodeURIComponent(container)+"/exec", createBody, nil)
	if err != nil {
		return dockerExecResult{}, err
	}
	if err := assertDockerOK(createResp, "create exec in "+container); err != nil {
		return dockerExecResult{}, err
	}
	created, err := decodeDockerBody[struct {
		ID string `json:"Id"`
	}](createResp)
	if err != nil || created.ID == "" {
		return dockerExecResult{}, fmt.Errorf("create exec in %s returned invalid exec id", container)
	}

	startBody := map[string]any{
		"Detach": false,
		"Tty":    false,
	}
	startResp, err := engine.Request(ctx, http.MethodPost, "/exec/"+encodeURIComponent(created.ID)+"/start", startBody, nil)
	if err != nil {
		return dockerExecResult{}, err
	}
	if err := assertDockerOK(startResp, "start exec "+created.ID); err != nil {
		return dockerExecResult{}, err
	}
	stdout, stderr := demuxDockerStream(startResp.Raw)
	if len(startResp.Raw) == 0 && startResp.Body != nil {
		if s, ok := startResp.Body.(string); ok {
			stdout = s
		} else if b, err := json.Marshal(startResp.Body); err == nil {
			stdout = string(b)
		}
	}

	inspResp, err := engine.Request(ctx, http.MethodGet, "/exec/"+encodeURIComponent(created.ID)+"/json", nil, nil)
	if err != nil {
		return dockerExecResult{}, err
	}
	if err := assertDockerOK(inspResp, "inspect exec "+created.ID); err != nil {
		return dockerExecResult{}, err
	}
	insp, err := decodeDockerBody[struct {
		ExitCode int `json:"ExitCode"`
	}](inspResp)
	if err != nil {
		return dockerExecResult{}, err
	}
	return dockerExecResult{
		ExitCode: insp.ExitCode,
		Stdout:   stdout,
		Stderr:   stderr,
	}, nil
}

func isActiveSandboxStatus(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	switch s {
	case "stopped", "exited", "terminated", "deleted", "dead", "removing":
		return false
	default:
		return true
	}
}

func parseOpenShellSandboxNames(stdout string) ([]string, error) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" || trimmed == "null" {
		return nil, errors.New("empty or null openshell sandbox list JSON")
	}
	type sandboxEntry struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		State  string `json:"state"`
	}
	collectEntries := func(entries []sandboxEntry) ([]string, error) {
		var names []string
		for _, e := range entries {
			status := e.Status
			if status == "" {
				status = e.State
			}
			if !isActiveSandboxStatus(status) {
				continue
			}
			if !openShellSandboxNameRe.MatchString(e.Name) {
				return nil, fmt.Errorf("invalid active openshell sandbox name %q", e.Name)
			}
			names = append(names, e.Name)
		}
		return names, nil
	}
	if trimmed[0] == '[' {
		var entries []sandboxEntry
		if err := json.Unmarshal([]byte(trimmed), &entries); err == nil {
			return collectEntries(entries)
		}
		var bare []string
		if err := json.Unmarshal([]byte(trimmed), &bare); err == nil {
			var names []string
			for _, name := range bare {
				if !openShellSandboxNameRe.MatchString(name) {
					return nil, fmt.Errorf("invalid openshell sandbox name %q", name)
				}
				names = append(names, name)
			}
			return names, nil
		}
	}
	if trimmed[0] == '{' {
		var wrapped struct {
			Sandboxes []sandboxEntry `json:"sandboxes"`
		}
		if err := json.Unmarshal([]byte(trimmed), &wrapped); err == nil && wrapped.Sandboxes != nil {
			return collectEntries(wrapped.Sandboxes)
		}
	}
	return nil, fmt.Errorf("unexpected openshell sandbox list JSON: %s", lastText(trimmed, 200))
}

func HotReloadOpenShellPolicies(ctx context.Context, deps *VmAgentDeps, workspace, policyFingerprint string) error {
	if deps == nil || deps.Engine == nil {
		return errors.New("openshell policy hot-reload: docker engine unavailable")
	}
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		ws = OpenShellDefaultWorkspace
	}
	if _, err := ValidateOpenShellWorkspace(ws); err != nil {
		return err
	}
	reloadCtx, cancel := context.WithTimeout(ctx, openShellPolicyReloadTimeout)
	defer cancel()

	gw, err := InspectContainer(reloadCtx, deps.Engine, openShellGatewayContainer)
	if err != nil {
		return fmt.Errorf("inspect %s failed: %w", openShellGatewayContainer, err)
	}
	if gw == nil || gw.State == nil || !gw.State.Running {
		return fmt.Errorf("%s is not running", openShellGatewayContainer)
	}

	listCmd := []string{
		openShellBinaryPath,
		"--gateway", "openshell",
		"--gateway-endpoint", openShellLocalEndpoint,
		"--workspace", ws,
		"sandbox", "list", "--output", "json",
	}
	listRes, err := runDockerExec(reloadCtx, deps.Engine, openShellGatewayContainer, "node", listCmd)
	if err != nil {
		return fmt.Errorf("openshell sandbox list exec failed: %w", err)
	}
	if listRes.ExitCode != 0 {
		return fmt.Errorf("openshell sandbox list exited %d: %s", listRes.ExitCode, lastText(strings.TrimSpace(listRes.Stderr), 200))
	}
	sandboxes, err := parseOpenShellSandboxNames(listRes.Stdout)
	if err != nil {
		return fmt.Errorf("openshell sandbox list parse failed: %w", err)
	}
	var errs []error
	for _, sandboxName := range sandboxes {
		setCmd := []string{
			openShellBinaryPath,
			"--gateway", "openshell",
			"--gateway-endpoint", openShellLocalEndpoint,
			"--workspace", ws,
			"policy", "set", sandboxName,
			"--policy", openShellContainerPolicyPath,
		}
		res, err := runDockerExec(reloadCtx, deps.Engine, openShellGatewayContainer, "node", setCmd)
		if err != nil {
			deps.Log(fmt.Sprintf("[vm-agent] OpenShell policy set failed for %s: %s", sandboxName, err.Error()))
			errs = append(errs, fmt.Errorf("policy set %s: %w", sandboxName, err))
			continue
		}
		if res.ExitCode != 0 {
			stderrTail := lastText(strings.TrimSpace(res.Stderr), 200)
			deps.Log(fmt.Sprintf("[vm-agent] OpenShell policy set exited %d for %s: %s", res.ExitCode, sandboxName, stderrTail))
			errs = append(errs, fmt.Errorf("policy set %s exited %d: %s", sandboxName, res.ExitCode, stderrTail))
			continue
		}
		deps.Log(fmt.Sprintf("[vm-agent] hot-reloaded OpenShell policy on sandbox %s", sandboxName))
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if len(sandboxes) == 0 {
		deps.Log("[vm-agent] OpenShell policy hot-reload: no active sandboxes")
	}
	fp := strings.TrimSpace(policyFingerprint)
	if fp != "" && deps.Fs != nil && deps.StateRoot != "" {
		dir, err := OpenShellHostStateDir(deps.StateRoot)
		if err != nil {
			return err
		}
		if err := ensureRootReadableDir(deps.Fs, dir); err != nil {
			return err
		}
		if _, err := writeRootReadableFileIfChanged(deps.Fs, dir+"/"+OpenShellAppliedPolicyFilename, fp+"\n"); err != nil {
			return err
		}
	}
	return nil
}
