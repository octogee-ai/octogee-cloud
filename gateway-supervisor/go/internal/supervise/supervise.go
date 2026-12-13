package supervise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

const Usage = "usage: supervise-runner <name> [--restart-delay-ms=N] <command> [args...]"

const (
	DefaultRestartDelay    = 5000 * time.Millisecond
	DefaultHeartbeatPeriod = 15000 * time.Millisecond
)

type CLIArgs struct {
	Name           string
	Command        string
	Args           []string
	RestartDelayMs *int64
}

func ParseArgs(argv []string) (CLIArgs, bool) {
	if len(argv) < 2 {
		return CLIArgs{}, false
	}
	name := argv[0]
	maybeOption := argv[1]
	rest := argv[2:]
	command := maybeOption
	args := rest
	var restartDelayMs *int64

	if strings.HasPrefix(maybeOption, "--restart-delay-ms=") {
		raw := strings.TrimPrefix(maybeOption, "--restart-delay-ms=")
		if raw == "" {
			return CLIArgs{}, false
		}
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 {
			return CLIArgs{}, false
		}
		ms := int64(parsed)
		restartDelayMs = &ms
		if len(rest) == 0 {
			return CLIArgs{}, false
		}
		command = rest[0]
		args = rest[1:]
	}

	if name == "" || command == "" {
		return CLIArgs{}, false
	}
	return CLIArgs{
		Name:           name,
		Command:        command,
		Args:           args,
		RestartDelayMs: restartDelayMs,
	}, true
}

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

func RunLoop(ctx context.Context, opts Options) (int, error) {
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
		if err := writeHB(hbDir, base); err != nil {
			return 1, err
		}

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
					_ = writeHB(hbDir, b)
				}
			}
		}(base)

		code := child.WaitForExit()
		close(tickDone)
		tickWg.Wait()
		lastExitCode = code

		exitCode := code
		if err := writeHB(hbDir, heartbeat.RunnerHeartbeat{
			Name:         opts.Name,
			Running:      false,
			StartedAt:    startedAt,
			Restarts:     restarts,
			LastExitCode: &exitCode,
			Ts:           now(),
		}); err != nil {
			return 1, err
		}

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
	return lastExitCode, nil
}

type osChild struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	waitCh  chan int
	stopped bool
}

func spawnOSChild(command string, args []string) *osChild {
	cmd := exec.Command(command, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	c := &osChild{cmd: cmd, waitCh: make(chan int, 1)}
	if err := cmd.Start(); err != nil {
		c.waitCh <- 1
		return c
	}
	go func() {
		err := cmd.Wait()
		if err == nil {
			c.waitCh <- 0
			return
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			if code < 0 {
				code = 1
			}
			c.waitCh <- code
			return
		}
		c.waitCh <- 1
	}()
	return c
}

func (c *osChild) WaitForExit() int {
	return <-c.waitCh
}

func (c *osChild) Kill() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped || c.cmd.Process == nil {
		return
	}
	c.stopped = true
	_ = c.cmd.Process.Signal(syscall.SIGTERM)
}

func Run(argv []string, stderr io.Writer) int {
	parsed, ok := ParseArgs(argv)
	if !ok {
		fmt.Fprintln(stderr, Usage)
		return 2
	}

	restartDelay := DefaultRestartDelay
	if parsed.RestartDelayMs != nil {
		restartDelay = time.Duration(*parsed.RestartDelayMs) * time.Millisecond
	}

	var mu sync.Mutex
	stopping := false
	var active *osChild

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		for range sigCh {
			mu.Lock()
			if !stopping {
				stopping = true
				cancel()
				if active != nil {
					active.Kill()
				}
			}
			mu.Unlock()
		}
	}()

	lastCode, err := RunLoop(ctx, Options{
		Name:         parsed.Name,
		RestartDelay: restartDelay,
		ShouldStop: func() bool {
			mu.Lock()
			defer mu.Unlock()
			return stopping
		},
		Spawn: func() SupervisedChild {
			mu.Lock()
			defer mu.Unlock()
			child := spawnOSChild(parsed.Command, parsed.Args)
			active = child
			if stopping {
				child.Kill()
			}
			return child
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}

	mu.Lock()
	wasStopping := stopping
	if active != nil {
		active.Kill()
	}
	mu.Unlock()

	if wasStopping {
		return lastCode
	}
	return 0
}
