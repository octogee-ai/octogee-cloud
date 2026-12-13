package supervise

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heartbeat"
)

func TestParseArgs(t *testing.T) {
	p1, ok := ParseArgs([]string{"provisioner", "tsx", "entrypoints/provisioner.ts"})
	if !ok || p1.Name != "provisioner" || p1.Command != "tsx" || len(p1.Args) != 1 || p1.Args[0] != "entrypoints/provisioner.ts" || p1.RestartDelayMs != nil {
		t.Fatalf("unexpected p1: %+v ok=%v", p1, ok)
	}

	p2, ok := ParseArgs([]string{"site-build", "--restart-delay-ms=250", "node", "server.js"})
	if !ok || p2.Name != "site-build" || p2.Command != "node" || len(p2.Args) != 1 || p2.Args[0] != "server.js" || p2.RestartDelayMs == nil || *p2.RestartDelayMs != 250 {
		t.Fatalf("unexpected p2: %+v ok=%v", p2, ok)
	}

	for _, bad := range [][]string{
		{"site-build"},
		{"site-build", "--restart-delay-ms=-1", "node"},
		{"site-build", "--restart-delay-ms=nan", "node"},
		{"site-build", "--restart-delay-ms=", "node"},
		{"", "node"},
	} {
		if _, ok := ParseArgs(bad); ok {
			t.Fatalf("expected invalid args for %v", bad)
		}
	}
}

type fakeChild struct {
	ch chan int
}

func (f *fakeChild) WaitForExit() int { return <-f.ch }
func (f *fakeChild) Kill()            {}

func TestRunLoopLifecycleAndHeartbeat(t *testing.T) {
	hbDir := t.TempDir()
	var mu sync.Mutex
	var writes []heartbeat.RunnerHeartbeat
	var logs []string
	var sleeps []time.Duration

	c1 := &fakeChild{ch: make(chan int, 1)}
	c2 := &fakeChild{ch: make(chan int, 1)}
	children := []*fakeChild{c1, c2}
	spawnCount := 0

	c1.ch <- 0
	c2.ch <- 1

	code, err := RunLoop(context.Background(), Options{
		Name:              "provisioner",
		HeartbeatDir:      hbDir,
		RestartDelay:      1234 * time.Millisecond,
		HeartbeatInterval: 10 * time.Millisecond,
		Now:               func() int64 { return 1000 },
		Sleep: func(_ context.Context, d time.Duration) {
			mu.Lock()
			sleeps = append(sleeps, d)
			mu.Unlock()
		},
		WriteHB: func(dir string, hb heartbeat.RunnerHeartbeat) error {
			mu.Lock()
			writes = append(writes, hb)
			mu.Unlock()
			return heartbeat.WriteHeartbeat(dir, hb)
		},
		Log: func(line string) {
			mu.Lock()
			logs = append(logs, line)
			mu.Unlock()
		},
		Spawn: func() SupervisedChild {
			mu.Lock()
			idx := spawnCount
			spawnCount++
			mu.Unlock()
			return children[idx]
		},
		ShouldStop: func() bool {
			mu.Lock()
			defer mu.Unlock()
			return spawnCount >= 2
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
	if len(sleeps) != 1 || sleeps[0] != 1234*time.Millisecond {
		t.Fatalf("sleeps = %v", sleeps)
	}
	if len(logs) != 2 {
		t.Fatalf("logs = %v", logs)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(logs[1]), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["runner"] != "provisioner" || parsed["event"] != "restart" || parsed["exitCode"] != float64(1) {
		t.Fatalf("unexpected log: %+v", parsed)
	}

	raw, err := os.ReadFile(filepath.Join(hbDir, "provisioner.json"))
	if err != nil {
		t.Fatal(err)
	}
	var finalHB heartbeat.RunnerHeartbeat
	if err := json.Unmarshal(raw, &finalHB); err != nil {
		t.Fatal(err)
	}
	if finalHB.Running || finalHB.Restarts != 1 || finalHB.LastExitCode == nil || *finalHB.LastExitCode != 1 {
		t.Fatalf("unexpected final heartbeat: %+v", finalHB)
	}
}

func TestRunInvalidArgsReturns2(t *testing.T) {
	var stderr bytes.Buffer
	if code := Run([]string{"only-name"}, &stderr); code != 2 {
		t.Fatalf("code = %d, want 2", code)
	}
	if !bytes.Contains(stderr.Bytes(), []byte("usage: supervise-runner")) {
		t.Fatalf("missing usage: %s", stderr.String())
	}
}

func TestOSChildSignalForwarding(t *testing.T) {
	hbDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	var child *osChild
	var mu sync.Mutex
	var sleeps int

	done := make(chan int, 1)
	go func() {
		code, _ := RunLoop(ctx, Options{
			Name:         "sig-test",
			HeartbeatDir: hbDir,
			RestartDelay: 30 * time.Second,
			Sleep: func(_ context.Context, _ time.Duration) {
				mu.Lock()
				sleeps++
				mu.Unlock()
			},
			Log: func(string) {},
			Spawn: func() SupervisedChild {
				c := spawnOSChild("/bin/sh", []string{"-c", "trap 'exit 0' TERM; while true; do sleep 1; done"})
				mu.Lock()
				child = c
				mu.Unlock()
				return c
			},
		})
		done <- code
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		c := child
		mu.Unlock()
		if c != nil && c.cmd.Process != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	mu.Lock()
	c := child
	mu.Unlock()
	if c != nil {
		c.Kill()
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RunLoop shutdown")
	}
	if sleeps != 0 {
		t.Fatalf("expected 0 restart sleeps after stop, got %d", sleeps)
	}
}
