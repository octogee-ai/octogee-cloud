package gatewayboot

import (
	"context"
	"fmt"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/publishgatewaytoken"
)

const publishSetupIncompleteExit = 2

func runNodeScriptIfPresent(deps *BootDeps, scriptPath string, ctx context.Context) error {
	if !deps.FS.IsFile(scriptPath) {
		return nil
	}
	result, err := deps.Spawn.Run(deps.Paths.NodeBinary, []string{scriptPath}, SpawnRunOptions{
		Env: cloneEnv(deps.Env),
		Ctx: ctx,
	})
	if err != nil {
		return err
	}
	if result.Status != 0 {
		return &BootExitError{ExitCode: result.Status}
	}
	return nil
}

func ApplyInitialConfigPolicyAndIdentityBoot(deps *BootDeps, openclawConfigPath string, ctx context.Context) error {
	if err := deps.FS.Chmod(openclawConfigPath, 0o600); err != nil {
		return err
	}
	if err := runNodeScriptIfPresent(deps, deps.Paths.ApplyClassPolicy, ctx); err != nil {
		return err
	}
	return deps.BeginWorkspaceIdentityBoot(deps.Env)
}

func logPublishSetupIncomplete(log func(string)) {
	log(bannerLine)
	log("FATAL: GATEWAY_AUTH_PUBLISH_FAILED (setup-incomplete). Secret")
	log("shell missing, IAM missing, or Workload Identity misconfigured.")
	log("Gateway cannot be authenticated by chat-proxy until this is fixed.")
	log("Run: ./scripts/setup-secrets.sh --env=<env> to provision.")
	log("Crash-looping pod so the failure surfaces in kubectl events.")
	log(bannerLine)
}

func PublishGatewayTokenAndHarden(deps *BootDeps, gatewayID string, openclawConfigPath string, ctx context.Context) error {
	publishFlag := deps.Env["GATEWAY_AUTH_SECRET_MANAGER_PUBLISH"]
	if publishFlag == "true" || publishFlag == "1" {
		if deps.Env["GCP_PROJECT_ID"] == "" {
			deps.Log("gateway auth token Secret Manager publish requested but GCP_PROJECT_ID is unset; skipping")
		} else {
			var status int
			if deps.PublishGatewayToken != nil {
				status = deps.PublishGatewayToken(ctx, deps.Env, deps.Log)
			} else {
				status = publishgatewaytoken.Publish(ctx, publishgatewaytoken.Options{
					Getenv: func(k string) string { return deps.Env[k] },
					Log:    deps.Log,
				})
			}
			if status == 0 {
				deps.Log(fmt.Sprintf("gateway auth token published to Secret Manager (gateway-auth-token-%s)", gatewayID))
			} else if status == publishSetupIncompleteExit {
				logPublishSetupIncomplete(deps.Log)
				return &BootExitError{ExitCode: 1}
			} else {
				deps.Log(fmt.Sprintf("WARN: publish-gateway-token exit=%d (transient) — chat-proxy will reject upstream WS until the next successful publish; not crash-looping since gateway can serve ops traffic meanwhile", status))
			}
		}
	} else {
		deps.Log("skipping gateway auth token Secret Manager publish; gateway-edge uses the in-pod OPENCLAW_GATEWAY_TOKEN/device token")
	}

	_ = deps.FS.Chmod(openclawConfigPath, 0o600)
	deps.Log("File permissions hardened")
	return nil
}

func runPreBootPatchStep(deps *BootDeps, gatewayClass GatewayClass, extraArgs []string, ctx context.Context) error {
	deps.Log("Pre-boot: applying env/runtime config patches...")
	script := ResolveEntrypoint(deps.Paths, BootEntrypoints.PreBootConfig)
	args := append([]string{script}, extraArgs...)
	patchEnv := cloneEnv(deps.Env)
	patchEnv["GATEWAY_CLASS"] = string(gatewayClass)
	result, err := deps.Spawn.Run(deps.Paths.BundledRunner, args, SpawnRunOptions{
		Env: patchEnv,
		Ctx: ctx,
	})
	if err != nil {
		return err
	}
	if result.Status != 0 {
		return &BootExitError{ExitCode: result.Status}
	}
	return runNodeScriptIfPresent(deps, deps.Paths.ApplyClassPolicy, ctx)
}

func RunPreBootConfigPatches(deps *BootDeps, gatewayClass GatewayClass, openclawConfigPath string, ctx context.Context) error {
	if gatewayClass == GatewayClassShared {
		if deps.FS.IsFile(openclawConfigPath) {
			if err := runPreBootPatchStep(deps, gatewayClass, nil, ctx); err != nil {
				return err
			}
		}
		if deps.FS.IsFile(deps.Paths.QuarantineUserCronJobs) {
			deps.Log("Pre-boot: quarantining unsafe persisted user cron jobs...")
			if err := runNodeScriptIfPresent(deps, deps.Paths.QuarantineUserCronJobs, ctx); err != nil {
				return err
			}
		}
		return nil
	}

	if err := runPreBootPatchStep(deps, gatewayClass, []string{"--defer-builder-store-migration"}, ctx); err != nil {
		return err
	}

	if gatewayClass == GatewayClassIsolated {
		deps.Log("Pre-boot: initializing configured user agent runtime directories...")
		runtimeDirsScript := ResolveEntrypoint(deps.Paths, BootEntrypoints.EnsureConfiguredAgentRuntimeDirs)
		runtimeDirsResult, err := deps.Spawn.Run(deps.Paths.BundledRunner, []string{runtimeDirsScript}, SpawnRunOptions{
			Env: cloneEnv(deps.Env),
			Ctx: ctx,
		})
		if err != nil {
			return err
		}
		if runtimeDirsResult.Status != 0 {
			deps.Log(fmt.Sprintf("⚠ configured user agent runtime directories failed to initialize (exit %d); the OpenClaw supervisor re-runs this before every start", runtimeDirsResult.Status))
		}

		userClaimScript := ResolveEntrypoint(deps.Paths, BootEntrypoints.UserClaim)
		markResult, err := deps.Spawn.Run(deps.Paths.BundledRunner, []string{userClaimScript, "mark-overlay-applied"}, SpawnRunOptions{
			Env: cloneEnv(deps.Env),
			Ctx: ctx,
		})
		if err != nil {
			return err
		}
		if markResult.Status != 0 {
			return &BootExitError{ExitCode: markResult.Status}
		}
	}
	return nil
}
