package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/controller"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

type commandMode int

const (
	cmdUnknown commandMode = iota
	cmdController
	cmdEdgeDefaultBackend
	cmdSweepExpired
	cmdMigrate
	cmdQualifyLegacy
)

func resolveCommand(args []string) commandMode {
	if len(args) == 0 {
		return cmdController
	}
	base := filepath.Base(args[0])
	rest := args[1:]

	if base != "tini" && base != "node" {
		if len(rest) == 0 {
			return cmdController
		}
		switch rest[0] {
		case "qualify-legacy-shared-recovery":
			return cmdQualifyLegacy
		case "edge-default-backend":
			return cmdEdgeDefaultBackend
		case "sweep-expired":
			return cmdSweepExpired
		case "migrate-platform-state":
			return cmdMigrate
		case "controller":
			return cmdController
		default:
			if strings.HasSuffix(rest[len(rest)-1], "dist/fleet-controller/src/main.js") {
				return cmdController
			}
			if strings.HasSuffix(rest[len(rest)-1], "dist/fleet-controller/src/platform-state-migrate.js") {
				return cmdMigrate
			}
			return cmdUnknown
		}
	}

	if base == "tini" {
		for len(rest) > 0 {
			if rest[0] == "--" {
				rest = rest[1:]
				break
			}
			if strings.HasPrefix(rest[0], "-") {
				rest = rest[1:]
				continue
			}
			break
		}
		if len(rest) == 0 {
			return cmdUnknown
		}
		if filepath.Base(rest[0]) != "node" {
			return cmdUnknown
		}
		rest = rest[1:]
	}

	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if arg == "-e" || arg == "--eval" {
			if i+1 >= len(rest) {
				return cmdUnknown
			}
			script := rest[i+1]
			if strings.Contains(script, "/healthz") && strings.Contains(script, "404 not found") {
				return cmdEdgeDefaultBackend
			}
			if strings.Contains(script, "sweepExpired") {
				return cmdSweepExpired
			}
			return cmdUnknown
		}
		if strings.HasPrefix(arg, "--eval=") {
			script := strings.TrimPrefix(arg, "--eval=")
			if strings.Contains(script, "sweepExpired") {
				return cmdSweepExpired
			}
			return cmdUnknown
		}
	}

	for i := len(rest) - 1; i >= 0; i-- {
		arg := rest[i]
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if strings.HasSuffix(arg, "dist/fleet-controller/src/main.js") {
			return cmdController
		}
		if strings.HasSuffix(arg, "dist/fleet-controller/src/platform-state-migrate.js") {
			return cmdMigrate
		}
		return cmdUnknown
	}
	return cmdUnknown
}

func run(ctx context.Context, args []string) int {
	mode := resolveCommand(args)
	switch mode {
	case cmdQualifyLegacy:
		if err := migration.QualifyLegacySharedRecovery(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("legacy shared recovery qualification passed")
		return 0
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
		rt, err := controller.Start(ctx, controller.Options{})
		if err != nil {
			fmt.Fprintf(os.Stderr, "[glm-controller] startup failed: %s\n", err.Error())
			return 1
		}
		rt.Wait()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unsupported invocation: %v\n", args)
		return 2
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	os.Exit(run(ctx, os.Args))
}
