package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

type ProgressEvent struct {
	Phase     string `json:"phase"`
	Status    string `json:"status"`
	ElapsedMs *int64 `json:"elapsedMs,omitempty"`
}

type ProgressJournalEvent struct {
	ProgressEvent
	At int64 `json:"at"`
}

type ProgressReporter struct {
	Send    func(ctx context.Context, event ProgressEvent) error
	Persist func(ctx context.Context, event ProgressJournalEvent) error
	Logger  *servicelogger.Logger
	Now     func() time.Time

	mu         sync.Mutex
	forwarding bool
	started    map[string]int64
}

func NewProgressReporter(
	send func(ctx context.Context, event ProgressEvent) error,
	persist func(ctx context.Context, event ProgressJournalEvent) error,
	logger *servicelogger.Logger,
	now func() time.Time,
) *ProgressReporter {
	if now == nil {
		now = time.Now
	}
	return &ProgressReporter{
		Send:       send,
		Persist:    persist,
		Logger:     logger,
		Now:        now,
		forwarding: send != nil,
		started:    map[string]int64{},
	}
}

func (r *ProgressReporter) Report(ctx context.Context, phase, status string, atMs int64) error {
	if atMs <= 0 {
		atMs = r.Now().UnixMilli()
	}
	r.mu.Lock()
	if status == "running" {
		r.started[phase] = atMs
	}
	start, hadStart := r.started[phase]
	if status != "running" {
		delete(r.started, phase)
	}
	canForward := r.forwarding
	r.mu.Unlock()

	evt := ProgressEvent{Phase: phase, Status: status}
	if hadStart {
		elapsed := atMs - start
		if elapsed < 0 {
			elapsed = 0
		}
		evt.ElapsedMs = &elapsed
	}
	if r.Logger != nil {
		fields := servicelogger.Fields{"phase": phase, "status": status}
		if evt.ElapsedMs != nil && status != "running" {
			fields["durationMs"] = *evt.ElapsedMs
		}
		r.Logger.Info("migration phase progress", fields)
	}
	if r.Persist != nil {
		if err := r.Persist(ctx, ProgressJournalEvent{ProgressEvent: evt, At: atMs}); err != nil && r.Logger != nil {
			b, _ := json.Marshal(evt)
			r.Logger.Error("migration progress journal write failed", servicelogger.Fields{"error": err.Error(), "event": string(b)})
		}
	}
	if canForward && r.Send != nil {
		if err := r.Send(ctx, evt); err != nil {
			r.mu.Lock()
			r.forwarding = false
			r.mu.Unlock()
			if r.Logger != nil {
				r.Logger.Warn("destination progress unavailable", servicelogger.Fields{"error": err.Error()})
			}
		}
	}
	return nil
}

func (r *ProgressReporter) Run(ctx context.Context, phase string, fn func(context.Context) error) error {
	if err := r.Report(ctx, phase, "running", 0); err != nil {
		return err
	}
	if err := fn(ctx); err != nil {
		_ = r.Report(ctx, phase, "failed", 0)
		return fmt.Errorf("migration phase %s failed: %w", phase, err)
	}
	return r.Report(ctx, phase, "done", 0)
}
