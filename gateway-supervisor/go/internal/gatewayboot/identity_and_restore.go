package gatewayboot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

const (
	identityFatalExit   = 2
	identityReboundExit = 72
	restoreFatalExit    = 2
)

type ResolveUserIdentityOptions struct {
	GatewayClass         GatewayClass
	GatewayID            string
	OnDurableRebuildHeld func()
	Ctx                  context.Context
}

func ResolveUserIdentity(deps *BootDeps, options ResolveUserIdentityOptions) (string, error) {
	if options.GatewayClass != GatewayClassIsolated {
		return "", nil
	}

	retryDelay := deps.RetryDelay
	if retryDelay <= 0 {
		retryDelay = DefaultRetryDelay
	}
	script := ResolveEntrypoint(deps.Paths, BootEntrypoints.UserIdentity)
	deps.Log(fmt.Sprintf("Pre-boot: reading user identity for %s...", options.GatewayID))

	for options.Ctx == nil || options.Ctx.Err() == nil {
		result, err := deps.Spawn.Run(deps.Paths.BundledRunner, []string{script}, SpawnRunOptions{
			Env:           cloneEnv(deps.Env),
			CaptureStdout: true,
			Ctx:           options.Ctx,
		})
		if err != nil {
			return "", err
		}
		if result.Status == 0 {
			trimmed := strings.TrimSpace(result.Stdout)
			parts := strings.SplitN(trimmed, "\n", 2)
			builderSlug := parts[0]
			if len(parts) > 1 && parts[1] == "durable-rebuild-held" && options.OnDurableRebuildHeld != nil {
				options.OnDurableRebuildHeld()
			}
			deps.Log("Pre-boot: User identity claimed for " + builderSlug)
			return builderSlug, nil
		}
		if result.Status == identityReboundExit {
			deps.Log(fmt.Sprintf("FATAL: User identity for %s belongs to a rebound VM", options.GatewayID))
			isHeadlessGceVM := deps.Env["GATEWAY_RUNTIME_KIND"] == "gce-vm" &&
				deps.Env["GATEWAY_COMPUTER_DESKTOP"] != "x11"
			if isHeadlessGceVM {
				return "", &BootExitError{ExitCode: 0}
			}
			return "", &BootExitError{ExitCode: identityReboundExit}
		}
		if result.Status == identityFatalExit {
			deps.Log(fmt.Sprintf("FATAL: User identity for %s is unavailable or conflicts with this pod's claim", options.GatewayID))
			return "", &BootExitError{ExitCode: identityFatalExit}
		}
		if options.Ctx != nil && options.Ctx.Err() != nil {
			break
		}
		deps.Log("Pre-boot: User identity unavailable; retrying in 5s...")
		deps.Sleep(options.Ctx, retryDelay)
	}

	return "", &BootExitError{ExitCode: 0}
}

func CleanUserProjectPlaceholders(deps *BootDeps, gatewayClass GatewayClass, ctx context.Context) error {
	if gatewayClass != GatewayClassIsolated {
		return nil
	}
	deps.Log("Pre-boot: removing empty user project placeholders...")
	script := ResolveEntrypoint(deps.Paths, BootEntrypoints.CleanUserProjectPlaceholders)
	result, err := deps.Spawn.Run(deps.Paths.BundledRunner, []string{script}, SpawnRunOptions{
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

func ClaimEphemeralWriterAndRecoverLocks(deps *BootDeps, gatewayClass GatewayClass, ctx context.Context) error {
	if deps.Env["GATEWAY_EPHEMERAL_HOME"] == "true" {
		claimScript := ResolveEntrypoint(deps.Paths, BootEntrypoints.ClaimEphemeralWriter)
		claimResult, err := deps.Spawn.Run(deps.Paths.BundledRunner, []string{claimScript}, SpawnRunOptions{
			Env: cloneEnv(deps.Env),
			Ctx: ctx,
		})
		if err != nil {
			return err
		}
		if claimResult.Status != 0 {
			return &BootExitError{ExitCode: claimResult.Status}
		}
	}

	recoverScript := ResolveEntrypoint(deps.Paths, BootEntrypoints.RecoverLocks)
	recoverEnv := cloneEnv(deps.Env)
	recoverEnv["GATEWAY_CLASS"] = string(gatewayClass)
	recoverResult, err := deps.Spawn.Run(deps.Paths.BundledRunner, []string{recoverScript}, SpawnRunOptions{
		Env: recoverEnv,
		Ctx: ctx,
	})
	if err != nil {
		return err
	}
	if recoverResult.Status != 0 {
		return &BootExitError{ExitCode: recoverResult.Status}
	}
	return nil
}

type runUntilSuccessOptions struct {
	script       string
	args         []string
	extraEnv     map[string]string
	startMessage string
	retryMessage string
	fatalExit    *int
	fatalMessage string
	ctx          context.Context
}

func runUntilSuccess(deps *BootDeps, options runUntilSuccessOptions) error {
	retryDelay := deps.RetryDelay
	if retryDelay <= 0 {
		retryDelay = DefaultRetryDelay
	}
	resolvedScript := ResolveEntrypoint(deps.Paths, options.script)
	fullArgs := append([]string{resolvedScript}, options.args...)
	deps.Log(options.startMessage)

	for options.ctx == nil || options.ctx.Err() == nil {
		env := cloneEnv(deps.Env)
		for k, v := range options.extraEnv {
			env[k] = v
		}
		result, err := deps.Spawn.Run(deps.Paths.BundledRunner, fullArgs, SpawnRunOptions{
			Env: env,
			Ctx: options.ctx,
		})
		if err != nil {
			return err
		}
		if result.Status == 0 {
			return nil
		}
		if options.fatalExit != nil && result.Status == *options.fatalExit {
			if options.fatalMessage != "" {
				deps.Log(options.fatalMessage)
			}
			return &BootExitError{ExitCode: *options.fatalExit}
		}
		if options.ctx != nil && options.ctx.Err() != nil {
			break
		}
		deps.Log(options.retryMessage)
		deps.Sleep(options.ctx, retryDelay)
	}

	return &BootExitError{ExitCode: 0}
}

type RestoreOrSeedOptions struct {
	GatewayClass       GatewayClass
	GatewayID          string
	BuilderSlug        string
	OpenClawConfigPath string
	DurableRebuildHeld bool
	Ctx                context.Context
}

func RestoreOrSeedRuntimeState(deps *BootDeps, options RestoreOrSeedOptions) error {
	if options.GatewayClass == GatewayClassShared {
		if !deps.FS.IsFile(options.OpenClawConfigPath) {
			if err := deps.FS.Mkdir(filepath.Dir(options.OpenClawConfigPath)); err != nil {
				return err
			}
			if err := deps.FS.CopyFile(deps.Paths.OpenClawTemplate, options.OpenClawConfigPath); err != nil {
				return err
			}
			deps.Log(fmt.Sprintf("openclaw.json copied from raw template (gatewayId=%s)", options.GatewayID))
		}
		return nil
	}

	if options.DurableRebuildHeld {
		fatalCode := 1
		return runUntilSuccess(deps, runUntilSuccessOptions{
			script:       BootEntrypoints.PreBootConfig,
			args:         []string{"--durable-rebuild-template", deps.Paths.OpenClawTemplate},
			startMessage: "Pre-boot: preparing the held fresh Builder configuration",
			retryMessage: "Pre-boot: held fresh Builder configuration failed",
			fatalExit:    &fatalCode,
			ctx:          options.Ctx,
		})
	}

	if err := runUntilSuccess(deps, runUntilSuccessOptions{
		script:       BootEntrypoints.SystemConfigRestore,
		startMessage: fmt.Sprintf("Pre-boot: restoring system_config for user slug %s...", options.BuilderSlug),
		retryMessage: "Pre-boot: system_config restore unavailable; retrying in 5s...",
		ctx:          options.Ctx,
	}); err != nil {
		return err
	}

	if err := runUntilSuccess(deps, runUntilSuccessOptions{
		script:       BootEntrypoints.ConfiguredUserBootstrap,
		startMessage: fmt.Sprintf("Pre-boot: hydrating the configured user credential for %s...", options.GatewayID),
		retryMessage: "Pre-boot: configured user credential unavailable; retrying in 5s...",
		ctx:          options.Ctx,
	}); err != nil {
		return err
	}

	var anchorCacheEnv map[string]string
	if deps.FS != nil {
		if cacheDir, err := deps.FS.Mkdtemp(os.TempDir(), "octogee-anchor-cache-"); err == nil && cacheDir != "" {
			defer func() { _ = deps.FS.RmAll(cacheDir) }()
			anchorCacheEnv = map[string]string{
				runtimerestore.PrebootAnchorsCacheEnv: filepath.Join(cacheDir, "anchors.json"),
			}
		}
	}

	fatalRestore := restoreFatalExit
	if err := runUntilSuccess(deps, runUntilSuccessOptions{
		script:       BootEntrypoints.IsolatedRuntimeStateRestore,
		args:         []string{"--defer-builder-store-migration"},
		extraEnv:     anchorCacheEnv,
		startMessage: fmt.Sprintf("Pre-boot: restoring user OpenClaw runtime state for %s...", options.BuilderSlug),
		retryMessage: "Pre-boot: Isolated runtime state restore unavailable; retrying in 5s...",
		fatalExit:    &fatalRestore,
		fatalMessage: "FATAL: Isolated runtime state recovery stopped for a permanent local-state or policy refusal",
		ctx:          options.Ctx,
	}); err != nil {
		return err
	}

	return runUntilSuccess(deps, runUntilSuccessOptions{
		script:       BootEntrypoints.AgentAnchorRestore,
		extraEnv:     anchorCacheEnv,
		startMessage: fmt.Sprintf("Pre-boot: landing recorded PostgreSQL agent anchors for %s...", options.BuilderSlug),
		retryMessage: "Pre-boot: agent anchor record unavailable; retrying in 5s...",
		ctx:          options.Ctx,
	})
}

var _ = time.Second
