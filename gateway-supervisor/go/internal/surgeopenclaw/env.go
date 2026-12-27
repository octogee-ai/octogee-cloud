package surgeopenclaw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

const openClawStackTraceLimit = "--stack-trace-limit=50"

func IsPerUserControlIdentity(env map[string]string) bool {
	return strings.TrimSpace(env["OPENCLAW_CONTROL_IDENTITY"]) == "per-user"
}

func OpenClawProcessEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env)+2)
	for k, v := range env {
		out[k] = v
	}
	out["OPENCLAW_DEBUG"] = "1"
	trimmedOpts := strings.TrimSpace(env["NODE_OPTIONS"])
	if trimmedOpts != "" {
		out["NODE_OPTIONS"] = trimmedOpts + " " + openClawStackTraceLimit
	} else {
		out["NODE_OPTIONS"] = openClawStackTraceLimit
	}
	if !IsPerUserControlIdentity(env) {
		return out
	}
	podToken := out["OPENCLAW_GATEWAY_TOKEN"]
	delete(out, "OPENCLAW_GATEWAY_TOKEN")
	isLocalDesktopDirect := env["GATEWAY_RUNTIME_KIND"] == "gce-vm" ||
		(identity.IsIsolatedGatewayClassValue(env["GATEWAY_CLASS"]) &&
			env["GATEWAY_RUNTIME_KIND"] == "cluster" &&
			env["GATEWAY_COMPUTER_DESKTOP"] == "x11")
	if isLocalDesktopDirect && podToken != "" {
		out["OPENCLAW_GATEWAY_PASSWORD"] = podToken
	}
	return out
}

type BootMode struct {
	prelaunchVM           *identity.UserIdentity
	PrelaunchBoot         bool
	DurableRebuildHeld    bool
	ActivationMigrationID string
	UserAuthorityKey      string
}

func isolatedRuntime(env map[string]string) bool {
	return env["GATEWAY_RUNTIME_KIND"] == "gce-vm" ||
		(identity.IsIsolatedGatewayClassValue(env["GATEWAY_CLASS"]) && env["GATEWAY_RUNTIME_KIND"] == "cluster")
}

func userAllocationKey(id *identity.UserIdentity) string {
	var lease any
	if id.LeaseID != nil {
		lease = *id.LeaseID
	}
	var gen any
	if id.Generation != nil {
		gen = *id.Generation
	}
	raw, _ := json.Marshal([]any{id.GatewayID, id.OwnerUID, id.BuilderSlug, lease, gen})
	return string(raw)
}

func UserBootMode(
	ctx context.Context,
	env map[string]string,
	readIdentity func(context.Context) (*identity.UserIdentity, error),
) (BootMode, error) {
	if !isolatedRuntime(env) {
		return BootMode{PrelaunchBoot: false}, nil
	}
	id, err := readIdentity(ctx)
	if err != nil {
		return BootMode{}, err
	}
	if id == nil || id.State != "claimed" || id.BootMode == "" {
		return BootMode{}, errors.New("Native user boot mode is unavailable")
	}
	var prelaunchVM *identity.UserIdentity
	if env["GATEWAY_RUNTIME_KIND"] == "gce-vm" && id.BootMode == "prelaunch" {
		prelaunchVM = id
	}
	return BootMode{
		prelaunchVM:           prelaunchVM,
		PrelaunchBoot:         id.BootMode == "prelaunch",
		DurableRebuildHeld:    id.BootMode == "durable-rebuild-held",
		ActivationMigrationID: id.ActivationMigrationID,
		UserAuthorityKey:      userAllocationKey(id),
	}, nil
}

func readUserAllocation(
	ctx context.Context,
	env map[string]string,
	readIdentity func(context.Context) (*identity.UserIdentity, error),
) (string, bool, error) {
	if !isolatedRuntime(env) {
		return "", false, nil
	}
	id, err := readIdentity(ctx)
	if err != nil {
		return "", false, err
	}
	if id == nil || id.State != "claimed" {
		reason := ""
		if id != nil {
			reason = id.Reason
		}
		return "", false, fmt.Errorf("User allocation is unavailable: %s", reason)
	}
	return userAllocationKey(id), true, nil
}

func UserAuthorityReaders(
	env map[string]string,
	readIdentity func(ctx context.Context, nativeBoot bool) (*identity.UserIdentity, error),
) (readBootMode func(context.Context) (BootMode, error), readAllocationAuthority func(context.Context) (string, bool, error)) {
	readBootMode = func(ctx context.Context) (BootMode, error) {
		return UserBootMode(ctx, env, func(c context.Context) (*identity.UserIdentity, error) {
			return readIdentity(c, true)
		})
	}
	readAllocationAuthority = func(ctx context.Context) (string, bool, error) {
		return readUserAllocation(ctx, env, func(c context.Context) (*identity.UserIdentity, error) {
			return readIdentity(c, false)
		})
	}
	return readBootMode, readAllocationAuthority
}
