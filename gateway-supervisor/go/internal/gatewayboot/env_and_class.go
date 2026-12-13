package gatewayboot

import (
	"path/filepath"
	"strings"
)

const bannerLine = "████████████████████████████████████████████████████████████████"

type ValidatedBootEnv struct {
	GatewayClass   GatewayClass
	GatewayProfile GatewayProfile
	OpenClawDir    string
}

func DualReadGatewayClass(raw string) string {
	if raw == "builder" {
		return string(GatewayClassIsolated)
	}
	return raw
}

func ResolveRawGatewayClass(env map[string]string) string {
	raw := env["GATEWAY_CLASS"]
	if raw == "" {
		raw = string(GatewayClassShared)
	}
	return DualReadGatewayClass(raw)
}

func PrepareBaseEnvAndValidate(deps *BootDeps) (ValidatedBootEnv, error) {
	openclawDir := deps.Paths.OpenClawDir
	deps.Env["OPENCLAW_DIR"] = openclawDir
	deps.Env["OPENCLAW_STATE_DIR"] = openclawDir

	if deps.Env["GATEWAY_EPHEMERAL_HOME"] == "true" {
		if err := deps.FS.RmAll(filepath.Join(openclawDir, "prestop-finished")); err != nil {
			return ValidatedBootEnv{}, err
		}
	}

	effectiveClass := ResolveRawGatewayClass(deps.Env)
	if effectiveClass != string(GatewayClassShared) && effectiveClass != string(GatewayClassIsolated) {
		deps.Stderr("FATAL: GATEWAY_CLASS must be shared or isolated\n")
		return ValidatedBootEnv{}, &BootExitError{ExitCode: 1}
	}

	rawProfile := deps.Env["GATEWAY_PROFILE"]
	if rawProfile == "" {
		rawProfile = string(GatewayProfileStandard)
	}
	effectiveProfile := DualReadGatewayClass(rawProfile)
	if effectiveProfile != string(GatewayProfileStandard) && effectiveProfile != string(GatewayClassIsolated) {
		deps.Stderr("FATAL: GATEWAY_PROFILE must be standard or isolated\n")
		return ValidatedBootEnv{}, &BootExitError{ExitCode: 1}
	}

	return ValidatedBootEnv{
		GatewayClass:   GatewayClass(effectiveClass),
		GatewayProfile: GatewayProfile(effectiveProfile),
		OpenClawDir:    openclawDir,
	}, nil
}

func ConfigureRuntimeEnv(deps *BootDeps, gatewayClass GatewayClass, openclawDir string) (string, error) {
	if _, ok := deps.Env["MM_URL"]; !ok {
		deps.Env["MM_URL"] = ""
	}
	if _, ok := deps.Env["MM_INTERACTIONS_CALLBACK_BASE_URL"]; !ok {
		deps.Env["MM_INTERACTIONS_CALLBACK_BASE_URL"] = ""
	}
	if _, ok := deps.Env["MM_INTERACTIONS_ALLOWED_SOURCE_IPS"]; !ok {
		deps.Env["MM_INTERACTIONS_ALLOWED_SOURCE_IPS"] = ""
	}

	token := deps.Env["OPENCLAW_GATEWAY_TOKEN"]
	if token == "" {
		lines := []string{
			bannerLine,
			"FATAL: OPENCLAW_GATEWAY_TOKEN is empty or unset.",
			"The chart's secretKeyRef → gateway-auth-token-<gatewayId> didn't",
			"resolve. Likely causes:",
			"  - The fleet controller hasn't created the K8s secret yet (check glmGateways/<id>)",
			"  - The chart's env block was edited to omit OPENCLAW_GATEWAY_TOKEN",
			"  - The K8s secret was deleted out-of-band",
			bannerLine,
		}
		deps.Stderr(strings.Join(lines, "\n") + "\n")
		return "", &BootExitError{ExitCode: 1}
	}

	deps.Env["OCTOGEE_POD_RELAY_TOKEN"] = token

	var openclawConfigPath string
	if gatewayClass != GatewayClassShared {
		openclawConfigPath = filepath.Join(openclawDir, "system_config", "openclaw.json")
	} else if p := deps.Env["OPENCLAW_CONFIG_PATH"]; p != "" {
		openclawConfigPath = p
	} else {
		openclawConfigPath = filepath.Join(openclawDir, "openclaw.json")
	}
	deps.Env["OPENCLAW_CONFIG_PATH"] = openclawConfigPath

	return openclawConfigPath, nil
}
