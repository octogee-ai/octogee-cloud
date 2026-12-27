package loops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

func TestBackgroundLoopTickFailureSeverity(t *testing.T) {
	cases := []struct {
		name     string
		cancel   bool
		err      error
		severity string
	}{
		{name: "retried step", err: fmt.Errorf("operation op-1: %w", Retrying(errors.New("pod not ready"))), severity: "WARN"},
		{name: "every joined failure retried", err: errors.Join(Retrying(errors.New("a")), fmt.Errorf("operation op-2: %w", Retrying(errors.New("b")))), severity: "WARN"},
		{name: "terminal failure among retries", err: errors.Join(Retrying(errors.New("a")), errors.New("journal unavailable")), severity: "ERROR"},
		{name: "terminal failure", err: errors.New("journal unavailable"), severity: "ERROR"},
		{name: "cancellation while the tick keeps running", err: context.Canceled, severity: "ERROR"},
		{name: "cancelled by leadership loss", cancel: true, err: fmt.Errorf("list operations: %w", context.Canceled)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			runner := NewBackgroundLoopRunner(servicelogger.New("test", servicelogger.WithWriter(&out)))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := runner.Register(BackgroundLoopSpec{Name: "loop", Tick: func(context.Context) error {
				if tc.cancel {
					cancel()
				}
				return tc.err
			}}); err != nil {
				t.Fatal(err)
			}
			if _, err := runner.RunOnce(ctx, "loop"); !errors.Is(err, tc.err) {
				t.Fatalf("RunOnce error = %v, want %v", err, tc.err)
			}
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if tc.severity == "" {
				if out.Len() != 0 {
					t.Fatalf("expected no log line, got %q", out.String())
				}
				return
			}
			if len(lines) != 1 {
				t.Fatalf("expected one log line, got %q", out.String())
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
				t.Fatal(err)
			}
			if record["severity"] != tc.severity || record["loop"] != "loop" || record["error"] != tc.err.Error() {
				t.Fatalf("record = %v, want severity %s with loop and cause", record, tc.severity)
			}
		})
	}
}

func TestBackgroundLoopRunnerTriggerWakesImmediatelyAndCoalesces(t *testing.T) {
	runner := NewBackgroundLoopRunner(nil)
	var ticks atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondDone := make(chan struct{})

	if err := runner.Register(BackgroundLoopSpec{
		Name:     "convergence-reconcile",
		Interval: time.Hour,
		Tick: func(context.Context) error {
			n := ticks.Add(1)
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
			} else if n == 2 {
				close(secondDone)
			}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := runner.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer runner.Stop()

	runner.Trigger("unknown-loop")
	runner.Trigger("convergence-reconcile")

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("trigger did not wake loop immediately")
	}

	for range 10 {
		runner.Trigger("convergence-reconcile")
	}
	close(releaseFirst)

	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatal("queued trigger did not fire follow-up tick")
	}

	time.Sleep(50 * time.Millisecond)
	if got := ticks.Load(); got != 2 {
		t.Fatalf("ticks = %d, want 2", got)
	}
}
