package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// An absent bind source cannot be treated like a transient service outage.
// Docker would otherwise create a missing host directory on first start.
var errOpenShellClientMissing = errors.New("OpenShell client mount unavailable")

const openShellProbeConfig = "/run/octogee-openshell-client"

// The VM launcher mounts only the client material, never the gateway signing
// keys. Exercise mTLS as the gateway user, without inheriting agent secrets.
func checkLocalOpenShell(ctx context.Context) error {
	const root = openShellProbeConfig + "/openshell"
	if fi, err := os.Stat(root + "/known_hosts"); err != nil || !fi.IsDir() {
		return fmt.Errorf("%w: known_hosts", errOpenShellClientMissing)
	}
	for _, name := range []string{"ca.crt", "tls.crt", "tls.key"} {
		fi, err := os.Lstat(root + "/gateways/openshell/mtls/" + name)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
			return fmt.Errorf("%w: %s", errOpenShellClientMissing, name)
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, openShellBinaryPath, "--gateway", "openshell", "--gateway-endpoint", openShellLocalEndpoint, "workspace", "get", OpenShellDefaultWorkspace)
	cmd.Env = []string{"HOME=/home/node", "XDG_CONFIG_HOME=" + openShellProbeConfig}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: AgentUID, Gid: AgentGID}}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("OpenShell workspace check failed: %w", err)
	}
	return nil
}

func (d *VmAgentDeps) recordOpenShellConvergence(ctx context.Context, sample GatewayVmOpenShellSample, withdrawal bool) {
	previous := d.openShellSample.Swap(&sample)
	if previous != nil && *previous == sample {
		return
	}
	if !sample.Enabled && !withdrawal && (previous == nil || !previous.Enabled) {
		return
	}
	// The normal poll precedes convergence. Send transitions now and let
	// subsequent polls repeat the observation even if this POST fails.
	if err := publishImageReport(ctx, d); err != nil {
		d.Log(fmt.Sprintf("[vm-agent] OpenShell observation failed: %v", err))
	}
}
