package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	trusted "github.com/octogee-ai/octogee-cloud/core/go/openshellruntime"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

const meterReady = "/run/meter-ready"

func waitForMeter(ctx context.Context, dir string) error {
	// ProbeMeter checks this boot owner's authenticated socket. It does not
	// prove that the collector has received a particular observation.
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if wait.Err() != nil {
			return errRuntime
		}
		if producer.ProbeMeter(wait, dir) {
			return nil
		}
		select {
		case <-wait.Done():
			return errRuntime
		case <-ticker.C:
		}
	}
}

func (c config) runRuntime(ctx context.Context, db *pgxpool.Pool, svc *service.Service, recovered *atomic.Pointer[meterProbe]) error {
	r := c.TrustedRuntime
	cfg := trusted.Config{
		Lifecycle:   producer.LifecycleConfig{Enabled: true, WorkerID: r.WorkerID, BootID: r.BootID, JournalDir: "/state/journal", Socket: "/run/observer/events.sock", MeterUID: 65532},
		EvidenceDir: "/state/evidence", Realm: c.Routes[r.WorkerID].Realm, MaxConcurrent: 1,
	}
	authority, err := svc.PlacementAuthority(r.WorkerID, cfg.Realm)
	if err != nil {
		return errRuntime
	}
	err = trusted.Run(ctx, cfg, authority, func(ctx context.Context, runtime *trusted.Runtime) error {
		// The owner holds the boot log and source locks, validated any replay
		// and published its private socket. Normal metering continues even after
		// the single dispatch finishes or its outcome requires investigation.
		if waitForMeter(ctx, meterReady) != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return errRuntime
		}
		probe := meterProbe(func(request context.Context) bool {
			// Carry this owner's private link while respecting the caller's timeout.
			check, cancel := context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(request, cancel)()
			return request.Err() == nil && producer.ProbeMeter(check, meterReady) && request.Err() == nil
		})
		recovered.Store(&probe)
		defer recovered.Store(nil)
		if q := r.Assignment; q != nil {
			err := r.auditOnce(ctx, db, probe, func(job context.Context) (usage.AuditReceipt, error) {
				return runtime.AuditPlacement(job, trusted.Request{
					PlacementID: q.PlacementID, Epoch: q.Epoch, WorkspaceID: q.WorkspaceID,
					TenantID: q.TenantID, BuilderID: q.BuilderID, WorkloadID: q.WorkloadID, SessionID: q.SessionID,
				})
			})
			if err != nil {
				slog.Warn("trusted TEST placement audit unconfirmed, reconcile before issuing another assignment")
			} else {
				slog.Info("trusted TEST placement audit completed, verify collection separately")
			}
		}
		<-ctx.Done()
		return context.Cause(ctx)
	})
	if ctx.Err() != nil && (err == context.Canceled || err == context.Cause(ctx)) {
		return nil
	}
	return errRuntime
}
