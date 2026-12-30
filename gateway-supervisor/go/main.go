package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/agentruntimedirs"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/byosubsyncback"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/classpolicy"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/configureduserbootstrap"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/cronquarantine"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/deskcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/ephemeralwriter"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/exporter"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/gatewayboot"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabrokerprobe"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/githubcliauth"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heldnativeoffline"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/lockrecovery"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/maintgate"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/octoproject"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/openclawboot"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prestopflush"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/projectstorage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/provisioner"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/publishgatewaytoken"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/secretresolver"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sqlitejournals"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/supervise"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/toolchainhydrator"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/userclaim"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/useridentity"
)

type runnerFn func(args []string) int

var subcommands = map[string]runnerFn{
	"secret-resolver":                           secretresolver.Run,
	"clean-user-project-placeholders":           projectstorage.RunCleanPlaceholders,
	"claim-ephemeral-writer":                    ephemeralwriter.Run,
	"recover-restarted-gateway-container-locks": lockrecovery.Run,
	"prepare-project-storage":                   projectstorage.RunPrepareProjectStorage,
	"shared-maintenance-startup":                maintgate.Run,
	"user-claim":                                userclaim.Run,
	"user-identity":                             useridentity.Run,
	"github-cli-auth-hydrate":                   githubcliauth.Run,
	"isolated-toolchain-hydrator":               toolchainhydrator.Run,
	"gitea-broker-probe":                        giteabrokerprobe.Run,
	"openclaw-boot-sentinel":                    openclawboot.Run,
	"source-transfer-stage":                     sourcetransferstage.Run,
	"ensure-configured-agent-runtime-dirs":      agentruntimedirs.Run,
	"isolated-toolchain-command":                toolchainhydrator.RunCommand,
	"octo-desk":                                 deskcontrol.RunOctoDesk,
	"octo-desktop-style":                        deskcontrol.RunOctoDesktopStyle,
	"octo-project":                              octoproject.Run,
	"system-config-restore":                     sysconfig.RunSystemConfigRestoreCommand,
	"system-config-watch":                       sysconfig.RunSystemConfigWatchCommand,
	"byosub-syncback-runner":                    byosubsyncback.RunCommand,
	"configured-user-bootstrap":                 configureduserbootstrap.RunCommand,
	"isolated-runtime-state-restore":            runtimerestore.RunIsolatedRuntimeStateRestoreCommand,
	"agent-anchor-restore":                      runtimerestore.RunAgentAnchorRestoreCommand,
	"octogee-config":                            sysconfig.RunOctogeeConfigCommand,
	"prestop-flush":                             prestopflush.RunCommand,
	"gateway-boot":                              gatewayboot.Run,
	"surge-openclaw-supervisor":                 surgeopenclaw.Run,
	"sync-subscription-profiles":                provisioner.RunProfileSync,
	"held-native-offline-maintenance":           heldnativeoffline.Run,
	"prepare-openclaw-sqlite-journals":          sqlitejournals.Run,
	"pre-boot-config":                           prebootconfig.Run,
	"publish-gateway-token":                     publishgatewaytoken.Run,
	"checkpoint-gateway-schedules":              provisioner.RunCheckpointGatewaySchedules,
	"write-image-agent-schema-descriptor":       runtimerestore.RunWriteImageAgentSchemaDescriptor,
	"migrate-user-stores":                       surgeopenclaw.RunMigrateUserStoresCommand,
	"runner-metrics-exporter":                   exporter.Run,
	"supervise-runner":                          supervise.Run,
	"apply-gateway-class-policy":                classpolicy.Run,
	"quarantine-user-cron-jobs":                 cronquarantine.Run,
}

func init() {
	prestopflush.NativeScheduleCheckpointer = provisioner.CheckpointGatewaySchedulesForSlug
	if provisioner.NativeRunner {
		subcommands["provisioner"] = provisioner.Run
	}
}

func resolveDispatch(argv []string) (runnerFn, []string, int, bool) {
	if len(argv) == 0 {
		return nil, nil, 2, false
	}
	invoked := filepath.Base(argv[0])
	if fn, ok := subcommands[invoked]; ok {
		return fn, argv[1:], 0, true
	}
	if len(argv) >= 3 && argv[1] == "--supports" {
		if _, ok := subcommands[argv[2]]; ok {
			return nil, nil, 0, false
		}
		return nil, nil, 1, false
	}
	if len(argv) == 2 && argv[1] == "--supports" {
		return nil, nil, 1, false
	}
	if len(argv) >= 2 {
		if fn, ok := subcommands[argv[1]]; ok {
			return fn, argv[2:], 0, true
		}
	}
	return nil, nil, 2, false
}

func main() {
	fn, args, code, hasFn := resolveDispatch(os.Args)
	if !hasFn {
		if code == 2 {
			fmt.Fprintln(os.Stderr, "usage: octogee-supervisor [--supports <subcommand> | <subcommand> [args...]]")
		}
		os.Exit(code)
	}
	os.Exit(fn(args))
}
