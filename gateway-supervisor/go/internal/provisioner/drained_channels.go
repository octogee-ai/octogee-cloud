package provisioner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	drainedChannelsInterval = 2 * time.Second
	drainedChannelsTimeout  = 15 * time.Second
	drainedFile             = "drained.json"
)

type drainRecord struct {
	PodUID      string
	MigrationID string
	DrainedAt   int64
}

func (m *MigrationHTTPState) recordDrain(slug, migration string) error {
	m.drainMu.Lock()
	defer m.drainMu.Unlock()
	file, err := publicationFile(m.OpenClawDir, slug, drainedFile)
	if err != nil {
		return err
	}
	return writeReceipt(file, drainRecord{PodUID: m.LookupEnv("POD_UID"), MigrationID: migration, DrainedAt: time.Now().UnixNano()})
}

func (m *MigrationHTTPState) drainOf(slug string) (drainRecord, error) {
	var drain drainRecord
	file, err := publicationFile(m.OpenClawDir, slug, drainedFile)
	if err != nil {
		return drain, err
	}
	return drain, readReceipt(file, &drain)
}

func (m *MigrationHTTPState) releaseDrain(slug string, seen *drainRecord) error {
	m.drainMu.Lock()
	defer m.drainMu.Unlock()
	if seen != nil {
		drain, err := m.drainOf(slug)
		if err == nil && drain != *seen {
			return nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	file, err := publicationFile(m.OpenClawDir, slug, drainedFile)
	if err != nil {
		return err
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (m *MigrationHTTPState) drains() (map[string]drainRecord, error) {
	entries, err := os.ReadDir(filepath.Join(m.OpenClawDir, publicationRoot))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	out := map[string]drainRecord{}
	var failed error
	for _, entry := range entries {
		drain, err := m.drainOf(entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", entry.Name(), err))
			continue
		}
		out[entry.Name()] = drain
	}
	return out, failed
}

func (m *MigrationHTTPState) runDrainedChannels(ctx context.Context) {
	for sleepCtx(ctx, drainedChannelsInterval) == nil {
		m.stopDrainedChannels(ctx, drainedChannelsTimeout)
	}
}

func (m *MigrationHTTPState) stopDrainedChannels(ctx context.Context, limit time.Duration) {
	drains, err := m.drains()
	if err != nil {
		m.Log(fmt.Sprintf("[fleet] cannot read drained users: %v", err))
	}
	for slug, seen := range drains {
		if HasMountedMarker(m.Lifecycle.CustomersDir, slug) && seen.PodUID == m.LookupEnv("POD_UID") {
			continue
		}
		delete(drains, slug)
		if err := m.releaseDrain(slug, &seen); err != nil {
			m.Log(fmt.Sprintf("[fleet] cannot release drained user %s: %v", slug, err))
		}
	}
	if len(drains) == 0 {
		return
	}
	statusCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	status, err := m.RPC.ChannelsStatus(statusCtx)
	if err != nil {
		return
	}
	for slug, seen := range drains {
		if running := runningAccounts(status, slug); len(running) > 0 {
			if err := m.stopReconnected(ctx, limit, slug, seen, running); err != nil {
				m.Log(fmt.Sprintf("[fleet] cannot keep chat off for drained user %s: %v", slug, err))
			}
		}
	}
}

func (m *MigrationHTTPState) stopReconnected(ctx context.Context, limit time.Duration, slug string, seen drainRecord, accounts []string) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	serving, err := m.servesHere(ctx, slug)
	if err != nil {
		return err
	}
	if serving {
		return m.releaseDrain(slug, &seen)
	}
	if err := m.lockConfig(ctx); err != nil {
		return err
	}
	defer m.unlockConfig()
	drain, err := m.drainOf(slug)
	if errors.Is(err, os.ErrNotExist) || err == nil && drain != seen {
		return nil
	}
	if err != nil {
		return err
	}
	failed := make([]error, len(accounts))
	var wg sync.WaitGroup
	for i, id := range accounts {
		wg.Go(func() {
			if err := m.RPC.ChannelsStop(ctx, "mattermost", id); err != nil {
				failed[i] = fmt.Errorf("%s: %w", id, err)
			}
		})
	}
	wg.Wait()
	if err := errors.Join(failed...); err != nil {
		return err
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
