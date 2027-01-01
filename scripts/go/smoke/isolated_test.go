package smoke

import (
	"slices"
	"strings"
	"testing"
)

const isolatedSmoke = "kind-isolated-gateway"

func TestTheIsolatedSmokePassesOnAWorkingPlatform(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.smoke(isolatedSmoke, "--model="+model).Succeeded(t)
	active := c.projects[1].slug
	want := []string{
		"gateway add --id=shared-a", "user add lin --email=lin@example.com", "user assign lin --to=shared-a", "sizing set pod-s",
		"user migrate lin --to-isolated=pod-s", "lin asked on b-lin-1", "archived", "gateway park b-lin-1", "gateway resume b-lin-1",
		"removed /home/node/.openclaw/customers/lin/projects/" + active + "/SOUL.md", "user migrate lin --to=shared-a",
		"gateway retire b-lin-1", "restored", "user migrate lin --to-isolated=pod-s",
	}
	for i, change := range c.changes {
		c.changes[i], _, _ = strings.Cut(change, " --file=")
	}
	if !slices.Equal(c.changes, want) {
		t.Errorf("did %q\nwant %q", c.changes, want)
	}
	if c.user("lin").mounted != "b-lin-2" || c.gateway("b-lin-1").bound {
		t.Errorf("lin is on %s; the first home is kept: %t", c.user("lin").mounted, c.gateway("b-lin-1").bound)
	}

	again := newCluster(t)
	again.env["OCTOGEE_KIND_ISOLATED_TEAMMATE"] = "ada"
	again.smoke(isolatedSmoke).Succeeded(t)
	if again.projects[1].slug == active {
		t.Errorf("two runs used project %s", active)
	}
	if i := slices.Index(again.changes, "removed uid-ada"); i < slices.Index(again.changes, "user migrate lin --to=shared-a") {
		t.Errorf("removed the teammate before the owner returned: %q", again.changes)
	}
}

func TestTheIsolatedSmokeStopsAtTheFirstBrokenStep(t *testing.T) {
	t.Parallel()
	failed := func(id, step, message string) func(*cluster) {
		return func(c *cluster) {
			c.ends = map[string]operation{id: {status: "failed", steps: []object{{"name": step, "status": "failed", "error": message}}, err: message}}
		}
	}
	for name, broken := range map[string]struct {
		faults func(*cluster)
		want   []string
		last   string // what the smoke did before it stopped
	}{
		"a project without a store": {func(c *cluster) { c.noStore = "tide" }, []string{"Timed out after 600s waiting for octogee-lin-proj-tide", "store to be recorded on shared-a"}, "user assign lin"},
		"a failed migration": {func(c *cluster) {
			failed("op-1", "cutover", "import password=hunter2 failed")(c)
			c.sharedLog = "[reload] config reload failed: token=reload-secret\n    at apply (reload.js:1)\nunrelated line"
		}, []string{"migration op-1 to b-lin-1 ended failed at step cutover: import password=[redacted] failed", "Source Gateway shared-a config reload diagnostics:", "[reload] config reload failed: token=[redacted]", "at apply (reload.js:1)"}, "user migrate lin --to-isolated=pod-s"},
		"an endless migration": {func(c *cluster) { c.ends = map[string]operation{"op-1": {status: "succeeded", polls: 1 << 20}} },
			[]string{"Timed out after 600s waiting for migration op-1 to b-lin-1 to finish; it is running at step cutover"}, "user migrate lin --to-isolated=pod-s"},
		"identities that are never ready": {func(c *cluster) {
			c.neverReady, c.gatewayError = 1, "no room for the pod"
			c.gatewayLog = "Workspace identity initialization failed: first\nWorkspace identity initialization failed: last"
		}, []string{"to mark its workspace identities ready for this boot", "Last identity failure in the gateway log: Workspace identity initialization failed: last", "b-lin-1 is blocked: no room for the pod"}, "user migrate lin --to-isolated=pod-s"},
		"identities from before the park": {func(c *cluster) { c.neverReady = 2 }, []string{"b-lin-1 to mark its workspace identities ready for this boot"}, "gateway resume b-lin-1"},
		"markers that cannot be read":     {func(c *cluster) { c.speed, c.unreadable = 1, true }, []string{"its identity markers could not be read 3 times in a row", "token=[redacted]"}, "user migrate lin --to-isolated=pod-s"},
		"a model call through another gateway": {func(c *cluster) { c.model = func(call object) { call["gatewayId"] = shared } },
			[]string{"no successful call to any model for isolated gateway b-lin-1"}, "lin asked on b-lin-1"},
		"a lost home":                      {func(c *cluster) { c.homeLost = true }, []string{"b-lin-1 lost its home across park and resume"}, "gateway resume b-lin-1"},
		"an old heartbeat":                 {func(c *cluster) { c.staleHeartbeat = true }, []string{"b-lin-1 to report a fresh serving heartbeat for lin"}, "gateway resume b-lin-1"},
		"an archived agent":                {func(c *cluster) { c.keepsArchived = true }, []string{"b-lin-1 to detach archived project agent octogee-lin-proj-harbor"}, "gateway resume b-lin-1"},
		"an agent left behind":             {func(c *cluster) { c.staleAgent = "-proj-tide" }, []string{"Returned agent octogee-lin-proj-tide", "has no unique store at the serving assignment epoch on shared-a"}, "user migrate lin --to=shared-a"},
		"a retirement that fails":          {failed("op-3", "retire", "helm uninstall: exit 1 for account 4711"), []string{"Gateway retirement failed during Helm uninstall"}, "gateway retire b-lin-1"},
		"a home that outlives its gateway": {func(c *cluster) { c.homeKept = true }, []string{"waiting for b-lin-1's retirement and pod and home claim deletion"}, "gateway retire b-lin-1"},
		"an unknown retirement failure": {failed("op-3", "retire", "exit 1 for account 4711"),
			[]string{"Gateway retirement failed during controller cleanup"}, "gateway retire b-lin-1"},
		"a restored project without an agent": {func(c *cluster) { c.dropsRestored = true }, []string{"waiting for shared-a to roster octogee-lin-proj-harbor"}, "restored"},
		"a failed second move":                {failed("op-4", "import", "no capacity"), []string{"migration op-4 to b-lin-2 ended failed at step import: no capacity", "Diagnostics for b-lin-2"}, "user migrate lin --to-isolated=pod-s"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.speed = 60
			broken.faults(c)
			result := c.smoke(isolatedSmoke).Refused(t, broken.want...)
			if last := c.changes[len(c.changes)-1]; !strings.HasPrefix(last, broken.last) {
				t.Errorf("went on to %q, want to stop after %q", last, broken.last)
			}
			for _, private := range []string{"hunter2", "reload-secret", "exec-secret", "4711", "secret of", "unrelated line"} {
				if strings.Contains(result.Output(), private) {
					t.Errorf("printed %q: %s", private, result.Output())
				}
			}
		})
	}
}

func TestAFailureDescribesItsOwnGatewayWithoutSecrets(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.speed = 60
	c.ends = map[string]operation{"op-1": {status: "failed"}}
	secrets := []string{"sk-" + strings.Repeat("x", 20), "bearer " + strings.Repeat("y", 20), "eyJ" + strings.Repeat("z", 9) + ".a.b", "https://user:pass-word@example.com", `"api_key": "k-value"`}
	c.gatewayLog = "too old\n" + strings.Repeat("filler\n", 39-len(secrets)) + strings.Join(secrets, "\n") + "\nthe last line\n"
	c.previousLog = "it ran out of memory"
	c.pods = []object{{
		"metadata": object{"name": "b-lin-1-abc", "labels": object{"app": "gateway", "tier": "isolated"}, "ownerReferences": []object{{"kind": "ReplicaSet", "name": "b-lin-1-rs"}}},
		"status": object{"phase": "Running", "containerStatuses": []object{{"name": "gateway", "ready": false, "restartCount": 2,
			"state":     object{"waiting": object{"reason": "CrashLoopBackOff"}},
			"lastState": object{"terminated": object{"exitCode": 137, "reason": "OOMKilled", "finishedAt": "2026-11-14T03:52:00Z"}}}}},
	}}
	happened := func(at, kind, name, reason string) object {
		return object{"lastTimestamp": at, "type": "Warning", "reason": reason, "message": "it happened", "count": 1, "involvedObject": object{"kind": kind, "name": name}}
	}
	c.events = []object{
		happened("2026-11-14T03:53:00Z", "Pod", "b-lin-1-abc", "BackOff"), happened("2026-11-14T03:51:00Z", "PersistentVolumeClaim", "octogee-gateway-b-lin-1-data", "Provisioned"),
		happened("2026-11-14T03:52:00Z", "ReplicaSet", "b-lin-1-rs", "Created"), happened("2026-11-14T03:50:00Z", "Pod", "b-ada-1-abc", "Unrelated"),
	}
	policy := func(name string, selector object) object {
		return object{"metadata": object{"name": name}, "spec": object{"podSelector": selector, "policyTypes": []string{"Egress"}}}
	}
	c.policies = []object{
		policy("everything", object{}), policy("gateways", object{"matchLabels": object{"app": "gateway"}}), policy("databases", object{"matchLabels": object{"app": "postgres"}}),
		policy("not-isolated", object{"matchExpressions": []object{{"key": "tier", "operator": "NotIn", "values": []string{"isolated"}}}}),
		policy("tiers", object{"matchExpressions": []object{{"key": "tier", "operator": "Exists"}}}),
	}
	result := c.smoke(isolatedSmoke).Refused(t, "migration op-1 to b-lin-1 ended failed", "Diagnostics for b-lin-1, with secrets redacted:",
		"pod b-lin-1-abc: Running", "gateway: not ready, 2 restarts, waiting: CrashLoopBackOff, last exited 137 (OOMKilled) at 2026-11-14T03:52:00Z",
		"everything (Egress)", "gateways (Egress)", "tiers (Egress)", "the last line", "previous gateway container's log:\n  it ran out of memory")
	events := []int{strings.Index(result.Stderr, "Provisioned"), strings.Index(result.Stderr, "Created"), strings.Index(result.Stderr, "Warning BackOff pod/b-lin-1-abc: it happened")}
	if events[0] < 0 || !slices.IsSorted(events) {
		t.Errorf("events are not in order: %s", result.Stderr)
	}
	for _, private := range append(secrets, "pass-word", "k-value", "too old", "Unrelated", "databases", "not-isolated") {
		if strings.Contains(result.Output(), private) {
			t.Errorf("printed %q: %s", private, result.Stderr)
		}
	}
}

func TestDiagnosticsNeverHideTheFailure(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.speed, c.noDiagnostics = 60, true
	c.ends = map[string]operation{"op-1": {status: "failed", err: "no capacity"}}
	c.smoke(isolatedSmoke).Refused(t, "migration op-1 to b-lin-1 ended failed: no capacity", "Its pods could not be read:", "connection refused")
}
