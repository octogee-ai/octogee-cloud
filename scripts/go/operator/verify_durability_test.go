package operator

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
)

// durable is what verify-active-target-durability.sh reads: one claim, volume and disk for each database, and the alert policies.
type durable struct {
	registry map[string]any
	schedule map[string]any
	claims   map[string]map[string]any
	volumes  map[string]map[string]any
	disks    map[string][]string
	alerts   []map[string]any
	stuck    bool // accepts an attachment without making it
	receipts []string
}

type object = map[string]any

var shared = deploymentTarget{ClusterProjectID: "platform", Region: "us-central1", ClusterName: "main"}

func (d deploymentTarget) policy(name string) string {
	return "https://www.googleapis.com/compute/v1/projects/" + d.ClusterProjectID + "/regions/" + d.Region + "/resourcePolicies/" + name
}

// snapshots is a set of claims in one cluster whose disks have the daily schedule.
func snapshots(cluster deploymentTarget, policy string, namespaces ...string) *durable {
	region, _, _ := strings.Cut(cluster.policy(policy), "/resourcePolicies/")
	d := &durable{
		schedule: object{"name": policy, "region": region, "snapshotSchedulePolicy": object{
			"schedule": object{"dailySchedule": object{"daysInCycle": 1, "startTime": "08:00"}}, "snapshotProperties": object{"storageLocations": []string{cluster.Region}},
			"retentionPolicy": object{"maxRetentionDays": 14, "onSourceDiskDelete": "APPLY_RETENTION_POLICY"}}},
		claims: map[string]map[string]any{}, volumes: map[string]map[string]any{}, disks: map[string][]string{},
	}
	for _, namespace := range namespaces {
		for _, claim := range []string{"gitea-shared-storage", "mattermost-data"} {
			id := namespace + "-" + claim
			d.claims[namespace+"/"+claim] = object{"metadata": object{"namespace": namespace, "name": claim}, "spec": object{"volumeName": "pv-" + id}, "status": object{"phase": "Bound"}}
			d.volumes["pv-"+id] = object{"metadata": object{"name": "pv-" + id}, "spec": object{"claimRef": object{"namespace": namespace, "name": claim},
				"csi": object{"driver": "pd.csi.storage.gke.io", "volumeHandle": "projects/" + cluster.ClusterProjectID + "/zones/" + cluster.Region + "-a/disks/disk-" + id}}}
			d.disks["disk-"+id] = []string{cluster.policy(policy)}
		}
	}
	return d
}

func newDurable() *durable {
	at := func(lifecycle, namespace string) object {
		return object{"lifecycle": lifecycle, "clusterProjectId": shared.ClusterProjectID, "region": shared.Region, "clusterName": shared.ClusterName, "namespace": namespace}
	}
	d := snapshots(shared, "octogee-central-pvc-daily", "first", "second")
	d.registry = object{"activeTargets": object{"prod": "prod-central", "test": "test-central"},
		"targets": object{"prod-central": at("active", "first"), "test-central": at("active", "second"), "old": at("frozen", "retired")}}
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

func (d *durable) tools(t *testing.T, cluster deploymentTarget) tools {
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
	return tools{
		"kubectl": func(c call) reply {
			words := c.Operands("-o", "--context", "--namespace")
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
			switch words := c.Operands(); strings.Join(words[:3], " ") {
			case "compute resource-policies describe":
				return reported(d.schedule, d.schedule["name"] == words[3])
			case "compute disks describe":
				policies, found := d.disks[words[3]]
				return reported(object{"resourcePolicies": policies}, found && c.Flag("--zone") == cluster.Region+"-a" && c.Flag("--project") == cluster.ClusterProjectID)
			case "compute disks add-resource-policies":
				if len(d.disks[words[3]]) > 0 {
					return scripttest.Fail("ResourcePoliciesAlreadyAttached")
				}
				if !d.stuck {
					d.disks[words[3]] = append(d.disks[words[3]], cluster.policy(c.Flag("--resource-policies")))
				}
				return reply{}
			case "compute disks remove-resource-policies":
				targetPolicy := cluster.policy(c.Flag("--resource-policies"))
				d.disks[words[3]] = slices.DeleteFunc(d.disks[words[3]], func(p string) bool { return p == targetPolicy })
				return reply{}
			case "storage cp " + words[2]:
				d.receipts = append(d.receipts, read(t, words[2]))
				return reply{}
			default:
				return reported(d.alerts, true)
			}
		},
	}
}

func (d *durable) verify(t *testing.T, fromEnvironment bool) scripttest.Result {
	t.Helper()
	targets := filepath.Join(t.TempDir(), "targets.json")
	raw, err := json.Marshal(d.registry)
	if err != nil {
		t.Fatal(err)
	}
	write(t, targets, string(raw))
	run := scripttest.Script{Path: "scripts/ops/verify-active-target-durability.sh", Args: []string{"--targets-file=" + targets}, Tools: d.tools(t, shared)}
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

func TestDurableDisksGetTheDailySnapshotSchedule(t *testing.T) {
	t.Parallel()
	central := target(t, "test-central")
	first, second := "disk-"+central.Namespace+"-gitea-shared-storage", "disk-"+central.Namespace+"-mattermost-data"
	targets, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	detach := func(d *durable) { d.disks[first], d.disks[second] = nil, nil }
	hourlySchedule := func(d *durable, storageLoc string) {
		d.schedule["snapshotSchedulePolicy"] = object{
			"schedule":           object{"hourlySchedule": object{"hoursInCycle": 1, "startTime": "00:00"}},
			"snapshotProperties": object{"storageLocations": []string{storageLoc}},
			"retentionPolicy":    object{"maxRetentionDays": 7, "onSourceDiskDelete": "APPLY_RETENTION_POLICY"},
		}
	}
	volume := func(d *durable) object {
		return d.volumes["pv-"+central.Namespace+"-gitea-shared-storage"]["spec"].(object)
	}
	for name, tc := range map[string]struct {
		target, policy, args string
		arrange              func(*durable)
		attached             bool
		reason               string
	}{
		"already attached":       {},
		"nothing to apply":       {args: "--apply"},
		"attached to both":       {args: "--apply", arrange: detach, attached: true},
		"attached to one":        {args: "--apply", arrange: func(d *durable) { d.disks[second] = nil }, attached: true},
		"second region":          {target: "test-west", policy: "octogee-west-pvc-daily", args: "--apply", arrange: detach, attached: true},
		"hourly multi-region us": {policy: "octogee-central-pvc-hourly", args: "--policy=hourly --apply", arrange: func(d *durable) { detach(d); hourlySchedule(d, "us") }, attached: true},
		"hourly regional":        {policy: "octogee-central-pvc-hourly", args: "--policy=hourly", arrange: func(d *durable) { hourlySchedule(d, central.Region) }},
		"daily rejects us storage": {args: "--policy=daily --apply", arrange: func(d *durable) {
			detach(d)
			d.schedule["snapshotSchedulePolicy"].(object)["snapshotProperties"] = object{"storageLocations": []string{"us"}}
		}, reason: "identity or configuration is invalid"},
		"daily to hourly verify refuses": {policy: "octogee-central-pvc-hourly", args: "--policy=hourly", arrange: func(d *durable) {
			hourlySchedule(d, "us")
			d.disks[first] = []string{central.policy("octogee-central-pvc-daily")}
			d.disks[second] = []string{central.policy("octogee-central-pvc-daily")}
		}, reason: "octogee-central-pvc-daily"},
		"daily to hourly transition": {policy: "octogee-central-pvc-hourly", args: "--policy=hourly --apply", arrange: func(d *durable) {
			hourlySchedule(d, "us")
			d.disks[first] = []string{central.policy("octogee-central-pvc-daily")}
			d.disks[second] = []string{central.policy("octogee-central-pvc-daily")}
		}, attached: true},
		"hourly to daily verify refuses": {args: "--policy=daily", arrange: func(d *durable) {
			d.disks[first] = []string{central.policy("octogee-central-pvc-hourly")}
			d.disks[second] = []string{central.policy("octogee-central-pvc-hourly")}
		}, reason: "octogee-central-pvc-hourly"},
		"hourly to daily transition": {args: "--policy=daily --apply", arrange: func(d *durable) {
			d.disks[first] = []string{central.policy("octogee-central-pvc-hourly")}
			d.disks[second] = []string{central.policy("octogee-central-pvc-hourly")}
		}, attached: true},
		"unsupported cadence":      {args: "--policy=weekly", reason: "Unsupported --policy value"},
		"not attached":             {arrange: detach, reason: "has no durable PVC snapshot schedule"},
		"attachment has no effect": {args: "--apply", arrange: func(d *durable) { detach(d); d.stuck = true }, reason: "did not converge"},
		"no schedule":              {args: "--apply", arrange: func(d *durable) { detach(d); d.schedule = object{} }, reason: "schedule is unavailable"},
		"kept after deletion": {args: "--apply", arrange: func(d *durable) {
			detach(d)
			d.schedule["snapshotSchedulePolicy"].(object)["retentionPolicy"].(object)["onSourceDiskDelete"] = "KEEP_AUTO_SNAPSHOTS"
		}, reason: "identity or configuration is invalid"},
		"kept for longer": {args: "--apply", arrange: func(d *durable) {
			detach(d)
			d.schedule["snapshotSchedulePolicy"].(object)["retentionPolicy"].(object)["maxRetentionDays"] = 999
		}, reason: "identity or configuration is invalid"},
		"another schedule": {args: "--apply", arrange: func(d *durable) { detach(d); d.disks[first] = []string{"other"} }, reason: "unexpected resource policy: other"},
		"unbound claim": {args: "--apply", arrange: func(d *durable) {
			detach(d)
			d.claims[central.Namespace+"/gitea-shared-storage"]["status"] = object{"phase": "Pending"}
		}, reason: "is not exactly bound"},
		"another claim's": {args: "--apply", arrange: func(d *durable) {
			detach(d)
			volume(d)["claimRef"] = object{"namespace": "other", "name": "gitea-shared-storage"}
		}, reason: "claimRef does not match"},
		"another project's": {args: "--apply", arrange: func(d *durable) {
			detach(d)
			volume(d)["csi"].(object)["volumeHandle"] = "projects/other/zones/us-central1-a/disks/" + first
		}, reason: "belongs to unexpected project other"},
		"another region's": {args: "--apply", arrange: func(d *durable) {
			detach(d)
			volume(d)["csi"].(object)["volumeHandle"] = "projects/" + central.ClusterProjectID + "/zones/us-west1-a/disks/" + first
		}, reason: "is outside us-central1"},
		"unknown target": {target: "elsewhere", args: "--apply", arrange: detach, reason: "Unknown deployment target: elsewhere"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			selected := cmp.Or(tc.target, "test-central")
			cluster := central
			if selected == "test-west" {
				cluster = target(t, selected)
			}
			d := snapshots(cluster, cmp.Or(tc.policy, "octogee-central-pvc-daily"), central.Namespace)
			if tc.arrange != nil {
				tc.arrange(d)
			}
			file := filepath.Join(t.TempDir(), "targets.json")
			write(t, file, string(targets))
			commands := d.tools(t, cluster)
			commands["go"] = targettest.Go(t)
			result := scripttest.Script{Path: "scripts/ops/reconcile-pvc-snapshot-schedules.sh", Args: append([]string{"--target=" + selected}, strings.Fields(tc.args)...),
				Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": file, "SOURCE_SHA": releaseSHA}, Tools: commands}.Run(t)
			if tc.reason != "" {
				result.Refused(t, tc.reason)
				if !d.stuck {
					result.Never(t, "add-resource-policies")
					result.Never(t, "remove-resource-policies")
				}
				if len(d.receipts) != 0 {
					t.Errorf("recorded a failed run: %s", d.receipts)
				}
				return
			}
			result.Succeeded(t)
			for _, disk := range []string{first, second} {
				if want := []string{cluster.policy(d.schedule["name"].(string))}; !slices.Equal(d.disks[disk], want) {
					t.Errorf("%s has %v, want %v", disk, d.disks[disk], want)
				}
			}
			if attached := len(result.Matching("add-resource-policies")) != 0; attached != tc.attached {
				t.Errorf("attached a schedule: %v", attached)
			}
			if applied := strings.Contains(tc.args, "--apply"); applied != (len(d.receipts) == 1) || applied && d.receipts[0] != result.Stdout {
				t.Errorf("recorded %q, printed %s", d.receipts, result.Stdout)
			}
		})
	}
}
