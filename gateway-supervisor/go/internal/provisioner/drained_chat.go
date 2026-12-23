package provisioner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"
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
	checkedAt  time.Time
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
	h.drained.Store(true)
}

func (h *chatHold) resumed(migration string) {
	if h.migration == "" || h.migration == migration {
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
	recovered := false
	for sleepCtx(ctx, drainedChatInterval) == nil {
		if !recovered {
			err := m.recoverDrainedChat(ctx)
			recovered = err == nil
			if err != nil {
				m.Log(fmt.Sprintf("[fleet] cannot read which users are being moved out: %v", err))
			}
		}
		m.checkDrainedChat(ctx, drainedChatLimit)
	}
}

func (m *MigrationHTTPState) recoverDrainedChat(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, drainedChatLimit)
	defer cancel()
	broker := m.Lifecycle.Broker.Base
	rows, err := broker.AssignmentRoster(ctx)
	if err != nil {
		return err
	}
	leaving := map[string]bool{}
	for _, row := range rows {
		if row.State == "quiescing" {
			leaving[row.UID] = true
		}
	}
	if len(leaving) == 0 {
		return nil
	}
	for _, slug := range ListLocalUserDirs(m.Lifecycle.CustomersDir) {
		if !HasMountedMarker(m.Lifecycle.CustomersDir, slug) {
			continue
		}
		uid, err := broker.UIDForSlug(ctx, slug)
		if err != nil {
			return err
		}
		if !leaving[uid] {
			continue
		}
		h := m.chatHold(slug)
		if err := h.lock(ctx); err != nil {
			return err
		}
		if !h.drained.Load() {
			h.drain("")
		}
		h.unlock()
	}
	return nil
}

func (m *MigrationHTTPState) checkDrainedChat(ctx context.Context, limit time.Duration) {
	m.chatMu.Lock()
	holds := maps.Clone(m.chatHolds)
	m.chatMu.Unlock()
	maps.DeleteFunc(holds, func(_ string, h *chatHold) bool { return !h.drained.Load() })
	if len(holds) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	status, err := m.RPC.ChannelsStatus(ctx)
	if err != nil {
		return
	}
	connection := m.RPC.ChannelsStatusConnectionGeneration()
	var wg sync.WaitGroup
	for slug, h := range holds {
		wg.Go(func() {
			if !h.tryLock() {
				return
			}
			defer h.unlock()
			if err := m.settleDrainedChat(ctx, slug, h, connection, len(runningAccounts(status, slug))); err != nil {
				m.Log(fmt.Sprintf("[fleet] cannot settle chat of drained user %s: %v", slug, err))
			}
		})
	}
	wg.Wait()
}

func (m *MigrationHTTPState) settleDrainedChat(ctx context.Context, slug string, h *chatHold, connection int64, running int) error {
	if !h.drained.Load() {
		return nil
	}
	if !HasMountedMarker(m.Lifecycle.CustomersDir, slug) {
		h.drained.Store(false)
		return nil
	}
	stop := running > 0 || connection != h.connection
	if !stop && time.Since(h.checkedAt) < drainedChatRecheck {
		return nil
	}
	serving, err := m.assignedServing(ctx, slug)
	if err != nil {
		return err
	}
	if serving {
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
	if err := m.setUserChannels(ctx, slug, false, nil); err != nil {
		return err
	}
	h.connection = connection
	if running > 0 {
		m.Log(fmt.Sprintf("[fleet] stopped %d reconnected chat accounts of drained user %s", running, slug))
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
	h.drain(migration)
	return m.setUserChannels(ctx, slug, false, nil)
}
