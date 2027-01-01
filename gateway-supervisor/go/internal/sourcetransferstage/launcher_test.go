package sourcetransferstage

import (
	"os/exec"
	"testing"
)

func TestSourceTransferLauncherPythonSuite(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "python3", "-B", "testdata/source-transfer-launcher.test.py")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("source-transfer-launcher.test.py failed: %s: %v", string(out), err)
	}
}
