package charts

import (
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
)

func gib(t *testing.T, quantity string) int {
	t.Helper()
	size, err := strconv.Atoi(strings.TrimSuffix(quantity, "Gi"))
	if err != nil {
		t.Fatalf("%q is not a whole number of GiB", quantity)
	}
	return size
}

func TestSizingTierSetsPodAndNodeMemory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tier, cpu, threads string
		values                   set
	}{
		{"small", "s", "1000m", "4", set{"sizingTier": "s"}},
		{"medium", "m", "2000m", "4", set{"sizingTier": "m"}},
		{"large", "l", "4000m", "6", set{"sizingTier": "l"}},
		{"shared default", "m", "2000m", "4", nil},
		{"isolated default", "s", "1000m", "4", isolatedPod},
		{"explicit tier on an isolated gateway", "l", "4000m", "6", merge(isolatedPod, set{"sizingTier": "l"})},
	} {
		workload := deployment(t, gateway(tc.values), gatewayName)
		if got := charttest.Text(workload, "spec.template.metadata.labels.tier"); got != tc.tier {
			t.Errorf("%s: billed as tier %q, want %q", tc.name, got, tc.tier)
		}
		main := charttest.Container(t, workload, "gateway")
		for _, bound := range []string{"requests", "limits"} {
			if got := charttest.Text(main, "resources."+bound+".cpu"); got != tc.cpu {
				t.Errorf("%s: %s.cpu = %s, want %s", tc.name, bound, got, tc.cpu)
			}
		}
		memory := charttest.Text(main, "resources.limits.memory")
		if requested := charttest.Text(main, "resources.requests.memory"); requested != memory {
			t.Errorf("%s: requests %s of memory and may use %s", tc.name, requested, memory)
		}
		env := charttest.Env(main)
		if env["UV_THREADPOOL_SIZE"] != tc.threads {
			t.Errorf("%s: %s threads, want %s", tc.name, env["UV_THREADPOOL_SIZE"], tc.threads)
		}
		_, value, _ := strings.Cut(env["NODE_OPTIONS"], "--max-old-space-size=")
		heap, err := strconv.Atoi(value)
		if limit := gib(t, memory) * 1024; err != nil || heap < limit/2 || heap > limit*4/5 {
			t.Errorf("%s: a %s MiB heap does not fit a %d MiB pod", tc.name, value, limit)
		}
	}
}

// Autopilot refuses a pod that requests more than 10Gi of ephemeral storage and evicts one that outgrows its limit.
func TestGatewayScratchSpaceFitsItsBudget(t *testing.T) {
	t.Parallel()
	for name, values := range map[string]set{"X11 VM": x11VM, "Omarchy VM": omarchyVM, "ephemeral pod home": merge(isolatedPod, set{"ephemeralHomeGiB": "6"})} {
		workload := deployment(t, gateway(values), gatewayName)
		scratch := 0
		for _, volume := range charttest.List(charttest.PodSpec(workload), "volumes") {
			if charttest.At(volume, "emptyDir") == nil {
				continue
			}
			limit := charttest.Text(volume, "emptyDir.sizeLimit")
			if limit == "" {
				t.Errorf("%s: volume %s is unbounded", name, charttest.Text(volume, "name"))
			} else if charttest.Text(volume, "emptyDir.medium") != "Memory" {
				scratch += gib(t, limit)
			}
		}
		total := 0
		for _, container := range charttest.List(charttest.PodSpec(workload), "containers") {
			request := gib(t, charttest.Text(container, "resources.requests.ephemeral-storage"))
			total += request
			if charttest.Text(container, "name") == "gateway" && request < scratch {
				t.Errorf("%s: volumes may hold %dGi, the gateway requests %dGi", name, scratch, request)
			}
		}
		if total > 10 {
			t.Errorf("%s: the pod requests %dGi of ephemeral storage", name, total)
		}
	}
}
