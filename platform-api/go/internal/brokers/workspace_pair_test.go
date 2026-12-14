//go:build workspace_contract

package brokers

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
)

// Run with go test -tags workspace_contract ./internal/brokers -run TestWorkspacePair.
// The two services have independent Go modules and internal package boundaries.
func TestWorkspacePair(t *testing.T) {
	_, handler := workspaceBrokerFixture()
	server := httptest.NewServer(handler)
	defer server.Close()
	cmd := exec.CommandContext(t.Context(), "go", "test", "-count=1", "-tags", "workspace_contract", "./internal/internalroutes", "-run", "^TestWorkspaceBrokerClient$", "-v")
	cmd.Dir = "../../../../gateway-edge/go"
	cmd.Env = append(os.Environ(), "WORKSPACE_FIXTURE_URL="+server.URL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("edge integration: %v\n%s", err, out)
	}
	t.Log(string(out))
}
