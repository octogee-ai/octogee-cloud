package useridentity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const (
	FatalExit   = 2
	ReboundExit = 72
)

type BootResult struct {
	ExitCode           int
	BuilderSlug        string
	DurableRebuildHeld bool
}

type BootInput struct {
	LookupEnv     func(string) string
	FetchIdentity func(context.Context) (*identity.UserIdentity, error)
	Now           func() int64
	Log           func(string)
}

func ResolveUserIdentityBoot(ctx context.Context, input BootInput) (BootResult, error) {
	lookup := input.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	now := input.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	logFn := input.Log
	if logFn == nil {
		logFn = func(string) {}
	}

	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	if gatewayID == "" {
		logFn("[builder-identity] FATAL: GATEWAY_ID is required")
		return BootResult{ExitCode: FatalExit}, nil
	}

	id, err := input.FetchIdentity(ctx)
	if err != nil {
		if fleetbroker.IsGatewayBindingMismatch(err) {
			logFn(fmt.Sprintf("[builder-identity] FATAL: gateway %s does not match the bound gateway", gatewayID))
			return BootResult{ExitCode: ReboundExit}, nil
		}
		logFn(fmt.Sprintf("[builder-identity] broker read failed: %s", err.Error()))
		return BootResult{ExitCode: 1}, nil
	}

	openclawDir := strings.TrimSpace(lookup("OPENCLAW_DIR"))
	if openclawDir == "" {
		openclawDir = identity.DefaultOpenClawDir
	}
	if id.State == "unavailable" {
		logFn(fmt.Sprintf("[builder-identity] FATAL: gateway %s has no claimed user: unavailable (%s)", gatewayID, id.Reason))
		return BootResult{ExitCode: FatalExit}, nil
	}

	claim, err := identity.WriteUserClaim(openclawDir, identity.UserClaimFromIdentity(*id, now()))
	if err != nil {
		var claimErr *identity.UserClaimError
		if errors.As(err, &claimErr) {
			logFn(fmt.Sprintf("[builder-identity] FATAL: %s", claimErr.Message))
			return BootResult{ExitCode: FatalExit}, nil
		}
		return BootResult{ExitCode: FatalExit}, err
	}

	if id.BootMode == "prelaunch" || id.BootMode == "activating" {
		if _, err := sysconfiglease.DisableSystemConfigWatch(ctx, openclawDir, claim.BuilderSlug, sysconfiglease.WatchFenceOptions{
			RuntimeProjection: true,
		}); err != nil {
			return BootResult{ExitCode: FatalExit}, err
		}
	}

	return BootResult{
		ExitCode:           0,
		BuilderSlug:        claim.BuilderSlug,
		DurableRebuildHeld: id.BootMode == "durable-rebuild-held",
	}, nil
}

func RunEntrypoint(ctx context.Context, input BootInput, stdout io.Writer) (int, error) {
	res, err := ResolveUserIdentityBoot(ctx, input)
	if err != nil {
		return FatalExit, err
	}
	if res.ExitCode != 0 {
		return res.ExitCode, nil
	}
	out := res.BuilderSlug + "\n"
	if res.DurableRebuildHeld {
		out += "durable-rebuild-held\n"
	}
	if _, err := io.WriteString(stdout, out); err != nil {
		return FatalExit, err
	}
	return 0, nil
}

type Broker interface {
	BuilderIdentity(ctx context.Context, opts fleetbroker.BuilderIdentityOptions) (*identity.UserIdentity, error)
}

type Dependencies struct {
	LookupEnv func(string) string
	NewBroker func(gatewayID string) Broker
	Now       func() int64
	Stdout    io.Writer
	Stderr    io.Writer
}

func Execute(ctx context.Context, deps Dependencies) int {
	lookup := deps.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	stdout := deps.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := deps.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	logFn := func(msg string) {
		fmt.Fprintln(stderr, msg)
	}

	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	var broker Broker
	if deps.NewBroker != nil {
		broker = deps.NewBroker(gatewayID)
	} else {
		broker = fleetbroker.NewClient(gatewayID, "", fleetbroker.ClientOptions{
			LookupEnv:  lookup,
			HTTPClient: &http.Client{},
		})
	}

	code, err := RunEntrypoint(ctx, BootInput{
		LookupEnv: lookup,
		FetchIdentity: func(c context.Context) (*identity.UserIdentity, error) {
			runtimeKind := lookup("GATEWAY_RUNTIME_KIND")
			vmBoot := runtimeKind == "gce-vm"
			nativeBoot := vmBoot || runtimeKind == "cluster"
			id, err := broker.BuilderIdentity(c, fleetbroker.BuilderIdentityOptions{
				NativeBoot:         nativeBoot,
				DurableRebuildHeld: vmBoot,
			})
			if err != nil {
				return nil, err
			}
			return id, nil
		},
		Now: deps.Now,
		Log: logFn,
	}, stdout)
	if err != nil {
		logFn(fmt.Sprintf("[builder-identity] FATAL: %s", err.Error()))
		return FatalExit
	}
	return code
}

func Run(_ []string) int {
	return Execute(context.Background(), Dependencies{})
}
