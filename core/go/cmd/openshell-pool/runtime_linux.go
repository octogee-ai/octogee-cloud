package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	trusted "github.com/octogee-ai/octogee-cloud/core/go/openshellruntime"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
)

const meterReady = "/run/meter-ready"

// The only operation available to the operator is a live placement audit.
// Compare the observed placement with the current independent lease and
// verify that exact workspace and grant through the provider once more.
func auditPlacement(ctx context.Context, authority trusted.History, q trusted.Request) error {
	p, err := authority.Admit(ctx, q.PlacementID, q.Epoch)
	if err != nil || p.PlacementID != q.PlacementID || p.Epoch != q.Epoch || p.WorkspaceID != q.WorkspaceID || p.TenantID != q.TenantID || p.BuilderID != q.BuilderID {
		return pool.ErrStale
	}
	return authority.CheckWorkspace(ctx, p)
}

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
	operation := func(ctx context.Context, q trusted.Request) error {
		return auditPlacement(ctx, authority, q)
	}
	err = trusted.Serve(ctx, cfg, svc.PlacementAuthority, operation, func(ctx context.Context, submit trusted.Submit) error {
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
			err := r.auditOnce(ctx, db, probe, func(job context.Context) error {
				return submit(job, trusted.Request{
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
