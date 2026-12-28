package operator

import (
	"cmp"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

func TestGatewayCapacityPlacement(t *testing.T) {
	t.Parallel()
	const owned, shared, second = "octogee-gateway-builder-a", "octogee-gateway-shared-2", "octogee-gateway-shared-10"
	const classLabel, spotLabel = "cloud.google.com/compute-class", "cloud.google.com/gke-spot"
	selector := func(o map[string]object, name string, to object) {
		set(o["deployment/"+name], to, "spec", "template", "spec", "nodeSelector")
	}
	budget := func(o map[string]object, name string) object { return o["poddisruptionbudget/"+name]["spec"].(object) }
	class := func(o map[string]object) object { return o["computeclass/"+computeClass]["spec"].(object) }
	onDemand := func(o map[string]object) { class(o)["priorities"] = class(o)["priorities"].([]any)[1:] }
	onDemandNode := func(o map[string]object) { set(o["node/node-builder-a"], "false", "metadata", "labels", spotLabel) }
	for name, tc := range map[string]struct {
		arrange    func(map[string]object)
		policy     string
		unreadable string
		reports    string
		reason     string
	}{
		"spot for owners":          {reports: "3 Deployment(s), 2 shared on-demand pod(s), 0 owner-bound on-demand fallback pod(s)"},
		"fallback in use":          {arrange: onDemandNode, reports: "1 owner-bound on-demand fallback pod(s): " + owned + "-1"},
		"on demand by policy":      {policy: "false", arrange: func(o map[string]object) { onDemand(o); onDemandNode(o) }, reports: "1 owner-bound on-demand pod(s)"},
		"spot against the policy":  {policy: "false", arrange: onDemand, reason: "owner-bound gateway pod " + owned + "-1 must run on on-demand capacity"},
		"class against the policy": {policy: "false", arrange: onDemandNode, reason: "must use regional on-demand capacity"},
		"no fallback":              {arrange: func(o map[string]object) { class(o)["priorities"] = class(o)["priorities"].([]any)[:1] }, reason: "must prefer regional Spot before on-demand"},
		"one zone":                 {arrange: func(o map[string]object) { set(class(o), []any{"zone-a"}, "priorities", "1", "location", "zones") }, reason: "must prefer regional Spot before on-demand"},
		"no way back to spot":      {arrange: func(o map[string]object) { delete(class(o), "activeMigration") }, reason: "must actively migrate fallback nodes back to Spot"},
		"not autopilot":            {arrange: func(o map[string]object) { delete(class(o), "autopilot") }, reason: "must explicitly enable Autopilot"},
		"class bypassed":           {arrange: func(o map[string]object) { class(o)["whenUnsatisfiable"] = "ScaleUpAnyway" }, reason: "must not bypass its fallback policy"},
		"class missing":            {arrange: func(o map[string]object) { delete(o, "computeclass/"+computeClass) }, reason: "ComputeClass " + computeClass + " is missing"},
		"owner without a class":    {arrange: func(o map[string]object) { selector(o, owned, object{}) }, reason: "must select an owner-bound gateway ComputeClass"},
		"shared with a class":      {arrange: func(o map[string]object) { selector(o, shared, object{classLabel: computeClass}) }, reason: shared + " must use platform on-demand capacity"},
		"spot only":                {arrange: func(o map[string]object) { selector(o, owned, object{classLabel: computeClass, spotLabel: "true"}) }, reason: "must not hard-select Spot nodes"},
		"other node":               {arrange: func(o map[string]object) { set(o["node/node-builder-a"], "other", "metadata", "labels", classLabel) }, reason: "is not on its selected gateway ComputeClass"},
		"shared on spot":           {arrange: func(o map[string]object) { set(o["node/node-shared-2"], "true", "metadata", "labels", spotLabel) }, reason: "shared gateway pod " + shared + "-1 must run on on-demand capacity"},
		"shared node":              {arrange: func(o map[string]object) { set(o["pod/"+second+"-1"], "node-shared-2", "spec", "nodeName") }, reason: "shared gateway instances shared-10 and shared-2 share node node-shared-2"},
		"shared zone": {arrange: func(o map[string]object) {
			set(o["node/node-shared-10"], "zone-0", "metadata", "labels", "topology.kubernetes.io/zone")
		}, reason: "shared gateway instances shared-10 and shared-2 share zone zone-0"},
		"revision as identity": {arrange: func(o map[string]object) {
			set(o["deployment/"+shared], "shared-2-r2", "spec", "template", "metadata", "labels", "gateway-id")
		}, reason: "must use its stable gateway-id as gateway-instance"},
		"retired class of gateway": {arrange: func(o map[string]object) {
			set(o["deployment/"+owned], "operator", "metadata", "labels", "gateway-class")
		}, reason: owned + " has invalid gateway-class label"},
		"no budget":   {arrange: func(o map[string]object) { delete(o, "poddisruptionbudget/"+owned) }, reason: owned + " expected exactly one matching PDB, found 0"},
		"two budgets": {arrange: func(o map[string]object) { o["poddisruptionbudget/copy"] = o["poddisruptionbudget/"+shared] }, reason: shared + " expected exactly one matching PDB, found 2"},
		"budget for the pool": {arrange: func(o map[string]object) {
			delete(o, "poddisruptionbudget/"+second)
			budget(o, shared)["selector"] = object{"matchLabels": object{"app": "octogee-gateway", "gateway-class": "shared"}}
		}, reason: "expected 2 per-identity shared PDBs, found 1"},
		"budget allows none":     {arrange: func(o map[string]object) { budget(o, owned)["minAvailable"] = 0 }, reason: "PDB for Deployment " + owned + " must set minAvailable=1"},
		"unhealthy pod is stuck": {arrange: func(o map[string]object) { delete(budget(o, shared), "unhealthyPodEvictionPolicy") }, reason: "shared PDB " + shared + " must always allow unhealthy pod eviction"},
		"no gateways":            {arrange: func(o map[string]object) { clear(o) }, reason: "no live gateway Deployments found"},
		"nodes unreadable":       {unreadable: "node", reason: "could not read cluster nodes"},
		"no policy":              {policy: "sometimes", reason: "requires an explicit boolean Spot policy"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := &environment{target: target(t, "test-central"), objects: fleet(), unreadable: map[string]bool{tc.unreadable: true}}
			if tc.arrange != nil {
				tc.arrange(e.objects)
			}
			path := filepath.Join(t.TempDir(), "check.sh")
			write(t, path, "source '"+scripttest.Path("scripts/lib/gateway-capacity-placement.sh")+"'\noctogee_verify_gateway_capacity_placement \"$@\"\n")
			result := scripttest.Script{Path: path, Args: []string{e.target.context(), e.target.Namespace, cmp.Or(tc.policy, "true")}, Tools: tools{"kubectl": e.kubectl(t, "")}}.Run(t)
			if tc.reason != "" {
				result.Refused(t, tc.reason)
			} else if !strings.Contains(result.Succeeded(t).Stdout, tc.reports) {
				t.Errorf("reported %q, want %q", result.Stdout, tc.reports)
			}
		})
	}
}
