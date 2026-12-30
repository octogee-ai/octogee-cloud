package gatewayboot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func RunGatewayBoot(deps *BootDeps) (int, error) {
	if deps == nil {
		deps = NewDefaultBootDeps()
	}
	rawClass := ResolveRawGatewayClass(deps.Env)
	var supervisor *ProcessSupervisor
	defer func() {
		if supervisor != nil {
			supervisor.Dispose()
		}
	}()

	handleErr := func(err error) (int, error) {
		var bootExit *BootExitError
		if errors.As(err, &bootExit) {
			if supervisor != nil && supervisor.IsShuttingDown() {
				return supervisor.WaitForShutdown(), nil
			}
			return bootExit.ExitCode, nil
		}
		return 1, err
	}

	if err := RunSharedMaintenanceGate(deps, rawClass); err != nil {
		return handleErr(err)
	}
	if err := MaybeHandoffX11Desktop(deps, rawClass); err != nil {
		return handleErr(err)
	}

	validated, err := PrepareBaseEnvAndValidate(deps)
	if err != nil {
		return handleErr(err)
	}
	supervisor = NewProcessSupervisor(deps)

	buildSha := deps.Env["BUILD_SHA"]
	if buildSha == "" {
		buildSha = "unknown"
	}
	deps.Log("boot: gateway-image=" + buildSha)

	gatewayID, err := EnsureWorkspaceStructure(deps, validated.OpenClawDir)
	if err != nil {
		return handleErr(err)
	}

	durableRebuildHeld := false
	builderSlug, err := ResolveUserIdentity(deps, ResolveUserIdentityOptions{
		GatewayClass: validated.GatewayClass,
		GatewayID:    gatewayID,
		OnDurableRebuildHeld: func() {
			durableRebuildHeld = true
		},
		Ctx: supervisor.ShutdownContext(),
	})
	if err != nil {
		return handleErr(err)
	}
	if durableRebuildHeld {
		deps.Env["OCTOGEE_DURABLE_REBUILD_HELD"] = "true"
	} else {
		delete(deps.Env, "OCTOGEE_DURABLE_REBUILD_HELD")
	}

	if err := CleanUserProjectPlaceholders(deps, validated.GatewayClass, supervisor.ShutdownContext()); err != nil {
		return handleErr(err)
	}
	if err := WriteGiteaSshConfig(deps, validated.GatewayClass, validated.OpenClawDir, builderSlug); err != nil {
		return handleErr(err)
	}

	openclawConfigPath, err := ConfigureRuntimeEnv(deps, validated.GatewayClass, validated.OpenClawDir)
	if err != nil {
		return handleErr(err)
	}
	if !durableRebuildHeld {
		if err := ClaimEphemeralWriterAndRecoverLocks(deps, validated.GatewayClass, supervisor.ShutdownContext()); err != nil {
			return handleErr(err)
		}
	}
	if err := RestoreOrSeedRuntimeState(deps, RestoreOrSeedOptions{
		GatewayClass:       validated.GatewayClass,
		GatewayID:          gatewayID,
		BuilderSlug:        builderSlug,
		OpenClawConfigPath: openclawConfigPath,
		DurableRebuildHeld: durableRebuildHeld,
		Ctx:                supervisor.ShutdownContext(),
	}); err != nil {
		return handleErr(err)
	}

	if err := PrepareCanonicalPluginRoots(deps, validated.GatewayClass, validated.OpenClawDir, openclawConfigPath, durableRebuildHeld); err != nil {
		return handleErr(err)
	}
	if err := ApplyInitialConfigPolicyAndIdentityBoot(deps, openclawConfigPath, supervisor.ShutdownContext()); err != nil {
		return handleErr(err)
	}
	if err := PublishGatewayTokenAndHarden(deps, gatewayID, openclawConfigPath, supervisor.ShutdownContext()); err != nil {
		return handleErr(err)
	}
	if err := ProjectImagePlugins(deps, validated.OpenClawDir); err != nil {
		return handleErr(err)
	}
	if !durableRebuildHeld {
		if err := RunPreBootConfigPatches(deps, validated.GatewayClass, openclawConfigPath, supervisor.ShutdownContext()); err != nil {
			return handleErr(err)
		}
	}

	if err := StartOpenClawRuntime(deps, supervisor, validated.GatewayClass); err != nil {
		return handleErr(err)
	}
	if err := StartAuxiliaryRunners(deps, supervisor, validated.GatewayClass); err != nil {
		return handleErr(err)
	}
	return AwaitLifecycleExit(deps, supervisor, validated.GatewayClass), nil
}

func Run(args []string) int {
	deps := NewDefaultBootDeps()
	if IsWarmStandbyRequested(args, deps.Env) {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		claimedEnv, claimed, err := RunStandbyClaim(ctx, deps, StandbyClaimOptions{})
		stop()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "[entrypoint] FATAL: %s\n", err.Error())
			return 1
		}
		if !claimed {
			return 0
		}
		applyClaimedEnvToProcess(claimedEnv)
		deps.Env = environMap()
		// Keep deps.Paths immutable from the trusted container startup environment.
	}
	code, err := RunGatewayBoot(deps)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "[entrypoint] FATAL: %s\n", err.Error())
		return 1
	}
	return code
}
