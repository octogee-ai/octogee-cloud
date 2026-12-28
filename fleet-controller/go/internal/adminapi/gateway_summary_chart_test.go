package adminapi

import (
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"gopkg.in/yaml.v3"
)

type podRequests struct{ cpu, memory, storage float64 }

// renderedRequests adds up what GKE bills for one gateway pod.
func renderedRequests(t *testing.T, values ...string) podRequests {
	t.Helper()
	args := []string{"template", "billing", "../../../../charts/octogee-gateway", "--show-only", "templates/deployment.yaml",
		"--set", "gatewayId=gw,imageTag=abc1234,image.repository=registry.example/gateway,gatewayEdge.image.repository=registry.example/edge",
		"--set", "env.mmInternalUrl=http://mattermost:8065,gatewayEdge.publicAppOrigins[0]=https://app.example.com"}
	for _, value := range values {
		args = append(args, "--set", value)
	}
	out, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	var deployment struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Name      string
						Resources struct{ Requests map[string]string }
					}
				}
			}
		}
	}
	if err := yaml.Unmarshal(out, &deployment); err != nil {
		t.Fatal(err)
	}
	quantity := func(container, text string) float64 {
		for suffix, unit := range map[string]float64{"m": 1. / 1000, "Mi": 1. / 1024, "Gi": 1} {
			if number, found := strings.CutSuffix(text, suffix); found {
				n, err := strconv.ParseFloat(number, 64)
				if err != nil {
					t.Fatal(err)
				}
				return n * unit
			}
		}
		t.Fatalf("container %s requests %q", container, text)
		return 0
	}
	var total podRequests
	for _, container := range deployment.Spec.Template.Spec.Containers {
		requests := container.Resources.Requests
		total.cpu += quantity(container.Name, requests["cpu"])
		total.memory += quantity(container.Name, requests["memory"])
		total.storage += quantity(container.Name, requests["ephemeral-storage"])
	}
	return total
}

func TestGatewayCostCoversEveryContainerThePodRequests(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed")
	}
	for _, class := range []string{"shared", "isolated"} {
		for _, tier := range []string{"s", "m", "l"} {
			for _, home := range []int{0, 4, 6} {
				if home > 0 && (class != "isolated" || tier != "s") {
					continue
				}
				t.Run(fmt.Sprintf("%s %s home %d", class, tier, home), func(t *testing.T) {
					values := []string{"sizingTier=" + tier}
					root := platformstate.GatewayRoot{GatewayClass: class, SizingTier: &tier}
					if class == "isolated" {
						values = append(values, "gatewayClass=isolated,imageProfile=isolated,runtimeKind=cluster")
					}
					if home > 0 {
						values = append(values, fmt.Sprintf("ephemeralHomeGiB=%d", home))
						root.Allocation = &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", SchemaVersion: 1, Generation: 1, LeaseID: "lease", ClaimedByUID: "user", EphemeralHomeGiB: &home}
					}
					requests := renderedRequests(t, values...)
					sizing, _ := summarySizing(root, platformstate.FleetRegistryRecord{}, nil, kube.GatewayPodDiagnostics{})
					cost := sizing["monthlyCostUsd"].(map[string]any)
					compute := int(math.Round((requests.cpu*.0445 + requests.memory*.0049225) * 730))
					storage := int(math.Round(requests.storage * .0000548 * 730))
					if cost["onDemandCompute"] != compute || cost["storage"] != storage {
						t.Errorf("estimated $%v compute and $%v storage; the pod requests %+v, which costs $%d and $%d; update summaryPresets here and shared/types/sizing.ts for the browser", cost["onDemandCompute"], cost["storage"], requests, compute, storage)
					}
				})
			}
		}
	}
}
