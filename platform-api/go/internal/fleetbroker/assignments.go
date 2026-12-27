package fleetbroker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func handleAssignmentRoster(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	if _, ok := revisionGate(w, r, deps, b, body, true); !ok {
		return
	}
	rows, err := deps.Store.ListAssignments(r.Context(), b.GatewayID)
	if err != nil {
		server.WriteError(w, 502, "invalid_assignment_roster")
		return
	}
	users, err := deps.Store.ListUsersByGateway(r.Context(), b.GatewayID)
	if err != nil {
		server.WriteError(w, 502, "invalid_assignment_roster")
		return
	}
	restoring := map[string]bool{}
	for _, u := range users {
		restoring[u.UID] = u.Fences.RestoreFence != nil
	}
	out := make([]map[string]any, 0, len(rows))
	for _, a := range rows {
		row := map[string]any{"uid": a.UID, "state": a.State, "epoch": a.Epoch}
		if restoring[a.UID] {
			row["restorePending"] = true
		}
		out = append(out, row)
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, 200, map[string]any{"assignments": out})
}

type assignmentWatches struct {
	aggregates []string
	workspace  bool
	mu         sync.Mutex
	store      FleetBrokerStore
	current    *assignmentGroup
}

type assignmentGroup struct {
	listeners map[chan struct{}]string
	stop      context.CancelFunc
}

func (ws *assignmentWatches) subscribe(gatewayID string) (<-chan struct{}, func(), error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.current == nil {
		ctx, stop := context.WithCancel(context.Background())
		group := &assignmentGroup{listeners: map[chan struct{}]string{}, stop: stop}
		for _, name := range ws.aggregates {
			sub, err := ws.store.WatchAggregate(ctx, name)
			if err != nil || sub == nil {
				stop()
				return nil, nil, errors.New("watch unavailable")
			}
			go ws.consume(ctx, group, sub, name)
		}
		ws.current = group
	}
	g := ws.current
	ch := make(chan struct{}, 1)
	g.listeners[ch] = gatewayID
	ch <- struct{}{}
	return ch, func() {
		ws.mu.Lock()
		defer ws.mu.Unlock()
		delete(g.listeners, ch)
		if len(g.listeners) == 0 && ws.current == g {
			ws.current = nil
			g.stop()
		}
	}, nil
}

func (ws *assignmentWatches) consume(ctx context.Context, g *assignmentGroup, sub *platformstate.WatchSubscription, aggregate string) {
	defer sub.Close()
	defer func() {
		ws.mu.Lock()
		defer ws.mu.Unlock()
		if ws.current == g {
			ws.current = nil
			for ch := range g.listeners {
				close(ch)
			}
			g.stop()
		}
	}()
	old := map[string]string{}
	keyOf := func(row map[string]any) string {
		id := stringField(row, "gateway_id")
		uid := stringField(row, "uid")
		switch aggregate {
		case "builders":
			return uid
		case "assignments":
			return id + "/" + uid
		default:
			return id
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.Errors:
			return
		case ev, ok := <-sub.Events:
			if !ok {
				return
			}
			touched := map[string]bool{}
			if ev.Kind == platformstate.WatchEventSnapshot && !ws.workspace {
				clear(old)
				for _, row := range ev.Records {
					old[keyOf(row)] = stringField(row, "gateway_id")
				}
			}
			for _, change := range ev.Changes {
				if ws.workspace {
					slug, _, _ := strings.Cut(change.Key, "/")
					touched[slug] = true
					continue
				}
				touched[old[change.Key]] = true
				if change.Type == platformstate.WatchChangeRemoved {
					delete(old, change.Key)
				} else {
					id := stringField(change.Record, "gateway_id")
					touched[id] = true
					old[change.Key] = id
				}
			}
			ws.mu.Lock()
			for ch, id := range g.listeners {
				if ev.Kind != platformstate.WatchEventChanges || touched[id] {
					select {
					case ch <- struct{}{}:
					default:
					}
				}
			}
			ws.mu.Unlock()
		}
	}
}

func handleAssignmentWatch(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	if _, ok := revisionGate(w, r, deps, b, body, false); !ok {
		return
	}
	var workspaceEvents <-chan struct{}
	if body["workspaceAccess"] == true {
		if deps.WorkspaceAccess == nil {
			server.WriteError(w, 503, "watch_unavailable")
			return
		}
		slug, allowed, err := deps.WorkspaceAccess.WorkspaceSlug(r.Context(), b.GatewayID)
		if err != nil {
			server.WriteError(w, 503, "watch_unavailable")
			return
		}
		if !allowed {
			server.WriteError(w, 403, "forbidden")
			return
		}
		events, cancel, err := deps.workspaceWatches.subscribe(slug)
		if err != nil {
			server.WriteError(w, 503, "watch_unavailable")
			return
		}
		defer cancel()
		workspaceEvents = events
	}
	events, cancel, err := deps.watches.subscribe(b.GatewayID)
	if err != nil {
		server.WriteError(w, 503, "watch_unavailable")
		return
	}
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	ctl := http.NewResponseController(w)
	if err := ctl.Flush(); err != nil {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	expiry := time.NewTimer(5 * time.Minute)
	defer expiry.Stop()
	for {
		var frame string
		select {
		case <-r.Context().Done():
			return
		case <-expiry.C:
			return
		case <-heartbeat.C:
			frame = ": keepalive\n\n"
		case _, open := <-events:
			if !open {
				return
			}
			frame = "data: changed\n\n"
		case _, open := <-workspaceEvents:
			if !open {
				return
			}
			frame = "data: workspace\n\n"
		}
		if _, err := io.WriteString(w, frame); err != nil {
			return
		}
		if err := ctl.Flush(); err != nil {
			return
		}
	}
}
