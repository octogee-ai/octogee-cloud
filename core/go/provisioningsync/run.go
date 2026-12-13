package provisioningsync

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type page struct {
	Items                          []*resource
	Deleted                        []struct{ UID string }
	ResourceVersion, NextPageToken string
}

func (s *Sync) snapshot(ctx context.Context) (map[string]*resource, string, error) {
	cache := map[string]*resource{}
	cursor := ""
	q := url.Values{}
	for {
		var p page
		if err := s.request(ctx, "GET", "/v1/provisionings", q, nil, "", &p); err != nil {
			return nil, "", err
		}
		if p.ResourceVersion == "" {
			return nil, "", errResponse
		}
		if cursor == "" {
			cursor = p.ResourceVersion
		}
		for _, item := range p.Items {
			if item != nil {
				cache[item.UID] = item
			}
		}
		if p.NextPageToken == "" {
			return cache, cursor, nil
		}
		if p.NextPageToken == q.Get("pageToken") {
			return nil, "", errResponse
		}
		q.Set("pageToken", p.NextPageToken)
	}
}
func (s *Sync) watch(ctx context.Context, cursor string, pages chan<- page) error {
	for {
		q := url.Values{"watch": {"true"}, "resourceVersion": {cursor}, "timeoutSeconds": {"60"}}
		var p page
		if err := s.request(ctx, "GET", "/v1/provisionings", q, nil, "", &p); err != nil {
			return err
		}
		if p.ResourceVersion == "" {
			return errResponse
		}
		if p.ResourceVersion == cursor && len(p.Items) == 0 && len(p.Deleted) == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		cursor = p.ResourceVersion
		select {
		case <-ctx.Done():
			return ctx.Err()
		case pages <- p:
		}
	}
}

type taskResult struct {
	uid string
	err error
}

func (s *Sync) observe(uid string, err error, attempt int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.refused, uid)
		delete(s.failures, uid)
		return
	}
	since := time.Now().UTC().Format(time.RFC3339)
	if err == errConflict || err == errSlug {
		delete(s.failures, uid)
		if v := s.refused[uid]; v != nil {
			since = v["since"].(string)
		}
		s.refused[uid] = object{"uid": uid, "since": since, "outcome": err.Error(), "reason": err.Error()}
		return
	}
	delete(s.refused, uid)
	if v := s.failures[uid]; v != nil {
		since = v["since"].(string)
	}
	s.failures[uid] = object{"uid": uid, "since": since, "attempts": attempt, "reason": "provisioning reconciliation unavailable"}
}

func (s *Sync) Run(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	cache, cursor, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	sub, err := s.store.Watch(ctx, platformstate.WatchRequest{Aggregate: "builders"}, platformstate.WatchOptions{})
	if err != nil {
		return errors.New("provisioning user watch unavailable")
	}
	defer sub.Close()
	pages := make(chan page, 1)
	stopped := make(chan error, 1)
	workers.Go(func() { stopped <- s.watch(ctx, cursor, pages) })
	ready := map[string]time.Time{}
	attempts := map[string]int{}
	activeUsers := map[string]bool{}
	busy := map[string]bool{}
	finished := make(chan taskResult, 4)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	resync := time.NewTicker(10 * time.Minute)
	defer resync.Stop()
	enqueue := func(uid string) {
		if activeUsers[uid] {
			ready[uid] = time.Time{}
		}
	}
	admit := func(uid string, record object) {
		if record["admitted"] != true {
			delete(activeUsers, uid)
			delete(ready, uid)
			delete(attempts, uid)
			s.observe(uid, nil, 0)
			return
		}
		slug, _ := record["slug"].(string)
		seen := cache[uid]
		if !activeUsers[uid] || seen == nil || seen.Spec["slug"] != slug {
			activeUsers[uid] = true
			enqueue(uid)
		}
	}
	for {
		if len(busy) < 4 && ctx.Err() == nil {
			now := time.Now()
			for uid, at := range ready {
				if busy[uid] || at.After(now) {
					continue
				}
				seen := cache[uid]
				delete(ready, uid)
				busy[uid] = true
				workers.Go(func() { finished <- taskResult{uid, s.reconcile(ctx, uid, seen)} })
				if len(busy) >= 4 {
					break
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-stopped:
			if ctx.Err() != nil {
				return nil
			}
			return err
		case _, ok := <-sub.Errors:
			if !ok && ctx.Err() != nil {
				return nil
			}
			return errors.New("provisioning user watch interrupted")
		case ev, ok := <-sub.Events:
			if !ok {
				return nil
			}
			if ev.Kind == platformstate.WatchEventSnapshot {
				activeUsers = map[string]bool{}
				ready = map[string]time.Time{}
				for _, rec := range ev.Records {
					uid, _ := rec["uid"].(string)
					admit(uid, rec)
				}
			}
			for _, change := range ev.Changes {
				admit(change.Key, change.Record)
			}
		case p := <-pages:
			for _, item := range p.Items {
				if item != nil {
					cache[item.UID] = item
					enqueue(item.UID)
				}
			}
			for _, item := range p.Deleted {
				delete(cache, item.UID)
				enqueue(item.UID)
			}
		case result := <-finished:
			uid := result.uid
			delete(busy, uid)
			if !activeUsers[uid] {
				continue
			}
			if result.err != nil {
				attempts[uid]++
				if _, pending := ready[uid]; !pending {
					ready[uid] = time.Now().Add(min(10*time.Minute, 5*time.Second<<min(7, attempts[uid]-1)))
				}
			} else {
				delete(attempts, uid)
			}
			s.observe(uid, result.err, attempts[uid])
		case <-resync.C:
			for uid := range activeUsers {
				enqueue(uid)
			}
		case <-tick.C:
		}
	}
}
