package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

var unavailableBootRecoverySample = GatewayVmBootRecoverySample{
	CurrentPointID: nil,
	RetainedPoints: 1000,
	Ready:          false,
	BundleVersion:  "unavailable",
	FreeBytes:      0,
}

func legacyRecovery(ctx context.Context, deps *VmAgentDeps) (GatewayVmBootRecoverySample, error) {
	points, err := deps.Home.Fs.ListDir(deps.StateRoot + "/.home-checkpoint/pre-migration")
	if err != nil {
		return GatewayVmBootRecoverySample{}, err
	}
	gateway, err := InspectContainer(ctx, deps.Engine, "octogee-gateway")
	if err != nil {
		return GatewayVmBootRecoverySample{}, err
	}
	version := RunningVersion(gateway)
	if version == "" {
		version = "unavailable"
	}
	usage, err := deps.Fs.DiskUsage(deps.StateRoot)
	if err != nil {
		return GatewayVmBootRecoverySample{}, err
	}
	ready := false
	if len(points) == 0 &&
		gateway != nil &&
		gateway.State != nil &&
		gateway.State.Running &&
		!gateway.State.Paused &&
		gateway.Config != nil &&
		gateway.Config.Labels[GatewayIDLabel] == deps.GatewayID {
		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://127.0.0.1:3003/surge-ready", nil)
		if err != nil {
			return GatewayVmBootRecoverySample{}, err
		}
		resp, err := deps.HTTPClient.Do(req)
		if err != nil {
			return GatewayVmBootRecoverySample{}, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return GatewayVmBootRecoverySample{}, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err == nil && body != nil {
				allTrue := true
				for _, key := range []string{"ready", "openclawUp", "brokerProfilesSettled", "dashboardBridgeReady", "handoffReleased"} {
					v, ok := body[key].(bool)
					if !ok || !v {
						allTrue = false
						break
					}
				}
				rs, _ := body["runtimeStatus"].(string)
				ps, _ := body["prelaunchState"].(string)
				ready = allTrue && rs == "ready" && (ps == "none" || ps == "serving")
			}
		}
	}
	return GatewayVmBootRecoverySample{
		CurrentPointID: nil,
		RetainedPoints: len(points),
		Ready:          ready,
		BundleVersion:  version,
		FreeBytes:      usage.FreeBytes,
	}, nil
}

func logBootRecoveryOnChange(deps *VmAgentDeps, line string) {
	deps.bootRecoveryMu.Lock()
	defer deps.bootRecoveryMu.Unlock()
	if deps.lastBootRecoveryLog == line {
		return
	}
	deps.lastBootRecoveryLog = line
	deps.Log(line)
}

func sampleBootRecovery(ctx context.Context, deps *VmAgentDeps, recovery func(context.Context) (GatewayVmBootRecoverySample, error)) GatewayVmBootRecoverySample {
	sample, err := recovery(ctx)
	if err == nil {
		freeGiB := sample.FreeBytes / (1024 * 1024 * 1024)
		logBootRecoveryOnChange(deps, fmt.Sprintf("[vm-agent] boot recovery ready=%t retainedPoints=%d freeGiB=%d bundle=%s", sample.Ready, sample.RetainedPoints, freeGiB, sample.BundleVersion))
		return sample
	}
	var ctrlErr *DesktopControlError
	if errors.As(err, &ctrlErr) && ctrlErr.Status == 400 && strings.Contains(err.Error(), "unknown action") {
		legacy, legacyErr := legacyRecovery(ctx, deps)
		if legacyErr == nil {
			return legacy
		}
		logBootRecoveryOnChange(deps, fmt.Sprintf("[vm-agent] legacy recovery preflight unavailable: %s", legacyErr.Error()))
		return unavailableBootRecoverySample
	}
	logBootRecoveryOnChange(deps, fmt.Sprintf("[vm-agent] home recovery admission/capacity unavailable; retaining points: %s", err.Error()))
	return unavailableBootRecoverySample
}

func BootRecoveryReport(ctx context.Context, deps *VmAgentDeps) *GatewayVmBootRecoverySample {
	if deps.Home.Desktop.Recovery == nil {
		return nil
	}
	sample := sampleBootRecovery(ctx, deps, deps.Home.Desktop.Recovery)
	return &sample
}
