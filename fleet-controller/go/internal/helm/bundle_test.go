package helm

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func bundleFixture(t *testing.T) RuntimeBundleInput {
	tag := "tag@sha256:" + strings.Repeat("e", 64)
	in := RuntimeBundleInput{Options: UpsertInstanceOpts{GatewayID: "gw-alice", Namespace: "fixture", ImageRepository: "registry/octogee-gateway", ImageTag: tag, GatewayEdgeImageRepository: "registry/gateway-edge", GatewayEdgeImageTag: tag, ChartPath: "../../../../charts/octogee-gateway", GatewayClass: "isolated", Profile: "isolated", ImageProfile: "isolated", SizingTier: "s"}, OwnerUID: "owner", BuilderSlug: "alice", LeaseID: "lease", Generation: 4, BridgeIP: "10.0.0.1", Desktop: "omarchy", HomeStorageID: "123", ProjectID: "project", ServiceAccountEmail: "fixture", APIHost: "10.1.0.1", APIPort: "443", CACert: "fixture", RenderedAt: 1}
	in.ReadSecret = func(ctx context.Context, name, key string) (string, error) {
		if name == "unrelated" {
			t.Fatal("cross-tenant reference read")
		}
		return "fixture-" + key, nil
	}
	return in
}
func TestVMRuntimeBundleFromGatewayChart(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires Helm")
	}
	for _, desktop := range []string{"x11", "omarchy"} {
		in := bundleFixture(t)
		in.Desktop = desktop
		args, err := BuildTemplateArgs(in.Options, ReleaseNameForGateway(in.Options.GatewayID), "")
		if err != nil {
			t.Fatal(err)
		}
		args = append(args, "--set", "runtimeKind=gce-vm,computerDesktop="+desktop+",gatewayEdge.enabled=true,gatewayEdge.publicAppOrigins[0]=https://app.example.com")
		b, err := exec.Command("helm", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v %s", err, b)
		}
		bundle, err := RenderRuntimeBundle(t.Context(), in, string(b))
		if err != nil {
			t.Fatal(err)
		}
		containers := bundle["containers"].([]any)
		if len(containers) != 2 && desktop == "x11" || len(containers) != 3 && desktop == "omarchy" {
			t.Fatal("incorrect runtime container count")
		}
		const identity = "vm-user-identity-token"
		found := false
		for _, v := range bundle["volumes"].([]any) {
			vol := v.(map[string]any)
			if vol["name"] == identity {
				found = vol["kind"] == "identityToken" && vol["audience"] == "octogee-api-vm-user-identity"
			}
		}
		if !found {
			t.Fatal("VM user identity projection missing")
		}
		for _, c := range containers {
			item := c.(map[string]any)
			env := item["env"].(map[string]any)
			mounted := false
			for _, v := range item["mounts"].([]any) {
				m := v.(map[string]any)
				if m["volume"] == identity {
					mounted = true
					if m["readOnly"] != true || env["OCTOGEE_VM_USER_IDENTITY_TOKEN_PATH"] != fmt.Sprint(m["mountPath"])+"/token" {
						t.Fatal("incorrect VM identity mount")
					}
				}
			}
			if mounted != (item["name"] == "gateway-edge") {
				t.Fatal("only the VM edge should receive the user verification proof")
			}
			if env["OCTOGEE_HOME_STORAGE_ID"] != "123" {
				t.Fatal("home storage missing")
			}
			if item["name"] == "desktop-node" && env["OPENCLAW_GATEWAY_PASSWORD"] != "fixture-token" {
				t.Fatal("desktop binding missing")
			}
			if item["name"] == "gateway-edge" && (env["GATEWAY_COMPUTER_DESKTOP"] != desktop || env["GATEWAY_RUNTIME_KIND"] != "gce-vm" || env["TURN_CAPABILITY_SIGNING_KEY"] != "fixture-private-key") {
				t.Fatal("missing runtime or turn capability signing key on gateway-edge")
			}
			if item["name"] == "gateway" && env["TURN_CAPABILITY_SIGNING_KEY"] != nil {
				t.Fatal("TURN_CAPABILITY_SIGNING_KEY leaked into gateway container")
			}
		}
		in.Previous = bundle
		in.RenderedAt++
		again, err := RenderRuntimeBundle(t.Context(), in, string(b))
		if err != nil || again["version"] != bundle["version"] {
			t.Fatal("unstable version", err)
		}
		if _, err = RenderRuntimeBundle(t.Context(), in, strings.ReplaceAll(string(b), "gateway-auth-token-gw-alice", "unrelated")); err == nil {
			t.Fatal("unrelated reference accepted")
		}
	}
}
func fixtureManifest(in RuntimeBundleInput) string {
	return "kind: Deployment\nspec:\n  template:\n    spec:\n      initContainers:\n      - name: fix-perms\n        image: registry/octogee-gateway:" + in.Options.ImageTag + "\n      containers:\n      - name: gateway\n        image: registry/octogee-gateway:" + in.Options.ImageTag + "\n        env:\n        - name: OPENCLAW_GATEWAY_TOKEN\n          value: fixture\n      - name: gateway-edge\n        image: registry/gateway-edge:" + in.Options.GatewayEdgeImageTag + "\n"
}
func TestRuntimeBundleBoundToLease(t *testing.T) {
	in := bundleFixture(t)
	manifest := fixtureManifest(in)
	bundle, err := RenderRuntimeBundle(t.Context(), in, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = RenderRuntimeBundle(t.Context(), in, manifest+"---\n"+manifest); err == nil {
		t.Fatal("ambiguous deployment accepted")
	}
	in.Previous = bundle
	in.OwnerUID = "different"
	if _, err = RenderRuntimeBundle(t.Context(), in, manifest); err == nil {
		t.Fatal("prior owner accepted")
	}
}

func TestRetainedBootFingerprint(t *testing.T) {
	in := bundleFixture(t)
	render := func() map[string]any {
		t.Helper()
		in.RenderedAt++
		bundle, err := RenderRuntimeBundle(t.Context(), in, fixtureManifest(in))
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range bundle["containers"].([]any)[1:] {
			if row.(map[string]any)["env"].(map[string]any)[bootFingerprintEnv] != nil {
				t.Fatal("boot fingerprint leaked into another service")
			}
		}
		return bundle
	}
	gateway := func(b map[string]any) map[string]any {
		return b["containers"].([]any)[0].(map[string]any)
	}
	stamp := func(b map[string]any) any {
		return gateway(b)["env"].(map[string]any)[bootFingerprintEnv]
	}
	first := render()
	in.Previous = first
	if stamp(first) == nil || render()["version"] != first["version"] {
		t.Fatal("boot fingerprint missing or unstable on rerender")
	}
	claim := func(b map[string]any) any {
		return b["init"].(map[string]any)["env"].(map[string]any)[claimFingerprintEnv]
	}
	in.Generation++
	manifest := fixtureManifest(in)
	withoutInit := manifest[:strings.Index(manifest, "initContainers:")] + manifest[strings.Index(manifest, "containers:"):]
	if _, err := RenderRuntimeBundle(t.Context(), in, withoutInit); err == nil {
		t.Fatal("allocation changed without an init container to trigger the claim rewrite")
	}
	next := render()
	if stamp(next) == stamp(first) || claim(next) == nil || claim(first) != nil {
		t.Fatal("generation-only wake must refresh the gateway and rewrite the claim")
	}
	in.Previous = next
	if render()["version"] != next["version"] {
		t.Fatal("same allocation would rewrite the claim on reconciliation")
	}
	in.LeaseID = "next"
	if switched := render(); stamp(switched) == stamp(next) || claim(switched) == claim(next) {
		t.Fatal("lease-only wake must refresh the gateway and rewrite the claim")
	}
	in.Options.ImageTag = strings.Replace(in.Options.ImageTag, "tag@", "retagged@", 1)
	leased := render()
	if gateway(leased)["image"] != gateway(first)["image"] {
		t.Fatal("lost the original immutable image pin")
	}
	in.Previous = leased
	oldTag := in.Options.GatewayEdgeImageTag
	in.Options.GatewayEdgeImageTag = "new@sha256:" + strings.Repeat("d", 64)
	prewarm := render()
	in.Serving = true
	active := render()
	if stamp(active) == stamp(leased) || claim(active) != claim(leased) || active["version"] != prewarm["version"] {
		t.Fatal("an edge-only release must refresh recovery without rewriting the claim")
	}
	in.Previous = active
	if render()["version"] != active["version"] {
		t.Fatal("a serving guest would be restarted on reconciliation")
	}
	in.Options.GatewayEdgeImageTag = oldTag
	if render()["version"] != leased["version"] {
		t.Fatal("rollback must restore the original boot fingerprint")
	}
	delete(gateway(leased)["env"].(map[string]any), bootFingerprintEnv)
	delete(leased["init"].(map[string]any)["env"].(map[string]any), claimFingerprintEnv)
	leased["version"] = "abcdef1234567890"
	in.Previous = leased
	if unchanged := render(); stamp(unchanged) != nil || unchanged["version"] != leased["version"] {
		t.Fatal("unchanged legacy guest would restart or lose its recovery label")
	}
	in.Options.GatewayEdgeImageTag = "other@sha256:" + strings.Repeat("b", 64)
	if stamp(render()) == nil {
		t.Fatal("changed legacy release requires a fresh recovery label")
	}
}

func TestRuntimeBundleTurnCapabilityKeyIsolation(t *testing.T) {
	in := bundleFixture(t)
	in.ReadSecret = func(_ context.Context, name, key string) (string, error) {
		if name == "gateway-turn-capability" && key == "private-key" {
			return "", nil
		}
		return "fixture-" + key, nil
	}
	// Optional secret missing on gateway-edge is cleanly omitted rather than failing render.
	optManifest := fixtureManifest(in) + "        env:\n        - name: TURN_CAPABILITY_SIGNING_KEY\n          valueFrom:\n            secretKeyRef:\n              name: gateway-turn-capability\n              key: private-key\n              optional: true\n"
	bundle, err := RenderRuntimeBundle(t.Context(), in, optManifest)
	if err != nil {
		t.Fatalf("expected optional turn capability key to be omitted cleanly, got %v", err)
	}
	edge := bundle["containers"].([]any)[1].(map[string]any)
	if _, present := edge["env"].(map[string]any)["TURN_CAPABILITY_SIGNING_KEY"]; present {
		t.Fatal("expected missing optional TURN_CAPABILITY_SIGNING_KEY to be omitted")
	}

	// Optional secret with typed not-found errors is cleanly omitted.
	for name, nfErr := range map[string]error{
		"helm ErrSecretNotFound": fmt.Errorf("missing: %w", ErrSecretNotFound),
		"secretstore not found":  &secretstore.SecretNotFoundError{},
	} {
		in.ReadSecret = func(_ context.Context, secName, key string) (string, error) {
			if secName == "gateway-turn-capability" && key == "private-key" {
				return "", nfErr
			}
			return "fixture-" + key, nil
		}
		bundle, err := RenderRuntimeBundle(t.Context(), in, optManifest)
		if err != nil {
			t.Fatalf("%s: expected optional not-found secret to be omitted cleanly, got %v", name, err)
		}
		edge := bundle["containers"].([]any)[1].(map[string]any)
		if _, present := edge["env"].(map[string]any)["TURN_CAPABILITY_SIGNING_KEY"]; present {
			t.Fatalf("%s: expected omitted TURN_CAPABILITY_SIGNING_KEY", name)
		}
	}

	// Optional secret read failures other than not-found (timeout, RBAC 403, 500) MUST fail render.
	for name, readErr := range map[string]error{
		"timeout": context.DeadlineExceeded,
		"rbac":    errors.New("forbidden: cannot read secret"),
		"500":     errors.New("internal server error"),
	} {
		in.ReadSecret = func(_ context.Context, secName, key string) (string, error) {
			if secName == "gateway-turn-capability" && key == "private-key" {
				return "", readErr
			}
			return "fixture-" + key, nil
		}
		if _, err := RenderRuntimeBundle(t.Context(), in, optManifest); err == nil || !errors.Is(err, readErr) {
			t.Fatalf("%s: expected optional secret non-not-found error to propagate, got %v", name, err)
		}
	}

	// Untrusted gateway container MUST NEVER be allowed to reference gateway-turn-capability/private-key.
	badManifest := strings.Replace(
		fixtureManifest(in),
		"        - name: OPENCLAW_GATEWAY_TOKEN\n          value: fixture\n",
		"        - name: OPENCLAW_GATEWAY_TOKEN\n          value: fixture\n        - name: TURN_CAPABILITY_SIGNING_KEY\n          valueFrom:\n            secretKeyRef:\n              name: gateway-turn-capability\n              key: private-key\n              optional: true\n",
		1,
	)
	if _, err := RenderRuntimeBundle(t.Context(), in, badManifest); err == nil || !strings.Contains(err.Error(), "VM environment reference refused for TURN_CAPABILITY_SIGNING_KEY") {
		t.Fatalf("expected gateway container secret ref to be refused, got %v", err)
	}

	// Per-gateway gateway-turn-capability-<gatewayId> secret is accepted for gateway-edge and refused for gateway.
	perGWSecretName := kube.DefaultGatewayTurnCapabilitySecretName(in.Options.GatewayID)
	perGWManifest := strings.ReplaceAll(optManifest, "name: gateway-turn-capability\n", "name: "+perGWSecretName+"\n")
	inPerGW := in
	inPerGW.ReadSecret = func(_ context.Context, name, key string) (string, error) {
		if name == perGWSecretName && key == "private-key" {
			return "per-gateway-private-key", nil
		}
		return "fixture-" + key, nil
	}
	perGWBundle, err := RenderRuntimeBundle(t.Context(), inPerGW, perGWManifest)
	if err != nil {
		t.Fatalf("RenderRuntimeBundle with per-gateway turn capability secret failed: %v", err)
	}
	var foundEdgePerGW bool
	for _, raw := range perGWBundle["containers"].([]any) {
		m, _ := raw.(map[string]any)
		if m["name"] == "gateway-edge" && m["env"].(map[string]any)["TURN_CAPABILITY_SIGNING_KEY"] == "per-gateway-private-key" {
			foundEdgePerGW = true
		}
	}
	if !foundEdgePerGW {
		t.Fatal("expected gateway-edge to receive per-gateway TURN_CAPABILITY_SIGNING_KEY")
	}
	badPerGWManifest := strings.Replace(
		fixtureManifest(in),
		"        - name: OPENCLAW_GATEWAY_TOKEN\n          value: fixture\n",
		"        - name: OPENCLAW_GATEWAY_TOKEN\n          value: fixture\n        - name: TURN_CAPABILITY_SIGNING_KEY\n          valueFrom:\n            secretKeyRef:\n              name: "+perGWSecretName+"\n              key: private-key\n              optional: true\n",
		1,
	)
	if _, err := RenderRuntimeBundle(t.Context(), inPerGW, badPerGWManifest); err == nil || !strings.Contains(err.Error(), "VM environment reference refused for TURN_CAPABILITY_SIGNING_KEY") {
		t.Fatalf("expected gateway container per-gateway secret ref to be refused, got %v", err)
	}

	// Explicit custom TurnCapabilitySecretName restricts gateway-edge to ONLY that selected name.
	const customSecretName = "custom-turn-cap-secret"
	inCustom := in
	inCustom.Options.TurnCapabilitySecretName = customSecretName
	inCustom.ReadSecret = func(_ context.Context, name, key string) (string, error) {
		if (name == customSecretName || name == perGWSecretName || name == "gateway-turn-capability") && key == "private-key" {
			return "key-from-" + name, nil
		}
		return "fixture-" + key, nil
	}
	customManifest := strings.ReplaceAll(optManifest, "name: gateway-turn-capability\n", "name: "+customSecretName+"\n")
	customBundle, err := RenderRuntimeBundle(t.Context(), inCustom, customManifest)
	if err != nil {
		t.Fatalf("RenderRuntimeBundle with custom TurnCapabilitySecretName failed: %v", err)
	}
	edgeCustom := customBundle["containers"].([]any)[1].(map[string]any)
	if edgeCustom["env"].(map[string]any)["TURN_CAPABILITY_SIGNING_KEY"] != "key-from-"+customSecretName {
		t.Fatalf("expected gateway-edge to receive custom secret key, got %v", edgeCustom["env"])
	}
	if _, err := RenderRuntimeBundle(t.Context(), inCustom, perGWManifest); err == nil || !strings.Contains(err.Error(), "VM environment reference refused for TURN_CAPABILITY_SIGNING_KEY") {
		t.Fatalf("expected default per-gateway secret ref to be refused when custom TurnCapabilitySecretName is set, got %v", err)
	}
	if _, err := RenderRuntimeBundle(t.Context(), inCustom, optManifest); err == nil || !strings.Contains(err.Error(), "VM environment reference refused for TURN_CAPABILITY_SIGNING_KEY") {
		t.Fatalf("expected legacy secret ref to be refused when custom TurnCapabilitySecretName is set, got %v", err)
	}
	badCustomManifest := strings.Replace(
		fixtureManifest(in),
		"        - name: OPENCLAW_GATEWAY_TOKEN\n          value: fixture\n",
		"        - name: OPENCLAW_GATEWAY_TOKEN\n          value: fixture\n        - name: TURN_CAPABILITY_SIGNING_KEY\n          valueFrom:\n            secretKeyRef:\n              name: "+customSecretName+"\n              key: private-key\n              optional: true\n",
		1,
	)
	if _, err := RenderRuntimeBundle(t.Context(), inCustom, badCustomManifest); err == nil || !strings.Contains(err.Error(), "VM environment reference refused for TURN_CAPABILITY_SIGNING_KEY") {
		t.Fatalf("expected gateway container custom secret ref to be refused, got %v", err)
	}
}

func TestRenderRuntimeBundleProjectsAllowPasswordlessSudo(t *testing.T) {
	in := bundleFixture(t)
	defaultBundle, err := RenderRuntimeBundle(t.Context(), in, fixtureManifest(in))
	if err != nil {
		t.Fatalf("RenderRuntimeBundle default: %v", err)
	}
	if _, present := defaultBundle["allowPasswordlessSudo"]; present {
		t.Fatalf("expected allowPasswordlessSudo omitted by default, got %v", defaultBundle["allowPasswordlessSudo"])
	}

	inOptIn := bundleFixture(t)
	inOptIn.Options.UserAccess = map[string]any{"allowPasswordlessSudo": true}
	optInBundle, err := RenderRuntimeBundle(t.Context(), inOptIn, fixtureManifest(inOptIn))
	if err != nil {
		t.Fatalf("RenderRuntimeBundle opt-in: %v", err)
	}
	if optInBundle["allowPasswordlessSudo"] != true {
		t.Fatalf("expected allowPasswordlessSudo=true in bundle, got %v", optInBundle["allowPasswordlessSudo"])
	}
}

func TestRenderRuntimeBundleZeroGSAOmitsMetadataTokenVolumesAndEnv(t *testing.T) {
	manifest := fixtureManifest(bundleFixture(t)) +
		"      volumes:\n" +
		"      - name: octogee-api-sa-token\n" +
		"        projected:\n" +
		"          sources:\n" +
		"          - serviceAccountToken:\n" +
		"              audience: octogee-api\n" +
		"      - name: k8s-api-token\n" +
		"        projected:\n" +
		"          sources:\n" +
		"          - serviceAccountToken:\n" +
		"              path: token\n"

	for _, sa := range []string{"", "none", " NONE "} {
		in := bundleFixture(t)
		in.ServiceAccountEmail = sa
		bundle, err := RenderRuntimeBundle(t.Context(), in, manifest)
		if err != nil {
			t.Fatalf("RenderRuntimeBundle(%q) failed: %v", sa, err)
		}
		for _, rawVol := range bundle["volumes"].([]any) {
			vol := rawVol.(map[string]any)
			if vol["kind"] == "identityToken" || vol["kind"] == "kubernetesApi" {
				t.Fatalf("zero-GSA bundle(%q) leaked GCE metadata volume %+v", sa, vol)
			}
		}
		for _, rawContainer := range bundle["containers"].([]any) {
			c := rawContainer.(map[string]any)
			if c["name"] != "gateway-edge" {
				continue
			}
			env := c["env"].(map[string]any)
			for _, forbidden := range []string{
				"GATEWAY_COMPUTER_SERVICE_ACCOUNT_EMAIL",
				"GATEWAY_COMPUTER_PROJECT_ID",
				"GATEWAY_COMPUTER_INSTANCE_ID",
			} {
				if _, ok := env[forbidden]; ok {
					t.Fatalf("zero-GSA gateway-edge env(%q) unexpectedly set %s=%v", sa, forbidden, env[forbidden])
				}
			}
		}
	}
}
