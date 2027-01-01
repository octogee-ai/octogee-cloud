package smoke

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

var previous, candidate = strings.Repeat("a", 40), strings.Repeat("b", 40)

func (c *cluster) upgrade(phase string, args ...string) scripttest.Result {
	c.Helper()
	return c.smoke("kind-upgrade", append([]string{phase, "--previous=" + previous, "--candidate=" + candidate}, args...)...)
}

func TestTheUpgradeSmokeProvesThatUsersSurviveTheRoll(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.upgrade("seed", "--model="+model).Succeeded(t)
	if last := c.changes[len(c.changes)-2:]; !slices.Equal(last, []string{"ada asked on b-ada-1", "gateway park b-ada-1"}) {
		t.Errorf("the seed ended with %q", last)
	}
	if info, err := os.Stat(filepath.Join(c.state, "kind-upgrade.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("seeded state: %v, %v", info, err)
	}
	c.build, c.changes = candidate, nil
	verified := c.upgrade("verify", "--park-returned").Succeeded(t)
	want := []string{"gateway resume b-ada-1", "lin asked on shared-a", "ada asked on b-ada-1", "user migrate ada --to=shared-a", "ada asked on shared-a", "gateway park b-ada-1"}
	if !slices.Equal(c.changes, want) {
		t.Errorf("verified with %q, want %q", c.changes, want)
	}
	if !strings.Contains(verified.Stdout, "b-ada-1 runs bbbbbbb") {
		t.Errorf("did not report the gateway's build: %s", verified.Stdout)
	}
}

func TestTheUpgradeSmokeNamesTheBrokenStepAndBothBuilds(t *testing.T) {
	t.Parallel()
	const resumes = `step "parked isolated gateway b-ada-1 resumes with its home and replies"`
	for name, broken := range map[string]struct {
		faults func(*cluster)
		want   []string
	}{
		"the platform did not roll": {func(c *cluster) { c.build = previous }, []string{`step "the platform runs the candidate"`, "the fleet controller runs " + previous}},
		"a lost home":               {func(c *cluster) { c.homeLost = true }, []string{resumes, "lost its home across park and resume"}},
		"an old heartbeat":          {func(c *cluster) { c.staleHeartbeat = true }, []string{resumes, "fresh serving heartbeat for ada"}},
		"no reply on shared":        {func(c *cluster) { c.silent = true }, []string{`step "lin gets a new reply on shared-a after the platform rolled"`, "a reply from lin-coach"}},
		"an agent left behind":      {func(c *cluster) { c.staleAgent = "octogee-ada-coach" }, []string{`step "ada returns to shared-a and replies"`, "has no unique store at the serving assignment epoch"}},
		"a failed return": {func(c *cluster) {
			c.ends = map[string]operation{"op-2": {status: "failed", err: "token=return-secret"}}
		}, []string{`step "ada returns to shared-a and replies"`, "migration op-2 to shared-a ended failed: token=[redacted]", "Diagnostics for b-ada-1"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.speed = 60
			c.upgrade("seed").Succeeded(t)
			c.build = candidate
			broken.faults(c)
			c.upgrade("verify").Refused(t, append(broken.want, "the previous build "+previous, "the candidate "+candidate)...)
		})
	}

	c := newCluster(t)
	c.upgrade("verify").Refused(t, "The cluster was not seeded for the previous build "+previous)
	nodetest.Write(t, filepath.Join(c.state, "kind-upgrade.json"), `{"previous": "`+previous+`", "candidate": "`+strings.Repeat("c", 40)+`", "isolated": {"gatewayId": "b-ada-1"}}`, 0o600)
	c.upgrade("verify").Refused(t, "The cluster was not seeded for the previous build "+previous)
	c.build = candidate
	c.upgrade("seed").Refused(t, "the platform runs "+candidate+", not the previous build")
	if len(c.changes) > 0 {
		t.Errorf("changed a cluster that was not ready: %q", c.changes)
	}
}
