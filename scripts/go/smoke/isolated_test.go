package smoke

import (
	"strings"
	"testing"
)

func TestDebugIsolated(t *testing.T) {
	c := newCluster(t)
	c.env["OCTOGEE_KIND_ISOLATED_TEAMMATE"] = "ada"
	r := c.smoke("kind-isolated-gateway", "--model="+model)
	t.Log(r.Exit, r.Output(), len(r.Calls))
	t.Log(strings.Join(c.changes, "\n"))
}
