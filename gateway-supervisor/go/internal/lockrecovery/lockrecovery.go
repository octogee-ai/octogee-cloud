package lockrecovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

const (
	RecordFile        = ".gateway-container-pid-namespaces.json"
	DefaultTimeout    = 180 * time.Second
	MaxOutputBytes    = 2 * 1024 * 1024
	MaxHostnameLength = 63
	OpenClawBinary    = "/usr/local/bin/openclaw"
)

var (
	pidNamespaceRe        = regexp.MustCompile(`^\d+$`)
	procPidNsRe           = regexp.MustCompile(`^pid:\[(\d+)\]$`)
	holderRe              = regexp.MustCompile(`(?:^|: )holder (?:\d+|unknown) at ([^\s,/]+)(?:/pid-ns (\d+))?, last renewed `)
	confirmationHexRe     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	replicaSetPodSuffixRe = regexp.MustCompile(`^[a-z0-9]{1,10}-[a-z0-9]{5}$`)
	warmSlotSuffixRe      = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)
)

type GatewayContainerNamespaces struct {
	Host          string   `json:"host"`
	PIDNamespaces []string `json:"pidNamespaces"`
}

type CommandResult struct {
	Code   int
	Stdout string
	Stderr string
}

type OpenClawRunner func(args []string, env map[string]string) (CommandResult, error)

type StartOptions struct {
	Env          map[string]string
	Hostname     string
	PIDNamespace string
	Run          OpenClawRunner
	Log          func(string)
}

func CurrentPIDNamespace() (string, error) {
	link, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return "", err
	}
	m := procPidNsRe.FindStringSubmatch(link)
	if m == nil {
		return "", fmt.Errorf("/proc/self/ns/pid names no PID namespace inode: %s", link)
	}
	return m[1], nil
}

func openclawStateRoot(env map[string]string) string {
	if s := strings.TrimSpace(env["OPENCLAW_STATE_DIR"]); s != "" {
		return s
	}
	if s := strings.TrimSpace(env["OPENCLAW_DIR"]); s != "" {
		return s
	}
	home := env["HOME"]
	if home == "" {
		if _, ok := env["HOME"]; !ok {
			home = "/home/node"
		}
	}
	return filepath.Join(home, ".openclaw")
}

func clusterIsolatedGateway(env map[string]string) bool {
	return identity.IsIsolatedGatewayClassValue(env["GATEWAY_CLASS"]) && env["GATEWAY_RUNTIME_KIND"] == "cluster"
}

func gatewayRunsInPod(env map[string]string) bool {
	return identity.DualReadGatewayClassValue(env["GATEWAY_CLASS"]) == "shared" || clusterIsolatedGateway(env)
}

func singlePodHomeGatewayID(env map[string]string) (string, error) {
	if !clusterIsolatedGateway(env) {
		return "", nil
	}
	gwID := strings.TrimSpace(env["GATEWAY_ID"])
	if gwID == "" {
		return "", errors.New("GATEWAY_ID is required for an isolated pod gateway")
	}
	return gwID, nil
}

func readNamespaces(file string) (*GatewayContainerNamespaces, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("Gateway container PID namespace record %s is unreadable: %s", file, err.Error())
	}
	if parsed == nil {
		return nil, fmt.Errorf("Gateway container PID namespace record %s is unreadable: unexpected shape", file)
	}
	host, ok := parsed["host"].(string)
	if !ok {
		return nil, fmt.Errorf("Gateway container PID namespace record %s is unreadable: unexpected shape", file)
	}
	rawList, ok := parsed["pidNamespaces"].([]any)
	if !ok {
		return nil, fmt.Errorf("Gateway container PID namespace record %s is unreadable: unexpected shape", file)
	}
	nss := make([]string, 0, len(rawList))
	for _, item := range rawList {
		ns, ok := item.(string)
		if !ok || !pidNamespaceRe.MatchString(ns) {
			return nil, fmt.Errorf("Gateway container PID namespace record %s is unreadable: unexpected shape", file)
		}
		nss = append(nss, ns)
	}
	return &GatewayContainerNamespaces{Host: host, PIDNamespaces: nss}, nil
}

func writeNamespaces(file string, record GatewayContainerNamespaces) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := fmt.Sprintf("%s.%d.tmp", file, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

func earlierContainerNamespaces(file string, start StartOptions) ([]string, error) {
	if !pidNamespaceRe.MatchString(start.PIDNamespace) {
		return nil, fmt.Errorf("Gateway container PID namespace %s is not an inode number", start.PIDNamespace)
	}
	record, err := readNamespaces(file)
	if err != nil {
		return nil, err
	}
	if record == nil || record.Host != start.Hostname {
		return nil, nil
	}
	var earlier []string
	for _, ns := range record.PIDNamespaces {
		if ns != start.PIDNamespace {
			earlier = append(earlier, ns)
		}
	}
	return earlier, nil
}

func stateStoreFileAbsent(env map[string]string) (bool, error) {
	stateFile := filepath.Join(openclawStateRoot(env), "state", "openclaw.sqlite")
	_, err := os.Lstat(stateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

type GatewayLockHolder struct {
	Host         string
	PIDNamespace string
}

func ParseGatewayLockHolder(holder string) *GatewayLockHolder {
	m := holderRe.FindStringSubmatch(holder)
	if m == nil {
		return nil
	}
	return &GatewayLockHolder{
		Host:         m[1],
		PIDNamespace: m[2],
	}
}

func isDeploymentPodOf(gatewayID, hostname string) bool {
	if len(hostname) > MaxHostnameLength {
		return false
	}
	prefix := "octogee-gateway-" + gatewayID + "-"
	if strings.HasPrefix(hostname, prefix) && replicaSetPodSuffixRe.MatchString(hostname[len(prefix):]) {
		return true
	}
	if slot, ok := strings.CutPrefix(hostname, "octogee-warm-"); ok && warmSlotSuffixRe.MatchString(slot) {
		return true
	}
	return false
}

func holderStopped(holder *GatewayLockHolder, hostname string, earlier []string, singlePodGatewayID string) bool {
	if holder == nil {
		return false
	}
	if holder.Host == hostname {
		if holder.PIDNamespace == "" {
			return false
		}
		for _, ns := range earlier {
			if ns == holder.PIDNamespace {
				return true
			}
		}
		return false
	}
	return singlePodGatewayID != "" && isDeploymentPodOf(singlePodGatewayID, holder.Host)
}

func jsonDocument(stdout, what string) (map[string]any, error) {
	text := strings.TrimSpace(stdout)
	start := -1
	if strings.HasPrefix(text, "{") {
		start = 0
	} else if idx := strings.Index(text, "\n{"); idx >= 0 {
		start = idx + 1
	}
	if start < 0 {
		return nil, fmt.Errorf("%s printed no JSON document", what)
	}
	var parsed any
	if err := json.Unmarshal([]byte(text[start:]), &parsed); err != nil {
		return nil, fmt.Errorf("%s printed unreadable JSON: %s", what, err.Error())
	}
	m, ok := parsed.(map[string]any)
	if !ok || m == nil {
		return nil, fmt.Errorf("%s printed no JSON object", what)
	}
	return m, nil
}

func succeeded(res CommandResult, what string) (string, error) {
	if res.Code == 0 {
		return res.Stdout, nil
	}
	diag := strings.TrimSpace(res.Stderr)
	if diag == "" {
		diag = strings.TrimSpace(res.Stdout)
	}
	diag = jstext.Truncate(diag, 2000)
	if diag != "" {
		return "", fmt.Errorf("%s failed (exit %d): %s", what, res.Code, diag)
	}
	return "", fmt.Errorf("%s failed (exit %d)", what, res.Code)
}

func inspectGatewayLocks(run OpenClawRunner, env map[string]string) (present bool, holders []string, confirmation string, err error) {
	const what = "Gateway lock inspection"
	res, err := run([]string{"gateway", "recover-lock", "--json"}, env)
	if err != nil {
		return false, nil, "", err
	}
	stdout, err := succeeded(res, what)
	if err != nil {
		return false, nil, "", err
	}
	doc, err := jsonDocument(stdout, what)
	if err != nil {
		return false, nil, "", err
	}
	pres, ok := doc["present"].(bool)
	if !ok {
		return false, nil, "", fmt.Errorf("%s has an unexpected shape", what)
	}
	rawHolders, ok := doc["holders"].([]any)
	if !ok {
		return false, nil, "", fmt.Errorf("%s has an unexpected shape", what)
	}
	holders = make([]string, 0, len(rawHolders))
	for _, h := range rawHolders {
		s, ok := h.(string)
		if !ok {
			return false, nil, "", fmt.Errorf("%s has an unexpected shape", what)
		}
		holders = append(holders, s)
	}
	conf, _ := doc["confirmation"].(string)
	if pres && !confirmationHexRe.MatchString(conf) {
		return false, nil, "", fmt.Errorf("%s has an unexpected shape", what)
	}
	return pres, holders, conf, nil
}

func recoverInspectedGatewayLocks(run OpenClawRunner, env map[string]string, confirmation string) (int, error) {
	const what = "Gateway lock recovery"
	res, err := run([]string{"gateway", "recover-lock", "--confirm", confirmation, "--json"}, env)
	if err != nil {
		return 0, err
	}
	stdout, err := succeeded(res, what)
	if err != nil {
		return 0, err
	}
	outcome, err := jsonDocument(stdout, what)
	if err != nil {
		return 0, err
	}
	if rec, ok := outcome["recovered"].(bool); !ok || !rec {
		return 0, fmt.Errorf("%s did not report a recovery", what)
	}
	removed, ok := outcome["removed"].(float64)
	if !ok {
		return 0, fmt.Errorf("%s did not report how many records it removed", what)
	}
	return int(removed), nil
}

func recoverLocksForEarlierNamespaces(start StartOptions, earlier []string, gatewayID string) (string, error) {
	absent, err := stateStoreFileAbsent(start.Env)
	if err != nil {
		return "", err
	}
	if absent {
		start.Log(fmt.Sprintf("[gateway-locks] pod %s: OpenClaw state store is absent; skipping Gateway lock recovery", start.Hostname))
		return "absent", nil
	}

	present, holders, confirmation, err := inspectGatewayLocks(start.Run, start.Env)
	if err != nil {
		return "", err
	}
	if !present {
		return "absent", nil
	}
	var unproven []string
	for _, holder := range holders {
		if !holderStopped(ParseGatewayLockHolder(holder), start.Hostname, earlier, gatewayID) {
			unproven = append(unproven, holder)
		}
	}
	if len(unproven) > 0 {
		start.Log(fmt.Sprintf("[gateway-locks] pod %s: leaving Gateway lock records to OpenClaw; holder not proven stopped: %s", start.Hostname, strings.Join(unproven, " | ")))
		return "held", nil
	}
	removed, err := recoverInspectedGatewayLocks(start.Run, start.Env, confirmation)
	if err != nil {
		return "", err
	}
	start.Log(fmt.Sprintf("[gateway-locks] pod %s: recovered %d Gateway lock record(s) whose holders stopped", start.Hostname, removed))
	return "recovered", nil
}

func RecoverRestartedGatewayContainerLocks(start StartOptions) (string, error) {
	if !gatewayRunsInPod(start.Env) {
		return "not-a-pod", nil
	}
	gatewayID, err := singlePodHomeGatewayID(start.Env)
	if err != nil {
		return "", err
	}
	file := filepath.Join(openclawStateRoot(start.Env), RecordFile)
	earlier, err := earlierContainerNamespaces(file, start)
	if err != nil {
		return "", err
	}
	nextNamespaces := make([]string, 0, len(earlier)+1)
	nextNamespaces = append(nextNamespaces, earlier...)
	nextNamespaces = append(nextNamespaces, start.PIDNamespace)
	if err := writeNamespaces(file, GatewayContainerNamespaces{
		Host:          start.Hostname,
		PIDNamespaces: nextNamespaces,
	}); err != nil {
		return "", err
	}
	if len(earlier) == 0 {
		start.Log(fmt.Sprintf("[gateway-locks] pod %s: recorded gateway container PID namespace %s", start.Hostname, start.PIDNamespace))
		return "first-start", nil
	}
	return recoverLocksForEarlierNamespaces(start, earlier, gatewayID)
}

func RecoverIsolatedPodGatewayLocks(start StartOptions) (string, error) {
	gatewayID, err := singlePodHomeGatewayID(start.Env)
	if err != nil {
		return "", err
	}
	if gatewayID == "" {
		return "not-an-isolated-pod", nil
	}
	earlier, err := earlierContainerNamespaces(filepath.Join(openclawStateRoot(start.Env), RecordFile), start)
	if err != nil {
		return "", err
	}
	return recoverLocksForEarlierNamespaces(start, earlier, gatewayID)
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.max {
		return 0, errors.New("maxBuffer exceeded")
	}
	return l.buf.Write(p)
}

func RunOpenClawOS(args []string, env map[string]string) (CommandResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, OpenClawBinary, args...)
	if dir := env["OPENCLAW_STATE_DIR"]; dir != "" {
		cmd.Dir = dir
	}
	envSlice := make([]string, 0, len(env))
	for k, v := range env {
		envSlice = append(envSlice, k+"="+v)
	}
	cmd.Env = envSlice

	var stdout, stderr limitedBuffer
	stdout.max = MaxOutputBytes
	stderr.max = MaxOutputBytes
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err == nil {
		return CommandResult{Code: 0, Stdout: stdout.buf.String(), Stderr: stderr.buf.String()}, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && ctx.Err() == nil && exitErr.ExitCode() >= 0 {
		return CommandResult{Code: exitErr.ExitCode(), Stdout: stdout.buf.String(), Stderr: stderr.buf.String()}, nil
	}
	return CommandResult{}, fmt.Errorf("OpenClaw %s command failed (%s)", args[0], err.Error())
}

func environMap() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			out[kv[:idx]] = kv[idx+1:]
		}
	}
	return out
}

func RunWithEnv(env map[string]string) int {
	if env == nil {
		env = environMap()
	}
	logger := servicelogger.New("recover-restarted-gateway-container-locks")
	hostname, err := os.Hostname()
	if err != nil {
		logger.Error(fmt.Sprintf("[gateway-locks] Gateway lock recovery failed: %s", err.Error()))
		return 1
	}
	pidNs, err := CurrentPIDNamespace()
	if err != nil {
		logger.Error(fmt.Sprintf("[gateway-locks] Gateway lock recovery failed: %s", err.Error()))
		return 1
	}
	if _, err := RecoverRestartedGatewayContainerLocks(StartOptions{
		Env:          env,
		Hostname:     hostname,
		PIDNamespace: pidNs,
		Run:          RunOpenClawOS,
		Log:          logger.Info,
	}); err != nil {
		logger.Error(fmt.Sprintf("[gateway-locks] Gateway lock recovery failed: %s", err.Error()))
		return 1
	}
	return 0
}

func Run(_ []string) int {
	return RunWithEnv(environMap())
}
