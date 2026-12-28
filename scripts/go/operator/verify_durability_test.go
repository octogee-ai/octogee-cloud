package operator

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// durable is what verify-active-target-durability.sh reads: one claim, volume and disk for each database, and the alert policies.
type durable struct {
	registry map[string]any
	schedule map[string]any
	claims   map[string]map[string]any
	volumes  map[string]map[string]any
	disks    map[string][]string
	alerts   []map[string]any
}

type object = map[string]any

const computeAPI = "https://www.googleapis.com/compute/v1/projects/platform/regions/us-central1"

func newDurable() *durable {
	at := func(lifecycle, namespace string) object {
		return object{"lifecycle": lifecycle, "clusterProjectId": "platform", "region": "us-central1", "clusterName": "main", "namespace": namespace}
	}
	d := &durable{
		registry: object{"activeTargets": object{"prod": "prod-central", "test": "test-central"},
			"targets": object{"prod-central": at("active", "first"), "test-central": at("active", "second"), "old": at("frozen", "retired")}},
		schedule: object{"name": "octogee-central-pvc-daily", "region": computeAPI, "snapshotSchedulePolicy": object{
			"schedule": object{"dailySchedule": object{"daysInCycle": 1, "startTime": "08:00"}}, "snapshotProperties": object{"storageLocations": []string{"us-central1"}},
			"retentionPolicy": object{"maxRetentionDays": 14, "onSourceDiskDelete": "APPLY_RETENTION_POLICY"}}},
		claims: map[string]map[string]any{}, volumes: map[string]map[string]any{}, disks: map[string][]string{},
	}
	for _, namespace := range []string{"first", "second"} {
		for _, claim := range []string{"gitea-shared-storage", "mattermost-data"} {
			id := namespace + "-" + claim
			d.claims[namespace+"/"+claim] = object{"metadata": object{"namespace": namespace, "name": claim}, "spec": object{"volumeName": "pv-" + id}, "status": object{"phase": "Bound"}}
			d.volumes["pv-"+id] = object{"spec": object{"claimRef": object{"namespace": namespace, "name": claim},
				"csi": object{"driver": "pd.csi.storage.gke.io", "volumeHandle": "projects/platform/zones/us-central1-a/disks/disk-" + id}}}
			d.disks["disk-"+id] = []string{computeAPI + "/resourcePolicies/octogee-central-pvc-daily"}
		}
	}
	for _, severity := range []string{"critical", "warning"} {
		d.alerts = append(d.alerts, object{"displayName": "Octogee workload " + severity, "enabled": true, "severity": strings.ToUpper(severity), "notificationChannels": []string{"email"},
			"conditions": []any{object{"conditionPrometheusQueryLanguage": object{"duration": "0s", "evaluationInterval": "30s",
				"query": fmt.Sprintf(`max by (alertname, severity) (ALERTS{project_id="platform", location=~"us-central1", cluster=~"main", alertstate="firing", severity="%s", namespace!~"retired"})`, severity)}}}})
	}
	return d
}

func (d *durable) query(change func(string) string) {
	for _, alert := range d.alerts {
		condition := alert["conditions"].([]any)[0].(object)["conditionPrometheusQueryLanguage"].(object)
		condition["query"] = change(condition["query"].(string))
	}
}

func (d *durable) verify(t *testing.T, fromEnvironment bool) scripttest.Result {
	t.Helper()
	reported := func(value any, found bool) reply {
		if !found {
			return scripttest.Fail("NotFound")
		}
		raw, err := json.Marshal(value)
		if err != nil {
			t.Error(err)
		}
		return scripttest.Out(string(raw))
	}
	cluster := deploymentTarget{ClusterProjectID: "platform", Region: "us-central1", ClusterName: "main"}
	targets := filepath.Join(t.TempDir(), "targets.json")
	raw, err := json.Marshal(d.registry)
	if err != nil {
		t.Fatal(err)
	}
	write(t, targets, string(raw))
	run := scripttest.Script{Path: "scripts/ops/verify-active-target-durability.sh", Args: []string{"--targets-file=" + targets}, Tools: tools{
		"kubectl": func(c call) reply {
			words := operands(c, "-o")
			if c.Flag("--context") != cluster.context() {
				t.Errorf("reached another cluster: %s", c)
			}
			if words[1] == "pvc" {
				claim, found := d.claims[c.Flag("--namespace")+"/"+words[2]]
				return reported(claim, found)
			}
			volume, found := d.volumes[words[2]]
			return reported(volume, found)
		},
		"gcloud": func(c call) reply {
			switch words := operands(c); strings.Join(words[:3], " ") {
			case "compute resource-policies describe":
				return reported(d.schedule, d.schedule["name"] == words[3])
			case "compute disks describe":
				policies, found := d.disks[words[3]]
				return reported(object{"resourcePolicies": policies}, found && c.Flag("--zone") == "us-central1-a")
			default:
				return reported(d.alerts, true)
			}
		},
	}}
	if fromEnvironment {
		run.Args, run.Env = nil, map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": targets}
	}
	return run.Run(t)
}

func TestActiveTargetsAreBackedUpAndPaged(t *testing.T) {
	t.Parallel()
	const claim, alerts = "first/gitea-shared-storage", "workload alert scope does not cover active targets"
	for name, tc := range map[string]struct {
		arrange         func(*durable)
		fromEnvironment bool
		reason          string
	}{
		"covered":           {},
		"registry variable": {fromEnvironment: true},
		"other grouping": {arrange: func(d *durable) {
			d.query(func(q string) string { return strings.Replace(q, "severity)", "severity, pod, reason)", 1) })
		}},
		"no production":   {arrange: func(d *durable) { delete(d.registry["activeTargets"].(object), "prod") }, reason: "activeTargets.prod is required"},
		"inactive target": {arrange: func(d *durable) { d.registry["targets"].(object)["test-central"].(object)["lifecycle"] = "candidate" }, reason: "activeTargets.test must map to a lifecycle active target"},
		"short retention": {arrange: func(d *durable) {
			d.schedule["snapshotSchedulePolicy"].(object)["retentionPolicy"].(object)["maxRetentionDays"] = 1
		}, reason: "snapshot schedule is unsafe"},
		"unbound claim": {arrange: func(d *durable) { d.claims[claim]["status"] = object{"phase": "Pending"} }, reason: "is not bound: " + claim},
		"another claim's": {arrange: func(d *durable) {
			d.volumes["pv-first-mattermost-data"]["spec"].(object)["claimRef"] = object{"namespace": "second", "name": "mattermost-data"}
		}, reason: "not the exact durable GCE PD claim"},
		"no snapshots": {arrange: func(d *durable) { d.disks["disk-second-mattermost-data"] = nil }, reason: "disk-second-mattermost-data lacks required snapshot schedule"},
		"region not paged": {arrange: func(d *durable) {
			d.query(func(q string) string { return strings.Replace(q, "us-central1", "us-west1", 1) })
		}, reason: alerts},
		"cluster not named": {arrange: func(d *durable) {
			d.query(func(q string) string { return strings.Replace(q, `cluster=~"main", `, "", 1) })
		}, reason: alerts},
		"frozen paged": {arrange: func(d *durable) {
			d.query(func(q string) string { return regexp.MustCompile(`, namespace[^}]*`).ReplaceAllString(q, "") })
		}, reason: alerts},
		"nobody told":        {arrange: func(d *durable) { d.alerts[0]["notificationChannels"] = []string{} }, reason: alerts},
		"disabled":           {arrange: func(d *durable) { d.alerts[1]["enabled"] = false }, reason: alerts},
		"wrong severity":     {arrange: func(d *durable) { d.alerts[0]["severity"] = "WARNING" }, reason: alerts},
		"no warnings policy": {arrange: func(d *durable) { d.alerts = slices.Delete(d.alerts, 1, 2) }, reason: alerts},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDurable()
			if tc.arrange != nil {
				tc.arrange(d)
			}
			result := d.verify(t, tc.fromEnvironment)
			if tc.reason != "" {
				result.Refused(t, tc.reason)
				return
			}
			if result.Succeeded(t); len(result.Matching("disks describe")) != len(d.disks) {
				t.Errorf("checked %d disks of %d", len(result.Matching("disks describe")), len(d.disks))
			}
		})
	}
}
