package gatewayboot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/agentruntimedirs"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/configureduserbootstrap"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/ephemeralwriter"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/lockrecovery"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/maintgate"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/openclawboot"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prestopflush"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/projectstorage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sqlitejournals"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/userclaim"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/useridentity"
)

// InProcessCommandFunc executes an octogee-supervisor subcommand directly
// inside the gateway-boot process with an explicit environment and stdout sink.
type InProcessCommandFunc func(ctx context.Context, args []string, env map[string]string, stdout io.Writer) int

func envLookup(env map[string]string) func(string) string {
	if env == nil {
		return os.Getenv
	}
	return func(k string) string {
		return env[k]
	}
}

// ExtractBundledEntrypointStem parses invocations of bundled-entrypoint-runner.sh
// targeting a canonical */entrypoints/<stem>.ts script into (stem, subArgs, true).
func ExtractBundledEntrypointStem(command string, args []string) (string, []string, bool) {
	if filepath.Base(command) != "bundled-entrypoint-runner.sh" || len(args) == 0 {
		return "", nil, false
	}
	script := args[0]
	if !strings.HasSuffix(script, ".ts") || filepath.Base(filepath.Dir(script)) != "entrypoints" {
		return "", nil, false
	}
	stem := strings.TrimSuffix(filepath.Base(script), ".ts")
	if stem == "" {
		return "", nil, false
	}
	return stem, args[1:], true
}

func defaultInProcessCommands() map[string]InProcessCommandFunc {
	return map[string]InProcessCommandFunc{
		"shared-maintenance-startup": func(ctx context.Context, _ []string, env map[string]string, _ io.Writer) int {
			return maintgate.RunWithEnv(ctx, envLookup(env))
		},
		"user-identity": func(ctx context.Context, _ []string, env map[string]string, stdout io.Writer) int {
			return useridentity.Execute(ctx, useridentity.Dependencies{
				LookupEnv: envLookup(env),
				Stdout:    stdout,
				Stderr:    os.Stderr,
			})
		},
		"clean-user-project-placeholders": func(ctx context.Context, _ []string, env map[string]string, _ io.Writer) int {
			if ctx.Err() != nil {
				return 1
			}
			return projectstorage.RunCleanPlaceholdersWithEnv(envLookup(env))
		},
		"claim-ephemeral-writer": func(ctx context.Context, _ []string, env map[string]string, _ io.Writer) int {
			return ephemeralwriter.RunWithEnv(ctx, envLookup(env))
		},
		"recover-restarted-gateway-container-locks": func(ctx context.Context, _ []string, env map[string]string, _ io.Writer) int {
			if ctx.Err() != nil {
				return 1
			}
			return lockrecovery.RunWithEnv(env)
		},
		"system-config-restore": func(ctx context.Context, _ []string, env map[string]string, _ io.Writer) int {
			if ctx.Err() != nil {
				return 1
			}
			logger := servicelogger.New("system-config-restore")
			if _, err := sysconfig.RunSystemConfigRestore(envLookup(env), logger.Info, sysconfig.RestoreSystemConfigForSlug); err != nil {
				logger.Error(fmt.Sprintf("[system_config] Fatal: %v", err))
				return 1
			}
			return 0
		},
		"configured-user-bootstrap": func(ctx context.Context, _ []string, env map[string]string, _ io.Writer) int {
			logger := servicelogger.New("configured-builder-bootstrap")
			if err := configureduserbootstrap.Run(ctx, envLookup(env), configureduserbootstrap.Dependencies{}); err != nil {
				logger.Error(fmt.Sprintf("[configured-builder-bootstrap] Fatal: %v", err))
				return 1
			}
			return 0
		},
		"isolated-runtime-state-restore": func(ctx context.Context, args []string, env map[string]string, _ io.Writer) int {
			deferMigration := false
			for _, arg := range args {
				if arg == "--defer-builder-store-migration" {
					deferMigration = true
				}
			}
			logger := servicelogger.New("builder-runtime-state-restore")
			err := runtimerestore.RunIsolatedRuntimeStateRestore(ctx, runtimerestore.IsolatedRuntimeStateRestoreDeps{
				LookupEnv:      envLookup(env),
				DeferMigration: deferMigration,
				Log:            logger.Info,
			})
			if err != nil {
				logger.Error(fmt.Sprintf("[runtime-state] restore failed: %v", err))
				var policyErr *runtimerestore.UserStatePolicyError
				if errors.As(err, &policyErr) {
					return 2
				}
				return 1
			}
			return 0
		},
		"agent-anchor-restore": func(ctx context.Context, _ []string, env map[string]string, _ io.Writer) int {
			logger := servicelogger.New("agent-anchor-restore")
			if _, err := runtimerestore.RunAgentAnchorRestore(ctx, runtimerestore.AgentAnchorRestoreInput{
				LookupEnv: envLookup(env),
				Log:       logger.Info,
			}); err != nil {
				logger.Error(fmt.Sprintf("[agent-anchors] restore failed: %v", err))
				return 1
			}
			return 0
		},
		"pre-boot-config": func(ctx context.Context, args []string, env map[string]string, _ io.Writer) int {
			logger := servicelogger.New("pre-boot-config")
			if err := prebootconfig.Execute(ctx, args, prebootconfig.Dependencies{
				LookupEnv: envLookup(env),
				Logger:    logger,
			}); err != nil {
				logger.Error("[pre-boot] Fatal: " + err.Error())
				return 1
			}
			return 0
		},
		"ensure-configured-agent-runtime-dirs": func(ctx context.Context, _ []string, env map[string]string, _ io.Writer) int {
			if ctx.Err() != nil {
				return 1
			}
			return agentruntimedirs.RunWithIO(envLookup(env), os.Stderr)
		},
		"user-claim": func(ctx context.Context, args []string, env map[string]string, _ io.Writer) int {
			if ctx.Err() != nil {
				return 1
			}
			return userclaim.Execute(args, envLookup(env), nil, nil)
		},
		"prepare-openclaw-sqlite-journals": func(ctx context.Context, _ []string, env map[string]string, _ io.Writer) int {
			if ctx.Err() != nil {
				return 1
			}
			return sqlitejournals.RunWithIO(envLookup(env), os.Stderr)
		},
		"openclaw-boot-sentinel": func(ctx context.Context, args []string, env map[string]string, _ io.Writer) int {
			return openclawboot.RunWithIO(ctx, args, openclawboot.Options{
				LookupEnv: envLookup(env),
			}, os.Stderr)
		},
		"prestop-flush": func(ctx context.Context, _ []string, env map[string]string, _ io.Writer) int {
			logger := servicelogger.New("prestop-flush")
			res, err := prestopflush.RunFullFlush(ctx, prestopflush.FullFlushOptions{
				LookupEnv: envLookup(env),
				Log:       logger.Info,
			})
			if err != nil {
				logger.Error(fmt.Sprintf("prestop-flush fatal: %v", err))
				return 1
			}
			if !res.OK {
				return 1
			}
			return 0
		},
	}
}
