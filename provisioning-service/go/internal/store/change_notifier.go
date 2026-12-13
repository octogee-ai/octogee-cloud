package store

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
)

const (
	PollInterval              = 2 * time.Second
	ConnectedFallbackInterval = 10 * time.Second
	maxTrackedUIDEpochs       = 4096
)

type waiter struct {
	uid string
	ch  chan struct{}
}

type ChangeNotifier struct {
	db                 *Database
	log                *logger.Logger
	startMu            sync.Mutex
	mu                 sync.Mutex
	waiters            map[*waiter]struct{}
	uidEpochs          map[string]uint64
	sequence           uint64
	globalWakeSequence uint64
	connected          bool
	stopped            bool
	cancel             context.CancelFunc
	done               chan struct{}
}

func NewChangeNotifier(db *Database, log *logger.Logger) *ChangeNotifier {
	return &ChangeNotifier{
		db:        db,
		log:       log,
		waiters:   make(map[*waiter]struct{}),
		uidEpochs: make(map[string]uint64),
	}
}

func (n *ChangeNotifier) Epoch() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.sequence
}

func (n *ChangeNotifier) EpochFor(uid string) uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	if e := n.uidEpochs[uid]; e > n.globalWakeSequence {
		return e
	}
	return n.globalWakeSequence
}

func (n *ChangeNotifier) connectAndListen(ctx context.Context) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	connCfg := n.db.PoolConfig.ConnConfig.Copy()
	if connCfg.RuntimeParams == nil {
		connCfg.RuntimeParams = make(map[string]string)
	}
	connCfg.RuntimeParams["application_name"] = "provisioning-service-listen"
	conn, err := pgx.ConnectConfig(ctx, connCfg)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, "LISTEN "+ChangesChannel); err != nil {
		_ = conn.Close(context.Background())
		return nil, err
	}
	return conn, nil
}

func (n *ChangeNotifier) Start(ctx context.Context) error {
	n.startMu.Lock()
	defer n.startMu.Unlock()
	n.mu.Lock()
	if n.stopped || n.done != nil {
		n.mu.Unlock()
		return nil
	}
	n.mu.Unlock()
	conn, err := n.connectAndListen(ctx)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	n.mu.Lock()
	if n.stopped {
		n.mu.Unlock()
		cancel()
		return conn.Close(context.Background())
	}
	n.connected = true
	n.cancel = cancel
	n.done = make(chan struct{})
	n.mu.Unlock()
	n.WakeAll("")
	go n.listenLoop(runCtx, conn)
	return nil
}

func reconnectDelay(failures int) time.Duration {
	ceiling := min(30*time.Second, 500*time.Millisecond<<min(failures, 6))
	return ceiling/2 + time.Duration(rand.Int64N(int64(ceiling/2)+1))
}

func (n *ChangeNotifier) listenLoop(ctx context.Context, conn *pgx.Conn) {
	defer close(n.done)
	defer func() {
		if conn != nil {
			_ = conn.Close(context.Background())
		}
		n.mu.Lock()
		n.connected = false
		n.mu.Unlock()
	}()

	failures := 0
	for {
		if conn == nil {
			jitter := reconnectDelay(failures)
			timer := time.NewTimer(jitter)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			nextConn, err := n.connectAndListen(ctx)
			if err != nil {
				failures++
				if ctx.Err() == nil && n.log != nil {
					log := n.log.Warn
					if failures >= 3 {
						log = n.log.Error
					}
					log("change listener reconnect failed", map[string]any{"error": err.Error(), "failures": failures})
				}
				continue
			}
			failures = 0
			conn = nextConn
			n.mu.Lock()
			n.connected = true
			n.mu.Unlock()
			n.WakeAll("")
		}

		notif, err := conn.WaitForNotification(ctx)
		if err != nil {
			_ = conn.Close(context.Background())
			conn = nil
			n.mu.Lock()
			n.connected = false
			stopped := n.stopped
			n.mu.Unlock()
			if stopped || ctx.Err() != nil {
				return
			}
			if n.log != nil {
				n.log.Warn("change listener connection failed; waiters fall back to polling", map[string]any{"error": err.Error()})
			}
			continue
		}
		n.WakeAll(notif.Payload)
	}
}

func (n *ChangeNotifier) WakeAll(uid string) {
	n.mu.Lock()
	n.sequence++
	if uid != "" {
		if len(n.uidEpochs) >= maxTrackedUIDEpochs {
			n.globalWakeSequence = n.sequence
			clear(n.uidEpochs)
		}
		n.uidEpochs[uid] = n.sequence
		for w := range n.waiters {
			if w.uid == "" || w.uid == uid {
				delete(n.waiters, w)
				close(w.ch)
			}
		}
		n.mu.Unlock()
		return
	}
	n.globalWakeSequence = n.sequence
	for w := range n.waiters {
		delete(n.waiters, w)
		close(w.ch)
	}
	n.mu.Unlock()
}

func (n *ChangeNotifier) WaitSince(ctx context.Context, sinceEpoch uint64, timeout time.Duration, uid string) {
	if timeout == 0 || ctx.Err() != nil {
		return
	}
	n.mu.Lock()
	var current uint64
	if uid == "" {
		current = n.sequence
	} else {
		current = n.globalWakeSequence
		if e := n.uidEpochs[uid]; e > current {
			current = e
		}
	}
	if current > sinceEpoch {
		n.mu.Unlock()
		return
	}
	capDur := PollInterval
	if n.connected {
		capDur = ConnectedFallbackInterval
	}
	waitDur := capDur
	if timeout > 0 && timeout < waitDur {
		waitDur = timeout
	}
	w := &waiter{uid: uid, ch: make(chan struct{})}
	n.waiters[w] = struct{}{}
	n.mu.Unlock()

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-w.ch:
	case <-timer.C:
	case <-ctx.Done():
	}

	n.mu.Lock()
	delete(n.waiters, w)
	n.mu.Unlock()
}

func (n *ChangeNotifier) Stop() {
	n.mu.Lock()
	n.stopped = true
	cancel := n.cancel
	done := n.done
	n.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	n.WakeAll("")
	if done != nil {
		<-done
	}
}
