package helm

import (
	"context"
	"os/exec"
	"strings"
	"testing"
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
		for _, c := range containers {
			item := c.(map[string]any)
			env := item["env"].(map[string]any)
			if env["OCTOGEE_HOME_STORAGE_ID"] != "123" {
				t.Fatal("home storage missing")
			}
			if item["name"] == "desktop-node" && env["OPENCLAW_GATEWAY_PASSWORD"] != "fixture-token" {
				t.Fatal("desktop binding missing")
			}
			if item["name"] == "gateway-edge" && (env["GATEWAY_COMPUTER_DESKTOP"] != desktop || env["GATEWAY_RUNTIME_KIND"] != "gce-vm") {
				t.Fatal("missing runtime")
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
func TestRuntimeBundleBoundToLease(t *testing.T) {
	in := bundleFixture(t)
	manifest := "kind: Deployment\nspec:\n  template:\n    spec:\n      containers:\n      - name: gateway\n        image: registry/octogee-gateway:" + in.Options.ImageTag + "\n        env:\n        - name: OPENCLAW_GATEWAY_TOKEN\n          value: fixture\n      - name: gateway-edge\n        image: registry/gateway-edge:" + in.Options.GatewayEdgeImageTag + "\n"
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
