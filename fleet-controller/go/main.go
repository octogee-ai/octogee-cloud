package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/controller"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

type commandMode int

const (
	cmdUnknown commandMode = iota
	cmdController
	cmdEdgeDefaultBackend
	cmdSweepExpired
	cmdMigrate
	cmdQualifyLegacy
	cmdDesktopPostgres
	cmdVerifyGitea
)

func resolveCommand(args []string) commandMode {
	if len(args) == 1 {
		return cmdController
	}
	if len(args) != 2 {
		return cmdUnknown
	}
	switch args[1] {
	case "desktop-postgres":
		return cmdDesktopPostgres
	case "qualify-legacy-shared-recovery":
		return cmdQualifyLegacy
	case "verify-gitea":
		return cmdVerifyGitea
	case "edge-default-backend":
		return cmdEdgeDefaultBackend
	case "sweep-expired":
		return cmdSweepExpired
	case "migrate-platform-state":
		return cmdMigrate
	case "controller":
		return cmdController
	default:
		return cmdUnknown
	}
}

func run(ctx context.Context, args []string) int {
	mode := resolveCommand(args)
	switch mode {
	case cmdDesktopPostgres:
		if err := runDesktopPostgres(ctx, os.Getenv("PLATFORM_DB_HOST"), os.Getenv("PLATFORM_DB_PORT")); err != nil {
			fmt.Fprintf(os.Stderr, "[desktop-publication] %v\n", err)
			return 1
		}
		return 0
	case cmdQualifyLegacy:
		if err := migration.QualifyLegacySharedRecovery(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("legacy shared recovery qualification passed")
		return 0
	case cmdVerifyGitea:
		return verifyGitea(ctx, os.Getenv, os.Stderr)
	case cmdEdgeDefaultBackend:
		addr := os.Getenv("DEFAULT_BACKEND_ADDR")
		if addr == "" {
			addr = "0.0.0.0:8080"
		}
		if err := controller.RunEdgeDefaultBackend(ctx, addr, nil); err != nil {
			fmt.Fprintf(os.Stderr, "[edge-default-backend] fatal: %s\n", err.Error())
			return 1
		}
		return 0
	case cmdSweepExpired:
		if _, err := controller.RunSweepExpired(ctx, nil, nil, nil, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "[platform-state-expiry] fatal: %s\n", err.Error())
			return 1
		}
		return 0
	case cmdMigrate:
		res, err := controller.RunMigratePlatformState(ctx, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[platform-state-migrate] fatal: %s\n", err.Error())
			return 1
		}
		fmt.Fprintf(os.Stdout, "{\"message\":\"platform state schema is current\",\"version\":%d,\"applied\":%d}\n", res.Version, len(res.Applied))
		return 0
	case cmdController:
		rt, err := controller.Start(ctx, controller.Options{
			SleepConfig: sleepdriver.ConfigFromLookup(os.Getenv),
		})
		if err != nil {
			servicelogger.New("glm-controller").Error("startup failed", servicelogger.Fields{"error": err.Error()})
			return 1
		}
		rt.Wait()
		return 0
	default:
		fmt.Fprintln(os.Stderr, "unsupported controller invocation")
		return 2
	}
}

func verifyGitea(ctx context.Context, env func(string) string, errors io.Writer) int {
	token := env("GIT_API_TOKEN")
	if token == "" {
		fmt.Fprintln(errors, "[verify-gitea] GIT_API_TOKEN is not set")
		return 1
	}
	gitea, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: env("GIT_API_URL"), Token: func() string { return token }})
	if err == nil {
		err = gitea.VerifyPlatformAccess(ctx)
	}
	if err != nil {
		fmt.Fprintf(errors, "[verify-gitea] %v\n", err)
		return 1
	}
	return 0
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	os.Exit(run(ctx, os.Args))
}
