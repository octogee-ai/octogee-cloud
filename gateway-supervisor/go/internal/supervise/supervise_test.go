package supervise

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heartbeat"
)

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
