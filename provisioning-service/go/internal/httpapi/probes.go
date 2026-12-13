package httpapi

import (
	"context"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/store"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/worker"
)

const ProbeRefreshInterval = 5 * time.Second

type ProbeState struct {
	db       *store.Database
	queue    *worker.WorkQueue
	log      *logger.Logger
	mu       sync.RWMutex
	ready    bool
	snapshot *metrics.WorkSnapshot
	cancel   context.CancelFunc
	done     chan struct{}
}

func NewProbeState(db *store.Database, queue *worker.WorkQueue, log *logger.Logger) *ProbeState {
	return &ProbeState{
		db:    db,
		queue: queue,
		log:   log,
	}
}

func (p *ProbeState) Refresh(ctx context.Context) {
	var one int
	if err := p.db.Pool.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
		p.mu.Lock()
		p.ready = false
		p.mu.Unlock()
		if p.log != nil {
			p.log.Error("readiness check failed", map[string]any{"error": err.Error()})
		}
		return
	}
	snap, err := p.queue.Snapshot(ctx)
	if err != nil {
		p.mu.Lock()
		p.ready = false
		p.mu.Unlock()
		if p.log != nil {
			p.log.Error("readiness check failed", map[string]any{"error": err.Error()})
		}
		return
	}
	p.mu.Lock()
	p.snapshot = &snap
	p.ready = true
	p.mu.Unlock()
}

func (p *ProbeState) Ready() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.ready
}

func (p *ProbeState) Snapshot() *metrics.WorkSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.snapshot
}

func (p *ProbeState) Start(interval time.Duration) {
	if interval <= 0 {
		interval = ProbeRefreshInterval
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	p.mu.Lock()
	p.cancel = cancel
	p.done = done
	p.mu.Unlock()
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reqCtx, reqCancel := context.WithTimeout(ctx, 5*time.Second)
				p.Refresh(reqCtx)
				reqCancel()
			}
		}
	}()
}

func (p *ProbeState) Stop() {
	p.mu.Lock()
	cancel := p.cancel
	done := p.done
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}
