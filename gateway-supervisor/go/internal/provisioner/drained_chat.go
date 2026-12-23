package provisioner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

const (
	drainedChatInterval = 2 * time.Second
	drainedChatRecheck  = 30 * time.Second
	drainedChatLimit    = 15 * time.Second
)

type chatHold struct {
	busy       chan struct{}
	drained    atomic.Bool
	migration  string
	connection int64
	tried      int64
	checkedAt  time.Time
	retryAt    time.Time
	backoff    time.Duration
}

func (h *chatHold) lock(ctx context.Context) error {
	select {
	case h.busy <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		h.unlock()
		return err
	}
	return nil
}

func (h *chatHold) tryLock() bool {
	select {
	case h.busy <- struct{}{}:
		return true
	default:
		return false
	}
}

func (h *chatHold) unlock() { <-h.busy }

func (h *chatHold) drain(migration string) {
	h.migration, h.connection, h.checkedAt = migration, 0, time.Time{}
	h.retryAt, h.backoff = time.Time{}, 0
	h.drained.Store(true)
}

func (h *chatHold) settled(err error) {
	if err == nil {
		h.retryAt, h.backoff = time.Time{}, 0
		return
	}
	h.retryAt = time.Now().Add(h.backoff)
	h.backoff = min(max(2*h.backoff, drainedChatInterval), drainedChatRecheck)
}

func (h *chatHold) heldByOther(migration string) bool {
	return h.drained.Load() && h.migration != migration
}

func (h *chatHold) resumed(migration string) {
	if !h.heldByOther(migration) {
		h.drained.Store(false)
	}
}

func (m *MigrationHTTPState) chatHold(slug string) *chatHold {
	m.chatMu.Lock()
	defer m.chatMu.Unlock()
	h := m.chatHolds[slug]
	if h == nil {
		h = &chatHold{busy: make(chan struct{}, 1)}
		if m.chatHolds == nil {
			m.chatHolds = map[string]*chatHold{}
		}
		m.chatHolds[slug] = h
	}
	return h
}

func (m *MigrationHTTPState) runDrainedChat(ctx context.Context) {
	failing := false
	for sleepCtx(ctx, drainedChatInterval) == nil {
		_, err := m.checkDrainedChat(ctx, drainedChatLimit)
		if err != nil && !failing {
			m.Log(fmt.Sprintf("[fleet] cannot read the chat status for drained users: %v", err))
		}
		failing = err != nil
	}
}

func (m *MigrationHTTPState) checkDrainedChat(ctx context.Context, limit time.Duration) (func(), error) {
	m.chatMu.Lock()
	holds := map[string]*chatHold{}
	for slug, h := range m.chatHolds {
		if h.drained.Load() {
			holds[slug] = h
		}
	}
	m.chatMu.Unlock()
	if len(holds) == 0 {
		return func() {}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	status, err := m.RPC.ChannelsStatus(ctx)
	if err != nil {
		cancel()
		return func() {}, err
	}
	connection := m.RPC.ChannelsStatusConnectionGeneration()
	var wg sync.WaitGroup
	for slug, h := range holds {
		wg.Go(func() {
			if !h.tryLock() {
				return
			}
			defer h.unlock()
			if connection == h.tried && time.Now().Before(h.retryAt) {
				return
			}
			h.tried = connection
			err := m.settleDrainedChat(ctx, slug, h, connection, runningAccounts(status, slug))
			h.settled(err)
			if err != nil {
				m.Log(fmt.Sprintf("[fleet] cannot settle chat of drained user %s: %v", slug, err))
			}
		})
	}
	go func() {
		defer cancel()
		wg.Wait()
	}()
	return wg.Wait, nil
}

func (m *MigrationHTTPState) settleDrainedChat(ctx context.Context, slug string, h *chatHold, connection int64, running []string) error {
	if !h.drained.Load() {
		return nil
	}
	if !HasMountedMarker(m.Lifecycle.CustomersDir, slug) {
		h.drained.Store(false)
		return nil
	}
	stop := len(running) > 0 || connection != h.connection
	if !stop && time.Since(h.checkedAt) < drainedChatRecheck {
		return nil
	}
	serving, err := m.assignedServing(ctx, slug)
	if err != nil {
		return err
	}
	if serving {
		if _, err := sourcetransferstage.SourceReceipt(m.OpenClawDir, slug); !errors.Is(err, os.ErrNotExist) {
			return errors.Join(errors.New("the source is not restored yet"), err)
		}
		if _, _, err := m.servingUser(ctx, slug); err != nil {
			return err
		}
		if err := m.setUserChannels(ctx, slug, true, nil); err != nil {
			return err
		}
		h.drained.Store(false)
		m.Log(fmt.Sprintf("[fleet] turned chat of %s on again: the user serves here", slug))
		return nil
	}
	if !stop {
		h.checkedAt = time.Now()
		return nil
	}
	h.checkedAt = time.Time{}
	cfg, err := m.channelConfig(ctx, nil)
	if err != nil {
		return err
	}
	if err := m.switchAccounts(ctx, append(configuredAccounts(cfg, slug), running...), false); err != nil {
		return err
	}
	h.connection = connection
	if len(running) > 0 {
		m.Log(fmt.Sprintf("[fleet] stopped %d reconnected chat accounts of drained user %s", len(running), slug))
	}
	return nil
}

func (m *MigrationHTTPState) assignedServing(ctx context.Context, slug string) (bool, error) {
	broker := m.Lifecycle.Broker.Base
	uid, err := broker.UIDForSlug(ctx, slug)
	if err != nil || uid == "" {
		return false, err
	}
	rows, err := broker.AssignmentRoster(ctx)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.UID == uid {
			return row.State == "serving", nil
		}
	}
	return false, nil
}

func (m *MigrationHTTPState) drainUserChat(ctx context.Context, slug, migration string) error {
	h := m.chatHold(slug)
	if err := h.lock(ctx); err != nil {
		return errors.Join(errUnconfirmed, err)
	}
	defer h.unlock()
	if m.Lifecycle != nil && m.Lifecycle.GatewayClass == "shared" {
		h.drain(migration)
	}
	return m.setUserChannels(ctx, slug, false, nil)
}
