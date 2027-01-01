// Package targettest builds the deployment-target command once for all the scripts that a test package runs.
package targettest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

var build = sync.OnceValues(func() ([]byte, error) {
	directory, err := os.MkdirTemp("", "deployment-target")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	binary := filepath.Join(directory, "deployment-target")
	command := exec.Command("go", "-C", scripttest.Path("core/go"), "build", "-buildvcs=false", "-o", binary, "./cmd/deployment-target")
	if out, err := command.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%w\n%s", err, out)
	}
	return os.ReadFile(binary)
})

// Go is a fake "go" that answers a script's own build of the target command from core/go and refuses every other call.
func Go(t testing.TB) func(scripttest.Call) scripttest.Reply {
	return func(c scripttest.Call) scripttest.Reply {
		if !c.Has("build", "./cmd/deployment-target") {
			return scripttest.Fail("unexpected go " + c.String())
		}
		source, err := filepath.EvalSymlinks(c.Flag("-C"))
		if want, _ := filepath.EvalSymlinks(scripttest.Path("core/go")); err != nil || source != want {
			return scripttest.Fail("builds from " + c.Flag("-C"))
		}
		binary, err := build()
		if err != nil {
			t.Error(err)
			return scripttest.Fail(err.Error())
		}
		nodetest.Write(t, c.Flag("-o"), string(binary), 0o700)
		return scripttest.Reply{}
	}
}
