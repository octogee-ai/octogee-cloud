package tools

import (
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

func TestReadsAControlPlaneDefaultOnlyWhenItIsOneString(t *testing.T) {
	t.Parallel()
	file := nodetest.File(t, "variables.tf", `variable "project_id" {
  type    = string
  default = "acme-central"
}

variable "members" {
  type    = list(string)
  default = ["user:a@example.com"]
}

variable "region" {
  type = string
}
`)
	read := func(name, file string) scripttest.Result {
		return nodetest.Tool(t, "scripts/lib/control-plane-config.mjs", scripttest.Script{Args: []string{name}, Env: map[string]string{"OCTOGEE_CONTROL_PLANE_VARIABLES": file}})
	}
	if got := read("project_id", file).Succeeded(t).Stdout; got != "acme-central" {
		t.Errorf("read %q", got)
	}
	read("absent", file).Refused(t, `declares no variable "absent"`)
	read("region", file).Refused(t, `variable "region" has no single string default`)
	read("members", file).Refused(t, `variable "members" has no single string default`)
	read("project_id", filepath.Join(t.TempDir(), "gone.tf")).Refused(t, "not readable", "set OCTOGEE_CONTROL_PLANE_VARIABLES")
}
