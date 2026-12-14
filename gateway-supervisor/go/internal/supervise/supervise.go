package supervise

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

const (
	DefaultRestartDelay    = 5000 * time.Millisecond
	DefaultHeartbeatPeriod = 15000 * time.Millisecond
)

type SupervisedChild interface {
	WaitForExit() int
	Kill()
}

type Options struct {
	Name              string
	Spawn             func() SupervisedChild
	HeartbeatDir      string
	RestartDelay      time.Duration
	HeartbeatInterval time.Duration
	Now               func() int64
	Sleep             func(context.Context, time.Duration)
	WriteHB           func(string, heartbeat.RunnerHeartbeat) error
	Log               func(string)
	ShouldStop        func() bool
}

type restartLog struct {
	Severity  string `json:"severity"`
	Runner    string `json:"runner"`
	Event     string `json:"event"`
	ExitCode  int    `json:"exitCode"`
	Restarts  int    `json:"restarts"`
	BackoffMs int64  `json:"backoffMs"`
}

func RunLoop(ctx context.Context, opts Options) int {
	hbDir := opts.HeartbeatDir
	if hbDir == "" {
		hbDir = heartbeat.DefaultHeartbeatDir(os.LookupEnv)
	}
	restartDelay := opts.RestartDelay
	if restartDelay < 0 {
		restartDelay = DefaultRestartDelay
	}
	hbInterval := opts.HeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = DefaultHeartbeatPeriod
	}
	now := opts.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) {
			if d <= 0 {
				return
			}
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
			}
		}
	}
	writeHB := opts.WriteHB
	if writeHB == nil {
		writeHB = heartbeat.WriteHeartbeat
	}
	logFn := opts.Log
	if logFn == nil {
		logger := servicelogger.New("runner-supervisor")
		logFn = logger.Warn
	}
	shouldStop := opts.ShouldStop
	if shouldStop == nil {
		shouldStop = func() bool { return ctx.Err() != nil }
	}

	writeHeartbeat := func(hb heartbeat.RunnerHeartbeat) {
		if err := writeHB(hbDir, hb); err != nil {
			logFn(fmt.Sprintf("runner[%s] heartbeat write failed: %v", opts.Name, err))
		}
	}

	restarts := -1
	lastExitCode := 0
	for !shouldStop() {
		restarts++
		startedAt := now()
		base := heartbeat.RunnerHeartbeat{
			Name:      opts.Name,
			Running:   true,
			StartedAt: startedAt,
			Restarts:  restarts,
			Ts:        startedAt,
		}
		writeHeartbeat(base)

		child := opts.Spawn()

		tickDone := make(chan struct{})
		var tickWg sync.WaitGroup
		tickWg.Add(1)
		go func(b heartbeat.RunnerHeartbeat) {
			defer tickWg.Done()
			ticker := time.NewTicker(hbInterval)
			defer ticker.Stop()
			for {
				select {
				case <-tickDone:
					return
				case <-ticker.C:
					b.Ts = now()
					writeHeartbeat(b)
				}
			}
		}(base)

		code := child.WaitForExit()
		close(tickDone)
		tickWg.Wait()
		lastExitCode = code

		exitCode := code
		writeHeartbeat(heartbeat.RunnerHeartbeat{
			Name:         opts.Name,
			Running:      false,
			StartedAt:    startedAt,
			Restarts:     restarts,
			LastExitCode: &exitCode,
			Ts:           now(),
		})

		payload, _ := json.Marshal(restartLog{
			Severity:  "WARNING",
			Runner:    opts.Name,
			Event:     "restart",
			ExitCode:  code,
			Restarts:  restarts + 1,
			BackoffMs: restartDelay.Milliseconds(),
		})
		logFn(string(payload))

		if shouldStop() {
			break
		}
		sleep(ctx, restartDelay)
	}
	return lastExitCode
}
