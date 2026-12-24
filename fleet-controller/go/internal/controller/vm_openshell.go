package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

const (
	builderOpenShellDesktopEnv                 = "OCTOGEE_BUILDER_OPENSHELL_DESKTOP_IMAGE"
	builderOpenShellReceiptEnv                 = "OCTOGEE_BUILDER_OPENSHELL_RECEIPT_SHA256"
	builderOpenShellDefaultImageEnv            = "OCTOGEE_BUILDER_OPENSHELL_DEFAULT_IMAGE"
	builderOpenShellEnabledEnv                 = "OCTOGEE_BUILDER_OPENSHELL_ENABLED"
	builderOpenShellGatewaysEnv                = "OCTOGEE_BUILDER_OPENSHELL_GATEWAYS"
	builderOpenShellConfigJSONEnv              = "OCTOGEE_BUILDER_OPENSHELL_CONFIG_JSON"
	builderOpenShellImageEnv                   = "OCTOGEE_BUILDER_OPENSHELL_IMAGE"
	builderOpenShellWorkspaceEnv               = "OCTOGEE_BUILDER_OPENSHELL_WORKSPACE"
	builderOpenShellModeEnv                    = "OCTOGEE_BUILDER_OPENSHELL_MODE"
	builderOpenShellScopeEnv                   = "OCTOGEE_BUILDER_OPENSHELL_SCOPE"
	builderOpenShellWorkspaceAccessEnv         = "OCTOGEE_BUILDER_OPENSHELL_WORKSPACE_ACCESS"
	builderOpenShellGatewayEnv                 = "OCTOGEE_BUILDER_OPENSHELL_GATEWAY"
	builderOpenShellGatewayEndpointEnv         = "OCTOGEE_BUILDER_OPENSHELL_GATEWAY_ENDPOINT"
	builderOpenShellCommandEnv                 = "OCTOGEE_BUILDER_OPENSHELL_COMMAND"
	builderOpenShellPolicyPathEnv              = "OCTOGEE_BUILDER_OPENSHELL_POLICY_PATH"
	builderOpenShellProvidersEnv               = "OCTOGEE_BUILDER_OPENSHELL_PROVIDERS"
	builderOpenShellRemoteWorkspaceDirEnv      = "OCTOGEE_BUILDER_OPENSHELL_REMOTE_WORKSPACE_DIR"
	builderOpenShellRemoteAgentWorkspaceDirEnv = "OCTOGEE_BUILDER_OPENSHELL_REMOTE_AGENT_WORKSPACE_DIR"
	builderOpenShellTimeoutSecondsEnv          = "OCTOGEE_BUILDER_OPENSHELL_TIMEOUT_SECONDS"
	builderOpenShellGPUEnv                     = "OCTOGEE_BUILDER_OPENSHELL_GPU"
)

func parseOptionalBoolEnv(env map[string]string, key string) (value bool, set bool, err error) {
	raw := strings.TrimSpace(env[key])
	if raw == "" {
		return false, false, nil
	}
	switch strings.ToLower(raw) {
	case "true", "1":
		return true, true, nil
	case "false", "0":
		return false, true, nil
	default:
		return false, true, fmt.Errorf("invalid %s value %q (expected true or false)", key, raw)
	}
}

func gatewayAllowedForOpenShell(allowlist, gatewayID string) bool {
	trimmed := strings.TrimSpace(allowlist)
	if trimmed == "" {
		return true
	}
	for _, entry := range strings.Split(trimmed, ",") {
		if id := strings.TrimSpace(entry); id != "" && id == gatewayID {
			return true
		}
	}
	return false
}

// A default sandbox image is not authorization to enroll arbitrary hosts.
// The chart scopes qualified Builder rollout to named gateways.
func ownerOpenShellAllowed(env map[string]string, id string) bool {
	enabled, set, err := parseOptionalBoolEnv(env, builderOpenShellEnabledEnv)
	ids := env[builderOpenShellGatewaysEnv]
	return err == nil && (!set || enabled) && strings.TrimSpace(ids) != "" && gatewayAllowedForOpenShell(ids, id)
}

func decodeOpenShellRawAny(raw any) (*helm.OpenShellConfig, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid openshell config: %w", err)
	}
	return helm.DecodeOpenShellConfigJSON(b)
}

func decodeOpenShellAny(raw any) (*helm.OpenShellConfig, error) {
	return decodeOpenShellAnyAt(raw, time.Now().UnixMilli())
}

func decodeOpenShellAnyAt(raw any, nowMs int64) (*helm.OpenShellConfig, error) {
	cfg, err := decodeOpenShellRawAny(raw)
	if err != nil {
		return nil, err
	}
	return helm.NormalizeOpenShellConfigAt(cfg, nowMs)
}

func extractOpenShellRawFromVMSpecJSON(vmSpecRaw string) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(vmSpecRaw)
	if trimmed == "" {
		return nil, nil
	}
	if !strings.HasPrefix(trimmed, "{") {
		return nil, errors.New("invalid GATEWAY_VM_SPEC_JSON: must be a JSON object")
	}
	var envelope struct {
		OpenShell json.RawMessage `json:"openshell"`
	}
	if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
		return nil, fmt.Errorf("invalid GATEWAY_VM_SPEC_JSON: %w", err)
	}
	raw := bytes.TrimSpace(envelope.OpenShell)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	return raw, nil
}

// resolveBuilderOpenShellConfig resolves the strictly opt-in OpenShell runtime
// bundle configuration for a dedicated Builder VM. When OpenShell is not opted
// into via per-gateway vmSpec, GATEWAY_VM_SPEC_JSON, or controller environment
// variables, it returns (nil, nil) so non-OpenShell VM bundles remain unchanged.
// Explicit OCTOGEE_BUILDER_OPENSHELL_ENABLED=false acts as a global kill switch
// and OCTOGEE_BUILDER_OPENSHELL_GATEWAYS restricts opt-in across all sources
// including per-gateway registryVMSpec["openshell"].
func resolveBuilderOpenShellConfig(env map[string]string, gatewayID, vmSpecRaw string, registryVMSpec map[string]any) (*helm.OpenShellConfig, error) {
	return resolveBuilderOpenShellConfigAt(env, gatewayID, vmSpecRaw, registryVMSpec, time.Now().UnixMilli())
}

func resolveBuilderOpenShellConfigAt(env map[string]string, gatewayID, vmSpecRaw string, registryVMSpec map[string]any, nowMs int64) (*helm.OpenShellConfig, error) {
	enabled, enabledSet, err := parseOptionalBoolEnv(env, builderOpenShellEnabledEnv)
	if err != nil {
		return nil, err
	}
	specOpenShellRaw, err := extractOpenShellRawFromVMSpecJSON(vmSpecRaw)
	if err != nil {
		return nil, err
	}
	if enabledSet && !enabled {
		return nil, nil
	}
	// When hosted owner controls are configured, removing the canary
	// must also withdraw saved owner settings.
	if strings.TrimSpace(env[builderOpenShellDefaultImageEnv]) != "" && !ownerOpenShellAllowed(env, gatewayID) {
		return nil, nil
	}
	if !gatewayAllowedForOpenShell(env[builderOpenShellGatewaysEnv], gatewayID) {
		return nil, nil
	}

	var cfg helm.OpenShellConfig
	hasBase := false
	if len(specOpenShellRaw) > 0 {
		specCfg, err := helm.DecodeOpenShellConfigJSON(specOpenShellRaw)
		if err != nil {
			return nil, err
		}
		cfg = *specCfg
		hasBase = true
	}
	if enabled {
		if rawJSON := strings.TrimSpace(env[builderOpenShellConfigJSONEnv]); rawJSON != "" {
			parsed, err := helm.DecodeOpenShellConfigJSON([]byte(rawJSON))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", builderOpenShellConfigJSONEnv, err)
			}
			cfg = *parsed
			hasBase = true
		}
	}
	if registryVMSpec != nil {
		if raw, exists := registryVMSpec["openshell"]; exists && raw != nil {
			regCfg, err := decodeOpenShellRawAny(raw)
			if err != nil {
				return nil, err
			}
			if regCfg.Enabled != nil && !*regCfg.Enabled {
				return nil, nil
			}
			cfg = *regCfg
			hasBase = true
		}
	}
	if hasBase && cfg.Enabled != nil && !*cfg.Enabled {
		return nil, nil
	}
	if !enabled && !hasBase {
		return nil, nil
	}

	if v := strings.TrimSpace(env[builderOpenShellImageEnv]); v != "" {
		cfg.Image = v
	}
	if v := strings.TrimSpace(env[builderOpenShellWorkspaceEnv]); v != "" {
		cfg.Workspace = v
	}
	if v := strings.TrimSpace(env[builderOpenShellModeEnv]); v != "" {
		cfg.Mode = v
	}
	if v := strings.TrimSpace(env[builderOpenShellScopeEnv]); v != "" {
		cfg.Scope = v
	}
	if v := strings.TrimSpace(env[builderOpenShellWorkspaceAccessEnv]); v != "" {
		cfg.WorkspaceAccess = v
	}
	if v := strings.TrimSpace(env[builderOpenShellGatewayEnv]); v != "" {
		cfg.Gateway = v
	}
	if v := strings.TrimSpace(env[builderOpenShellGatewayEndpointEnv]); v != "" {
		cfg.GatewayEndpoint = v
	}
	if v := strings.TrimSpace(env[builderOpenShellCommandEnv]); v != "" {
		cfg.Command = v
	}
	if v := strings.TrimSpace(env[builderOpenShellPolicyPathEnv]); v != "" {
		cfg.PolicyPath = v
	}
	if v := strings.TrimSpace(env[builderOpenShellProvidersEnv]); v != "" {
		parts := strings.Split(v, ",")
		providers := make([]string, 0, len(parts))
		for _, part := range parts {
			if p := strings.TrimSpace(part); p != "" {
				providers = append(providers, p)
			}
		}
		cfg.Providers = providers
	}
	if v := strings.TrimSpace(env[builderOpenShellRemoteWorkspaceDirEnv]); v != "" {
		cfg.RemoteWorkspaceDir = v
	}
	if v := strings.TrimSpace(env[builderOpenShellRemoteAgentWorkspaceDirEnv]); v != "" {
		cfg.RemoteAgentWorkspaceDir = v
	}
	if v := strings.TrimSpace(env[builderOpenShellTimeoutSecondsEnv]); v != "" {
		n, convErr := strconv.Atoi(v)
		if convErr != nil || n <= 0 {
			return nil, fmt.Errorf("invalid %s value %q (expected positive integer)", builderOpenShellTimeoutSecondsEnv, v)
		}
		cfg.TimeoutSeconds = n
	}
	if gpu, gpuSet, gpuErr := parseOptionalBoolEnv(env, builderOpenShellGPUEnv); gpuErr != nil {
		return nil, gpuErr
	} else if gpuSet {
		cfg.GPU = gpu
	}

	if cfg.Gateway == "" && cfg.GatewayEndpoint == "" {
		cfg.Gateway = helm.OpenShellLocalGateway
		cfg.GatewayEndpoint = helm.OpenShellLocalEndpoint
	}
	if receipt, desktop := env[builderOpenShellReceiptEnv], env[builderOpenShellDesktopEnv]; receipt != "" || desktop != "" {
		if !receiptDigest.MatchString(receipt) || !qualifiedDesktop.MatchString(desktop) {
			return nil, errors.New("OpenShell receipt and qualified desktop image must both be set and valid")
		}
	}
	return helm.NormalizeOpenShellConfigAt(&cfg, nowMs)
}

func (d *deploymentReconciler) vmReleaseOptions(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, rel *platformstate.GatewayRelease) (helm.UpsertInstanceOpts, *helm.OpenShellConfig, error) {
	opts, _, err := d.releaseOptions(ctx, root, rel)
	if err != nil {
		return helm.UpsertInstanceOpts{}, nil, err
	}
	var registryVMSpec map[string]any
	if rt != nil {
		registryVMSpec = rt.VMSpec
	}
	openshellCfg, err := resolveBuilderOpenShellConfigAt(d.env, root.GatewayID, d.env["GATEWAY_VM_SPEC_JSON"], registryVMSpec, d.now().UnixMilli())
	if err != nil {
		return helm.UpsertInstanceOpts{}, nil, err
	}
	if openshellCfg != nil {
		opts.OpenShell = openshellCfg
		opts.DeploymentIntentFingerprint = convergence.GatewayDeploymentIntentFingerprint(opts)
	}
	return opts, openshellCfg, nil
}

func bundleOpenShellMatches(bundle map[string]any, desired *helm.OpenShellConfig) bool {
	return bundleOpenShellMatchesAt(bundle, desired, time.Now().UnixMilli())
}

func bundleOpenShellMatchesAt(bundle map[string]any, desired *helm.OpenShellConfig, nowMs int64) bool {
	if bundle == nil {
		return desired == nil
	}
	raw, exists := bundle["openshell"]
	if !exists || raw == nil {
		return desired == nil
	}
	if desired == nil {
		return false
	}
	actual, err := decodeOpenShellAnyAt(raw, nowMs)
	if err != nil {
		return false
	}
	return helm.CanonicalFingerprint(actual) == helm.CanonicalFingerprint(desired)
}

func canConvergeOpenShellInPlace(root platformstate.GatewayRoot, previous map[string]any, rel *platformstate.GatewayRelease, bridge string, desiredOpenShell *helm.OpenShellConfig, nowMs int64) bool {
	return previous != nil &&
		verifyPinnedBundle(root, previous, rel, bridge) == nil &&
		!bundleOpenShellMatchesAt(previous, desiredOpenShell, nowMs)
}

func vmBundleStaged(rt *platformstate.FleetRegistryRecord, opts helm.UpsertInstanceOpts, root platformstate.GatewayRoot, previous map[string]any, rel *platformstate.GatewayRelease, bridge string, desiredOpenShell *helm.OpenShellConfig) bool {
	return vmBundleStagedAt(rt, opts, root, previous, rel, bridge, desiredOpenShell, time.Now().UnixMilli())
}

func vmBundleStagedAt(rt *platformstate.FleetRegistryRecord, opts helm.UpsertInstanceOpts, root platformstate.GatewayRoot, previous map[string]any, rel *platformstate.GatewayRelease, bridge string, desiredOpenShell *helm.OpenShellConfig, nowMs int64) bool {
	return rt != nil &&
		rt.VMInstance["deploymentIntentFingerprint"] == opts.DeploymentIntentFingerprint &&
		verifyPinnedBundle(root, previous, rel, bridge) == nil &&
		bundleOpenShellMatchesAt(previous, desiredOpenShell, nowMs)
}

var receiptDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
var qualifiedDesktop = regexp.MustCompile(`^octogee-computer-[0-9a-f]{24}$`)

// The product chart verifies the receipt. Check the actual guest disk
// against its named desktop image before publishing to a retained VM.
func (d *deploymentReconciler) verifyOpenShellDesktop(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) error {
	expected := d.env[builderOpenShellDesktopEnv]
	if expected == "" {
		return nil
	}
	verifier, ok := d.vm.(diskVerifier)
	if !ok || rt == nil {
		return errors.New("OpenShell guest disk verification unavailable")
	}
	vm := compute.VmDescription{ID: textField(rt.VM, "instanceId"), Name: textField(rt.VM, "instanceName"), Zone: textField(rt.VM, "zone")}
	disks, err := verifier.VerifiedGuestDisks(ctx, vm, value(root.OwnerUID), root.GatewayID)
	if err != nil {
		return err
	}
	return d.checkOpenShellDesktop(disks.BootImageName)
}

func (d *deploymentReconciler) checkOpenShellDesktop(name string) error {
	if expected := d.env[builderOpenShellDesktopEnv]; expected != "" && (!qualifiedDesktop.MatchString(expected) || expected != name) {
		return errors.New("OpenShell requires the qualified desktop image")
	}
	return nil
}
