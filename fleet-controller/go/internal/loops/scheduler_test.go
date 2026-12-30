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
	"testing/synctest"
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

func TestBackgroundLoopDeduplicatesIdenticalTickErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		runner := NewBackgroundLoopRunner(servicelogger.New("test", servicelogger.WithWriter(&out)))

		var nextErrA, nextErrB error
		if err := runner.Register(BackgroundLoopSpec{
			Name: "journal-operations",
			Tick: func(context.Context) error { return nextErrA },
		}); err != nil {
			t.Fatal(err)
		}
		if err := runner.Register(BackgroundLoopSpec{
			Name: "other-loop",
			Tick: func(context.Context) error { return nextErrB },
		}); err != nil {
			t.Fatal(err)
		}

		parseRecords := func() []map[string]any {
			t.Helper()
			raw := strings.TrimSpace(out.String())
			if raw == "" {
				return nil
			}
			var records []map[string]any
			for _, line := range strings.Split(raw, "\n") {
				var rec map[string]any
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("unmarshal %q: %v", line, err)
				}
				records = append(records, rec)
			}
			return records
		}

		ctx := context.Background()
		errSame := errors.New("database connection refused")

		// First failure logs ERROR immediately.
		nextErrA = errSame
		_, _ = runner.RunOnce(ctx, "journal-operations")
		recs := parseRecords()
		if len(recs) != 1 || recs[0]["severity"] != "ERROR" || recs[0]["error"] != errSame.Error() {
			t.Fatalf("first failure = %v, want 1 ERROR", recs)
		}
		if _, hasSuppressed := recs[0]["suppressedRepeats"]; hasSuppressed {
			t.Fatalf("first failure should not have suppressedRepeats: %v", recs[0])
		}

		// Consecutive identical failures within 5m are suppressed.
		for range 3 {
			time.Sleep(5 * time.Second)
			_, _ = runner.RunOnce(ctx, "journal-operations")
		}
		if got := len(parseRecords()); got != 1 {
			t.Fatalf("got %d logs during 5m suppression window, want 1: %s", got, out.String())
		}

		// Independent loop with the same error string still logs immediately.
		nextErrB = errSame
		_, _ = runner.RunOnce(ctx, "other-loop")
		recs = parseRecords()
		if len(recs) != 2 || recs[1]["loop"] != "other-loop" {
			t.Fatalf("independent loop did not log immediately: %v", recs)
		}

		// After 5 minutes elapsed since last log, emit periodic summary with suppressedRepeats.
		time.Sleep(5 * time.Minute)
		_, _ = runner.RunOnce(ctx, "journal-operations")
		recs = parseRecords()
		if len(recs) != 3 {
			t.Fatalf("expected summary ERROR after 5m, got %d logs: %s", len(recs), out.String())
		}
		if recs[2]["severity"] != "ERROR" || recs[2]["error"] != errSame.Error() || recs[2]["suppressedRepeats"] != float64(3) {
			t.Fatalf("summary record = %v, want suppressedRepeats=3", recs[2])
		}

		// Error string change after additional suppressed repeats reports previousSuppressedRepeats.
		for range 2 {
			time.Sleep(5 * time.Second)
			_, _ = runner.RunOnce(ctx, "journal-operations")
		}
		errDifferent := errors.New("statement timeout")
		nextErrA = errDifferent
		time.Sleep(5 * time.Second)
		_, _ = runner.RunOnce(ctx, "journal-operations")
		recs = parseRecords()
		if len(recs) != 4 || recs[3]["error"] != errDifferent.Error() {
			t.Fatalf("changed error did not log immediately: %v", recs)
		}
		if recs[3]["previousSuppressedRepeats"] != float64(2) || recs[3]["previousError"] != errSame.Error() {
			t.Fatalf("changed error did not report prior suppressed repeats: %v", recs[3])
		}

		// Recovery after suppressed repeats emits INFO reporting the dropped count,
		// and resets suppression so the next failure logs immediately.
		for range 2 {
			time.Sleep(5 * time.Second)
			_, _ = runner.RunOnce(ctx, "journal-operations")
		}
		nextErrA = nil
		time.Sleep(5 * time.Second)
		_, _ = runner.RunOnce(ctx, "journal-operations")
		recs = parseRecords()
		if len(recs) != 5 || recs[4]["severity"] != "INFO" || recs[4]["suppressedRepeats"] != float64(2) || recs[4]["previousError"] != errDifferent.Error() {
			t.Fatalf("recovery after suppressed repeats = %v, want INFO with suppressedRepeats=2", recs)
		}
		nextErrA = errDifferent
		time.Sleep(5 * time.Second)
		_, _ = runner.RunOnce(ctx, "journal-operations")
		recs = parseRecords()
		if len(recs) != 6 || recs[5]["severity"] != "ERROR" || recs[5]["error"] != errDifferent.Error() {
			t.Fatalf("error after recovery did not log immediately: %v", recs)
		}
	})
}
