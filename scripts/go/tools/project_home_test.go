package tools

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const projectHome = "scripts/ops/project-home.mjs"

// A forward reports its port, records its process ID and runs until it is stopped.
const forward = `#!/bin/bash
ports=${@: -1}
echo "$$ $*" >> "$FORWARDS"
echo "Forwarding from 127.0.0.1:${ports%%:*} -> ${ports##*:}"
exec sleep 60
`

func TestProjectHomeForwards(t *testing.T) {
	t.Parallel()
	chatAndGit := []string{"svc/mattermost 8065:8065", "svc/octogee-gitea-http 3000:3000"}
	for name, tc := range map[string]struct {
		args     []string
		address  string
		services []string
		end      string
		exit     int
	}{
		"stopped by the operator": {nil, "http://localhost:3001/project-home/", append([]string{"svc/octogee-api 3001:3001"}, chatAndGit...), "operator", 0},
		"a forward closes":        {[]string{"--openclaw"}, "http://localhost:3002/project-home/", append([]string{"svc/octogee-api 3002:3001", "svc/gateway-router 3001:3001"}, chatAndGit...), "forward", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			forwards := filepath.Join(dir, "forwards")
			nodetest.Write(t, filepath.Join(dir, "kubectl"), forward, 0o700)
			command := exec.CommandContext(t.Context(), nodetest.Binary(t), append([]string{scripttest.Path(projectHome), "kubeconfig", "namespace"}, tc.args...)...)
			command.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "FORWARDS=" + forwards}
			command.WaitDelay = 5 * time.Second
			output, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			stuck := time.AfterFunc(20*time.Second, func() { _ = command.Process.Kill() })
			defer stuck.Stop()
			if line, err := bufio.NewReader(output).ReadString('\n'); err != nil || !strings.Contains(line, tc.address) {
				t.Errorf("announced %q, %v", line, err)
			}
			var services []string
			var processes []int
			for _, line := range strings.Split(strings.TrimSpace(nodetest.Read(t, forwards)), "\n") {
				process, rest, _ := strings.Cut(line, " ")
				service, local := strings.CutPrefix(rest, "--kubeconfig kubeconfig -n namespace port-forward --address=127.0.0.1 ")
				if !local {
					t.Errorf("unexpected forward: %s", rest)
				}
				pid, err := strconv.Atoi(process)
				if err != nil {
					t.Fatal(err)
				}
				services, processes = append(services, service), append(processes, pid)
			}
			slices.Sort(services)
			if slices.Sort(tc.services); !slices.Equal(services, tc.services) {
				t.Errorf("forwards %q, want %q", services, tc.services)
			}
			stopped := command.Process.Pid
			if tc.end == "forward" {
				stopped = processes[0]
			}
			if err := syscall.Kill(stopped, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			_ = command.Wait()
			if exit := command.ProcessState.ExitCode(); exit != tc.exit {
				t.Errorf("exit %d, want %d", exit, tc.exit)
			}
			for _, pid := range processes {
				for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Errorf("forward %d still runs", pid)
						_ = syscall.Kill(pid, syscall.SIGKILL)
						break
					}
				}
			}
		})
	}
	nodetest.Tool(t, projectHome, scripttest.Script{Args: []string{"kubeconfig", "namespace", "--foreign"}}).Refused(t, "Usage:")
}
