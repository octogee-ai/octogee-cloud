package provisioner

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"
)

const (
	drainedChannelsInterval = 2 * time.Second
	drainedChannelsTimeout  = 15 * time.Second
)

func (m *MigrationHTTPState) setDrained(slug string, drained bool) {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	if !drained {
		delete(m.drained, slug)
		return
	}
	if m.drained == nil {
		m.drained = make(map[string]bool)
	}
	m.drained[slug] = true
}

func (m *MigrationHTTPState) drainedUsers() []string {
	m.transferMu.Lock()
	defer m.transferMu.Unlock()
	return slices.Sorted(maps.Keys(m.drained))
}

func (m *MigrationHTTPState) runDrainedChannels(ctx context.Context) {
	for sleepCtx(ctx, drainedChannelsInterval) == nil {
		m.stopDrainedChannels(ctx)
	}
}

func (m *MigrationHTTPState) stopDrainedChannels(ctx context.Context) {
	var users []string
	for _, slug := range m.drainedUsers() {
		if HasMountedMarker(m.Lifecycle.CustomersDir, slug) {
			users = append(users, slug)
		} else {
			m.setDrained(slug, false)
		}
	}
	if len(users) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, drainedChannelsTimeout)
	defer cancel()
	status, err := m.RPC.ChannelsStatus(ctx)
	if err != nil {
		return
	}
	for _, slug := range users {
		if running := runningAccounts(status, slug); len(running) > 0 {
			if err := m.stopReconnected(ctx, slug, running); err != nil {
				m.Log(fmt.Sprintf("[fleet] cannot keep chat off for drained user %s: %v", slug, err))
			}
		}
	}
}

func (m *MigrationHTTPState) stopReconnected(ctx context.Context, slug string, accounts []string) error {
	if err := m.lockConfig(ctx); err != nil {
		return err
	}
	defer m.unlockConfig()
	if !slices.Contains(m.drainedUsers(), slug) {
		return nil
	}
	serving, err := m.servesHere(ctx, slug)
	if err != nil {
		return err
	}
	if serving {
		m.setDrained(slug, false)
		return nil
	}
	for _, id := range accounts {
		if err := m.RPC.ChannelsStop(ctx, "mattermost", id); err != nil {
			return err
		}
	}
	m.Log(fmt.Sprintf("[fleet] stopped %d reconnected chat accounts of drained user %s", len(accounts), slug))
	return nil
}

func (m *MigrationHTTPState) servesHere(ctx context.Context, slug string) (bool, error) {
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
