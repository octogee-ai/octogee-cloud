package loops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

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
