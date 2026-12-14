package platformstate

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// LISTEN is connection-scoped. Each pool/channel has a single independent
// connection; snapshots and change-log reads retain the entire query pool.
type listenerKey struct {
	pool    *pgxpool.Pool
	channel string
}

type listener struct {
	cancel  context.CancelFunc
	done    chan struct{}
	watches map[chan struct{}]string
}

var listeners = struct {
	sync.Mutex
	byKey map[listenerKey]*listener
}{byKey: make(map[listenerKey]*listener)}

func subscribeNotifications(pool *pgxpool.Pool, channel, aggregate string, wake chan struct{}, initial, maximum time.Duration) func() {
	key := listenerKey{pool, channel}
	listeners.Lock()
	l := listeners.byKey[key]
	if l == nil {
		ctx, cancel := context.WithCancel(context.Background())
		l = &listener{cancel: cancel, done: make(chan struct{}), watches: make(map[chan struct{}]string)}
		listeners.byKey[key] = l
		go l.listen(ctx, key, initial, maximum)
	}
	l.watches[wake] = aggregate
	listeners.Unlock()
	return func() {
		listeners.Lock()
		delete(l.watches, wake)
		last := len(l.watches) == 0
		if last {
			delete(listeners.byKey, key)
			l.cancel()
		}
		listeners.Unlock()
		if last {
			<-l.done
		}
	}
}

func (l *listener) notify(payload string) {
	listeners.Lock()
	defer listeners.Unlock()
	for wake, aggregate := range l.watches {
		if payload == "" || payload == aggregate {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}
}

func (l *listener) listen(ctx context.Context, key listenerKey, initial, maximum time.Duration) {
	defer close(l.done)
	cfg := key.pool.Config()
	delay := initial
	for ctx.Err() == nil {
		// Reapply connection hooks on reconnect, including rotating credentials.
		if l.connected(ctx, cfg, key.channel) {
			delay = initial
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, maximum)
	}
}

// connected returns whether LISTEN succeeded. Polling remains active across
// failures and reconnects wake every subscriber to cover missed notifications.
func (l *listener) connected(ctx context.Context, cfg *pgxpool.Config, channel string) bool {
	cc := cfg.ConnConfig.Copy()
	if cfg.BeforeConnect != nil && cfg.BeforeConnect(ctx, cc) != nil {
		return false
	}
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return false
	}
	defer func() {
		if cfg.BeforeClose != nil {
			cfg.BeforeClose(conn)
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	if cfg.AfterConnect != nil && cfg.AfterConnect(ctx, conn) != nil {
		return false
	}
	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		return false
	}
	l.notify("")
	for ctx.Err() == nil {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			break
		}
		if n != nil {
			l.notify(n.Payload)
		}
	}
	return true
}
