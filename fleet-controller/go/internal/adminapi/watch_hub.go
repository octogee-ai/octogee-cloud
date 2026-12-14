package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	defaultStateChangesLimit    = 200
	maxStateChangesLimit        = 500
	defaultStateChangeMaxBuffer = 10000
	defaultStateChangePrimeWait = 10 * time.Second
	defaultFleetEventLinger     = 10 * time.Minute
	gatewayUnreachableAfterMs   = int64(180000)
	gatewayHeartbeatIntervalMs  = int64(30000)
	glmGatewaysCollectionName   = "glmGateways"
	glmOperationsCollectionName = "glmOperations"
)

var stateChangeAggregates = []string{
	"builders",
	"workspaces",
	"workspaceMembers",
	"workspaceProjects",
	"workspaceProjectMembers",
	"workspaceChannels",
	"agentIdentities",
}

var (
	supportedStateChangeAggregates = map[string]bool{
		"builders":                true,
		"workspaces":              true,
		"workspaceMembers":        true,
		"workspaceProjects":       true,
		"workspaceProjectMembers": true,
		"workspaceChannels":       true,
		"agentIdentities":         true,
	}
	changeCursorRe   = regexp.MustCompile(`^c:([A-Za-z0-9_-]+):(\d+)$`)
	snapshotCursorRe = regexp.MustCompile(`^s:([A-Za-z0-9_-]+):(\d+):(\d+)$`)
)

type WatchSubscriptionHandle struct {
	Events <-chan platformstate.WatchEvent
	Errors <-chan error
	Close  func()
}

type WatchClient interface {
	Watch(ctx context.Context, req platformstate.WatchRequest, opts platformstate.WatchOptions) (*WatchSubscriptionHandle, error)
}

type StoreWatchClient struct {
	Store *platformstate.Store
}

func (c *StoreWatchClient) Watch(ctx context.Context, req platformstate.WatchRequest, opts platformstate.WatchOptions) (*WatchSubscriptionHandle, error) {
	if c == nil || c.Store == nil {
		return nil, errors.New("watch store is not configured")
	}
	if req.Aggregate == "config" || req.Aggregate == "workspaces" || req.Aggregate == "workspaceMembers" ||
		req.Aggregate == "workspaceProjects" || req.Aggregate == "workspaceProjectMembers" ||
		req.Aggregate == "workspaceChannels" || req.Aggregate == "agentIdentities" {
		return startPollWatchHandle(ctx, c.Store, req.Aggregate, opts.PollInterval), nil
	}
	sub, err := c.Store.Watch(ctx, req, opts)
	if err != nil {
		return nil, err
	}
	return &WatchSubscriptionHandle{
		Events: sub.Events,
		Errors: sub.Errors,
		Close:  sub.Close,
	}, nil
}

func subscribeWatch(ctx context.Context, client WatchClient, store *platformstate.Store, req platformstate.WatchRequest, opts platformstate.WatchOptions) (*WatchSubscriptionHandle, error) {
	if client != nil {
		return client.Watch(ctx, req, opts)
	}
	if store == nil {
		return nil, errors.New("store is not configured")
	}
	return (&StoreWatchClient{Store: store}).Watch(ctx, req, opts)
}

func startPollWatchHandle(ctx context.Context, store *platformstate.Store, aggregate string, interval time.Duration) *WatchSubscriptionHandle {
	if interval <= 0 {
		interval = platformstate.DefaultWatchPollInterval
	}
	watchCtx, cancel := context.WithCancel(ctx)
	events := make(chan platformstate.WatchEvent, 32)
	errs := make(chan error, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(events)
		defer close(errs)
		prev := map[string]string{}
		primed := false
		tick := func() {
			rows, err := readAggregateSnapshot(watchCtx, store, aggregate)
			if err != nil {
				select {
				case errs <- err:
				default:
				}
				return
			}
			if !primed {
				primed = true
				recs := make([]map[string]any, 0, len(rows))
				for k, row := range rows {
					rawBytes, _ := json.Marshal(row)
					prev[k] = string(rawBytes)
					recs = append(recs, row)
				}
				select {
				case events <- platformstate.WatchEvent{Kind: platformstate.WatchEventSnapshot, Records: recs}:
				case <-watchCtx.Done():
				}
				return
			}
			var changes []platformstate.WatchChange
			next := make(map[string]string, len(rows))
			for k, row := range rows {
				rawBytes, _ := json.Marshal(row)
				raw := string(rawBytes)
				next[k] = raw
				oldRaw, existed := prev[k]
				if !existed {
					changes = append(changes, platformstate.WatchChange{Type: platformstate.WatchChangeAdded, Key: k, Record: row})
				} else if oldRaw != raw {
					changes = append(changes, platformstate.WatchChange{Type: platformstate.WatchChangeModified, Key: k, Record: row})
				}
			}
			for k := range prev {
				if _, still := next[k]; !still {
					changes = append(changes, platformstate.WatchChange{Type: platformstate.WatchChangeRemoved, Key: k, Record: nil})
				}
			}
			prev = next
			if len(changes) > 0 {
				sort.Slice(changes, func(i, j int) bool { return changes[i].Key < changes[j].Key })
				select {
				case events <- platformstate.WatchEvent{Kind: platformstate.WatchEventChanges, Changes: changes}:
				case <-watchCtx.Done():
				}
			}
		}
		tick()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
				tick()
			}
		}
	}()
	return &WatchSubscriptionHandle{
		Events: events,
		Errors: errs,
		Close: func() {
			cancel()
			<-done
		},
	}
}

func readTableRowsAsJSONMaps(ctx context.Context, store *platformstate.Store, table, orderBy string) ([]map[string]any, error) {
	if store == nil || store.Pool() == nil {
		return nil, nil
	}
	schema := store.Schema()
	if schema == "" {
		schema = platformstate.DefaultSchema
	}
	ident := pgx.Identifier{schema, table}.Sanitize()
	sqlQuery := "SELECT to_jsonb(t) FROM " + ident + " t"
	if orderBy != "" {
		sqlQuery += " ORDER BY " + orderBy
	}
	rows, err := store.Pool().Query(ctx, sqlQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func readAggregateSnapshot(ctx context.Context, store *platformstate.Store, aggregate string) (map[string]map[string]any, error) {
	out := map[string]map[string]any{}
	if store == nil {
		return out, nil
	}
	if aggregate == "config" {
		cfg, err := store.Config.GetOrchestrator(ctx)
		if err != nil {
			return nil, err
		}
		if cfg != nil {
			out["orchestrator"] = map[string]any{"kind": "orchestrator", "value": toMapViaJSON(cfg)}
		}
		return out, nil
	}
	if store.Pool() == nil {
		return out, nil
	}
	switch aggregate {
	case "workspaces":
		rows, err := readTableRowsAsJSONMaps(ctx, store, "workspaces", "slug")
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if k := asString(r["slug"]); k != "" {
				out[k] = r
			}
		}
	case "workspaceMembers":
		rows, err := readTableRowsAsJSONMaps(ctx, store, "workspace_members", "workspace_slug, uid")
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[asString(r["workspace_slug"])+"/"+asString(r["uid"])] = r
		}
	case "workspaceProjects":
		rows, err := readTableRowsAsJSONMaps(ctx, store, "workspace_projects", "workspace_slug, project_slug")
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[asString(r["workspace_slug"])+"/"+asString(r["project_slug"])] = r
		}
	case "workspaceProjectMembers":
		rows, err := readTableRowsAsJSONMaps(ctx, store, "workspace_project_members", "workspace_slug, project_slug, uid")
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[asString(r["workspace_slug"])+"/"+asString(r["project_slug"])+"/"+asString(r["uid"])] = r
		}
	case "workspaceChannels":
		rows, err := readTableRowsAsJSONMaps(ctx, store, "workspace_channels", "workspace_slug, project_slug, channel_id")
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			ws := asString(r["workspace_slug"])
			ps := asString(r["project_slug"])
			cid := asString(r["channel_id"])
			if ps == "" {
				out[ws+"/"+cid] = r
			} else {
				out[ws+"/"+ps+"/"+cid] = r
			}
		}
	case "agentIdentities":
		rows, err := readTableRowsAsJSONMaps(ctx, store, "user_agent_identities", "uid")
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if k := asString(r["uid"]); k != "" {
				out[k] = r
			}
		}
	}
	return out, nil
}

type StateChangeItem struct {
	Aggregate string `json:"aggregate"`
	Key       string `json:"key"`
	Cursor    string `json:"cursor"`
	Deleted   bool   `json:"deleted"`
	Value     any    `json:"value"`
}

type StateChangesResponse struct {
	Items            []StateChangeItem `json:"items"`
	NextCursor       *string           `json:"nextCursor"`
	HasMore          bool              `json:"hasMore"`
	SnapshotRequired bool              `json:"snapshotRequired,omitempty"`
}

type parsedStateCursor struct {
	kind    string
	epochID string
	seq     int
	headSeq int
	offset  int
}

func parseStateChangeCursor(raw string) (*parsedStateCursor, bool) {
	if m := changeCursorRe.FindStringSubmatch(raw); len(m) == 3 {
		seq, err := strconv.Atoi(m[2])
		if err != nil || seq < 0 {
			return nil, false
		}
		return &parsedStateCursor{kind: "change", epochID: m[1], seq: seq}, true
	}
	if m := snapshotCursorRe.FindStringSubmatch(raw); len(m) == 4 {
		headSeq, errH := strconv.Atoi(m[2])
		offset, errO := strconv.Atoi(m[3])
		if errH != nil || errO != nil || headSeq < 0 || offset < 0 {
			return nil, false
		}
		return &parsedStateCursor{kind: "snapshot", epochID: m[1], headSeq: headSeq, offset: offset}, true
	}
	return nil, false
}

type stateLogEntry struct {
	item StateChangeItem
	seq  int
}

type aggregateWatcher struct {
	aggregate     string
	records       map[string]map[string]any
	primed        bool
	resyncedAtSeq int
	readyCh       chan struct{}
	sub           *WatchSubscriptionHandle
}

type StateChangeFeed struct {
	store        *platformstate.Store
	watchClient  WatchClient
	log          func(string)
	epochID      string
	maxBuffer    int
	primeTimeout time.Duration
	rootCtx      context.Context
	rootCancel   context.CancelFunc

	mu                sync.Mutex
	headSeq           int
	evictedThroughSeq int
	entries           []stateLogEntry
	watchers          map[string]*aggregateWatcher
}

type StateChangeFeedOptions struct {
	EpochID      string
	MaxBuffer    int
	PrimeTimeout time.Duration
	WatchClient  WatchClient
}

func NewStateChangeFeed(store *platformstate.Store, logFn func(string), opts StateChangeFeedOptions) *StateChangeFeed {
	epochID := opts.EpochID
	if epochID == "" {
		epochID = randomHexBytes(6)
	}
	maxBuf := opts.MaxBuffer
	if maxBuf <= 0 {
		maxBuf = defaultStateChangeMaxBuffer
	}
	primeTimeout := opts.PrimeTimeout
	if primeTimeout <= 0 {
		primeTimeout = defaultStateChangePrimeWait
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &StateChangeFeed{
		store:        store,
		watchClient:  opts.WatchClient,
		log:          logFn,
		epochID:      epochID,
		maxBuffer:    maxBuf,
		primeTimeout: primeTimeout,
		rootCtx:      ctx,
		rootCancel:   cancel,
		watchers:     map[string]*aggregateWatcher{},
	}
}

func (f *StateChangeFeed) Close() {
	f.rootCancel()
	f.mu.Lock()
	list := make([]*aggregateWatcher, 0, len(f.watchers))
	for _, w := range f.watchers {
		list = append(list, w)
	}
	f.watchers = map[string]*aggregateWatcher{}
	f.mu.Unlock()
	for _, w := range list {
		if w.sub != nil {
			w.sub.Close()
		}
	}
}

func (f *StateChangeFeed) formatChangeCursor(seq int) string {
	return fmt.Sprintf("c:%s:%d", f.epochID, seq)
}

func (f *StateChangeFeed) formatSnapshotCursor(headSeq, offset int) string {
	return fmt.Sprintf("s:%s:%d:%d", f.epochID, headSeq, offset)
}

func recordKeyForAggregate(aggregate string, rec map[string]any) string {
	switch aggregate {
	case "builders":
		return asString(rec["uid"])
	case "workspaces":
		return asString(rec["slug"])
	case "workspaceMembers":
		return asString(rec["workspaceSlug"]) + "/" + asString(rec["uid"])
	case "workspaceProjects":
		return asString(rec["workspaceSlug"]) + "/" + asString(rec["projectSlug"])
	case "workspaceProjectMembers":
		return asString(rec["workspaceSlug"]) + "/" + asString(rec["projectSlug"]) + "/" + asString(rec["uid"])
	case "workspaceChannels":
		if scope, ok := rec["scope"].(map[string]any); ok {
			ws := asString(scope["workspaceSlug"])
			ps := asString(scope["projectSlug"])
			cid := asString(rec["channelId"])
			if ps == "" {
				return ws + "/" + cid
			}
			return ws + "/" + ps + "/" + cid
		}
		return asString(rec["channelKey"])
	case "agentIdentities":
		return asString(rec["uid"])
	default:
		return asString(rec["id"])
	}
}

func (f *StateChangeFeed) ensureWatcher(aggregate string) (*aggregateWatcher, error) {
	f.mu.Lock()
	if existing, ok := f.watchers[aggregate]; ok {
		f.mu.Unlock()
		return existing, nil
	}
	w := &aggregateWatcher{
		aggregate: aggregate,
		records:   map[string]map[string]any{},
		readyCh:   make(chan struct{}),
	}
	f.watchers[aggregate] = w
	f.mu.Unlock()

	sub, err := subscribeWatch(f.rootCtx, f.watchClient, f.store, platformstate.WatchRequest{
		Aggregate: aggregate,
		Filter:    map[string]any{},
	}, platformstate.WatchOptions{})
	if err != nil {
		f.mu.Lock()
		delete(f.watchers, aggregate)
		f.mu.Unlock()
		return nil, err
	}
	w.sub = sub
	go f.consumeWatcher(w)
	return w, nil
}

func (f *StateChangeFeed) consumeWatcher(w *aggregateWatcher) {
	markReady := func() {
		if !w.primed {
			w.primed = true
			close(w.readyCh)
		}
	}
	for {
		select {
		case <-f.rootCtx.Done():
			return
		case err, ok := <-w.sub.Errors:
			if !ok {
				return
			}
			if err != nil {
				f.log(fmt.Sprintf("[glm-controller] state-changes watch failed aggregate=%s: %s", w.aggregate, err.Error()))
			}
		case ev, ok := <-w.sub.Events:
			if !ok {
				return
			}
			f.mu.Lock()
			switch ev.Kind {
			case platformstate.WatchEventResync:
				f.headSeq++
				w.resyncedAtSeq = f.headSeq
			case platformstate.WatchEventSnapshot:
				w.records = make(map[string]map[string]any, len(ev.Records))
				for _, rec := range ev.Records {
					k := recordKeyForAggregate(w.aggregate, rec)
					if k != "" {
						w.records[k] = rec
					}
				}
				if w.primed {
					f.headSeq++
					w.resyncedAtSeq = f.headSeq
				} else {
					markReady()
				}
			case platformstate.WatchEventChanges:
				for _, ch := range ev.Changes {
					f.headSeq++
					seq := f.headSeq
					cursor := f.formatChangeCursor(seq)
					if ch.Type == platformstate.WatchChangeRemoved || ch.Record == nil {
						delete(w.records, ch.Key)
						f.entries = append(f.entries, stateLogEntry{
							seq:  seq,
							item: StateChangeItem{Aggregate: w.aggregate, Key: ch.Key, Cursor: cursor, Deleted: true, Value: nil},
						})
					} else {
						w.records[ch.Key] = ch.Record
						f.entries = append(f.entries, stateLogEntry{
							seq:  seq,
							item: StateChangeItem{Aggregate: w.aggregate, Key: ch.Key, Cursor: cursor, Deleted: false, Value: ch.Record},
						})
					}
				}
				if overflow := len(f.entries) - f.maxBuffer; overflow > 0 {
					f.evictedThroughSeq = f.entries[overflow-1].seq
					f.entries = append([]stateLogEntry(nil), f.entries[overflow:]...)
				}
			}
			f.mu.Unlock()
		}
	}
}

func (f *StateChangeFeed) Query(ctx context.Context, aggregates []string, after string, limit int) (StateChangesResponse, error) {
	active := make([]*aggregateWatcher, 0, len(aggregates))
	for _, agg := range aggregates {
		w, err := f.ensureWatcher(agg)
		if err != nil {
			return StateChangesResponse{}, err
		}
		active = append(active, w)
	}

	waitCtx, cancel := context.WithTimeout(ctx, f.primeTimeout)
	defer cancel()
	for _, w := range active {
		select {
		case <-w.readyCh:
		case <-waitCtx.Done():
			return StateChangesResponse{}, fmt.Errorf("state-changes watch prime timed out for %s", w.aggregate)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if after == "" {
		return f.buildSnapshotPageLocked(aggregates, f.headSeq, 0, limit), nil
	}

	parsed, ok := parseStateChangeCursor(after)
	if !ok {
		return StateChangesResponse{}, &HTTPRefusalError{
			Status: http.StatusBadRequest,
			Body:   map[string]any{"error": "invalid_cursor", "message": "invalid after cursor format"},
		}
	}
	if parsed.epochID != f.epochID {
		return StateChangesResponse{Items: []StateChangeItem{}, NextCursor: nil, HasMore: false, SnapshotRequired: true}, nil
	}

	isStale := func(seq int) bool {
		if seq > f.headSeq || seq < f.evictedThroughSeq {
			return true
		}
		for _, w := range active {
			if w.resyncedAtSeq > seq {
				return true
			}
		}
		return false
	}

	if parsed.kind == "snapshot" {
		if isStale(parsed.headSeq) {
			return StateChangesResponse{Items: []StateChangeItem{}, NextCursor: nil, HasMore: false, SnapshotRequired: true}, nil
		}
		return f.buildSnapshotPageLocked(aggregates, parsed.headSeq, parsed.offset, limit), nil
	}

	if isStale(parsed.seq) {
		return StateChangesResponse{Items: []StateChangeItem{}, NextCursor: nil, HasMore: false, SnapshotRequired: true}, nil
	}
	return f.queryChangeLogLocked(aggregates, parsed.seq, limit), nil
}

func (f *StateChangeFeed) buildSnapshotPageLocked(aggregates []string, snapshotHeadSeq, offset, limit int) StateChangesResponse {
	cursor := f.formatChangeCursor(snapshotHeadSeq)
	var all []StateChangeItem
	for _, agg := range aggregates {
		w := f.watchers[agg]
		if w == nil {
			continue
		}
		keys := make([]string, 0, len(w.records))
		for k := range w.records {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			all = append(all, StateChangeItem{
				Aggregate: agg,
				Key:       k,
				Cursor:    cursor,
				Deleted:   false,
				Value:     w.records[k],
			})
		}
	}
	if offset > len(all) {
		offset = len(all)
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	page := append([]StateChangeItem(nil), all[offset:end]...)
	if page == nil {
		page = []StateChangeItem{}
	}
	hasMore := end < len(all)
	var nextStr string
	if hasMore {
		nextStr = f.formatSnapshotCursor(snapshotHeadSeq, end)
	} else {
		nextStr = cursor
	}
	return StateChangesResponse{Items: page, NextCursor: &nextStr, HasMore: hasMore}
}

func (f *StateChangeFeed) queryChangeLogLocked(aggregates []string, afterSeq, limit int) StateChangesResponse {
	aggSet := map[string]bool{}
	for _, a := range aggregates {
		aggSet[a] = true
	}
	matching := make([]StateChangeItem, 0, limit+1)
	for _, entry := range f.entries {
		if entry.seq <= afterSeq || !aggSet[entry.item.Aggregate] {
			continue
		}
		matching = append(matching, entry.item)
		if len(matching) > limit {
			break
		}
	}
	hasMore := len(matching) > limit
	if hasMore {
		matching = matching[:limit]
	}
	var nextStr string
	if hasMore && len(matching) > 0 {
		nextStr = matching[len(matching)-1].Cursor
	} else {
		nextStr = f.formatChangeCursor(f.headSeq)
	}
	return StateChangesResponse{Items: matching, NextCursor: &nextStr, HasMore: hasMore}
}

func handleStateChanges(feed *StateChangeFeed) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if feed == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "state-changes feed unavailable"})
			return
		}
		q := r.URL.Query()
		rawAggs := q["aggregates"]
		seen := map[string]bool{}
		var aggs []string
		for _, part := range rawAggs {
			for _, sub := range strings.Split(part, ",") {
				trimmed := strings.TrimSpace(sub)
				if trimmed == "" {
					continue
				}
				if !supportedStateChangeAggregates[trimmed] {
					writeClientError(w, http.StatusBadRequest, "invalid_aggregates",
						fmt.Sprintf("unsupported aggregate %q; supported: %s", trimmed, strings.Join(stateChangeAggregates, ", ")))
					return
				}
				if !seen[trimmed] {
					seen[trimmed] = true
					aggs = append(aggs, trimmed)
				}
			}
		}
		if len(aggs) == 0 {
			writeClientError(w, http.StatusBadRequest, "invalid_aggregates",
				fmt.Sprintf("aggregates query parameter is required; supported: %s", strings.Join(stateChangeAggregates, ", ")))
			return
		}

		limit := defaultStateChangesLimit
		if q.Has("limit") {
			rawLimit := strings.TrimSpace(q.Get("limit"))
			if rawLimit != "" {
				n, err := strconv.Atoi(rawLimit)
				if err != nil || n < 1 || n > maxStateChangesLimit {
					writeClientError(w, http.StatusBadRequest, "invalid_limit",
						fmt.Sprintf("limit must be an integer between 1 and %d", maxStateChangesLimit))
					return
				}
				limit = n
			}
		}

		after := strings.TrimSpace(q.Get("after"))
		if after != "" {
			if _, ok := parseStateChangeCursor(after); !ok {
				writeClientError(w, http.StatusBadRequest, "invalid_cursor", "invalid after cursor format")
				return
			}
		}

		resp, err := feed.Query(r.Context(), aggs, after, limit)
		if err != nil {
			if RespondAuditOrRefusalError(w, err) {
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": errInternalError, "message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

type FleetEvent struct {
	Kind          string `json:"kind"`
	Collection    string `json:"collection"`
	At            int64  `json:"at"`
	Placement     bool   `json:"placement"`
	PlacementOnly bool   `json:"placementOnly,omitempty"`
	Error         string `json:"error,omitempty"`
}

type fleetWatchSpec struct {
	collection    string
	aggregate     string
	filter        map[string]any
	placementOnly bool
	fingerprint   func(map[string]any) (string, string, bool)
}

type FleetEventHub struct {
	store       *platformstate.Store
	watchClient WatchClient
	log         func(string)
	linger      time.Duration
	now         func() time.Time

	mu          sync.Mutex
	nextSubID   int
	subscribers map[int]chan FleetEvent
	subs        []*WatchSubscriptionHandle
	watchCancel context.CancelFunc
	lingerTimer *time.Timer
	closed      bool
}

func NewFleetEventHub(store *platformstate.Store, watchClient WatchClient, linger time.Duration, logFn func(string), now func() time.Time) *FleetEventHub {
	if linger == 0 {
		linger = defaultFleetEventLinger
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	if now == nil {
		now = time.Now
	}
	return &FleetEventHub{
		store:       store,
		watchClient: watchClient,
		log:         logFn,
		linger:      linger,
		now:         now,
		subscribers: map[int]chan FleetEvent{},
	}
}

func (h *FleetEventHub) Close() {
	h.mu.Lock()
	h.closed = true
	if h.lingerTimer != nil {
		h.lingerTimer.Stop()
		h.lingerTimer = nil
	}
	cancel := h.watchCancel
	h.watchCancel = nil
	subs := h.subs
	h.subs = nil
	for id, ch := range h.subscribers {
		close(ch)
		delete(h.subscribers, id)
	}
	h.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, s := range subs {
		s.Close()
	}
}

func (h *FleetEventHub) emit(ev FleetEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Sends never block. Hold the same lock as unsubscribe and Close.
	for _, ch := range h.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (h *FleetEventHub) Subscribe() (<-chan FleetEvent, func()) {
	h.mu.Lock()
	if h.lingerTimer != nil {
		h.lingerTimer.Stop()
		h.lingerTimer = nil
	}
	h.nextSubID++
	id := h.nextSubID
	ch := make(chan FleetEvent, 64)
	if h.closed {
		close(ch)
		h.mu.Unlock()
		return ch, func() {}
	}
	h.subscribers[id] = ch
	needStart := len(h.subs) == 0 && h.watchCancel == nil
	h.mu.Unlock()

	if needStart {
		h.ensureWatchers()
	}

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			if subCh, exists := h.subscribers[id]; exists {
				delete(h.subscribers, id)
				close(subCh)
			}
			empty := len(h.subscribers) == 0
			linger := h.linger
			if empty && !h.closed && h.lingerTimer == nil {
				if linger < 0 {
					h.mu.Unlock()
					h.teardownWatchers()
					return
				}
				h.lingerTimer = time.AfterFunc(linger, func() {
					h.mu.Lock()
					stillEmpty := len(h.subscribers) == 0
					h.lingerTimer = nil
					h.mu.Unlock()
					if stillEmpty {
						h.teardownWatchers()
					}
				})
			}
			h.mu.Unlock()
		})
	}
}

func (h *FleetEventHub) teardownWatchers() {
	h.mu.Lock()
	if len(h.subscribers) != 0 {
		h.mu.Unlock()
		return
	}
	cancel := h.watchCancel
	h.watchCancel = nil
	subs := h.subs
	h.subs = nil
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, s := range subs {
		s.Close()
	}
}

func jsonFingerprint(parts ...any) string {
	b, _ := json.Marshal(parts)
	return string(b)
}

func (h *FleetEventHub) ensureWatchers() {
	h.mu.Lock()
	if h.watchCancel != nil || h.closed || len(h.subscribers) == 0 {
		h.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.watchCancel = cancel
	h.mu.Unlock()

	// Store.Watch delivers raw SQL columns. Nested JSONB values and the
	// config poll adapter retain their wire keys.
	specs := []fleetWatchSpec{
		{
			collection: "users",
			aggregate:  "builders",
			filter:     map[string]any{},
			fingerprint: func(rec map[string]any) (string, string, bool) {
				uid := asString(rec["uid"])
				if uid == "" {
					return "", "", false
				}
				lease, _ := rec["activation_lease"].(map[string]any)
				reset, _ := rec["runtime_reset"].(map[string]any)
				return uid, jsonFingerprint(
					rec["slug"], rec["admitted"], rec["lifecycle_status"], rec["lifecycle_deletion_id"],
					rec["lifecycle_suspended_at"], rec["lifecycle_erase_after"], rec["provisioning_status"],
					rec["openclaw_status"], rec["managed_by"], rec["gateway_id"], reset["status"],
					rec["home_storage"], rec["home_disk"],
					lease["leaseId"], lease["generation"], lease["status"], lease["targetGatewayId"],
					lease["sourceGatewayId"], lease["sourceAssignmentEpoch"], lease["returnRequestedAt"], lease["operatorTerminateRequestedAt"],
				), false
			},
		},
		{
			collection: "gateways",
			aggregate:  "gateways",
			filter:     map[string]any{},
			fingerprint: func(rec map[string]any) (string, string, bool) {
				id := asString(rec["gateway_id"])
				if id == "" {
					return "", "", false
				}
				return id, jsonFingerprint(
					rec["desired_status"], rec["desired_release"], rec["live_release"],
					rec["allocation_lease_id"], rec["allocation_generation"], rec["latest_release"],
				), false
			},
		},
		{
			collection: "config",
			aggregate:  "config",
			filter:     map[string]any{},
			fingerprint: func(rec map[string]any) (string, string, bool) {
				if asString(rec["kind"]) != "orchestrator" {
					return "", "", false
				}
				val, _ := rec["value"].(map[string]any)
				return "orchestrator", jsonFingerprint(
					val["placementAutomationOwner"], val["placementAutomationYieldedAt"],
					val["disposableGatewayIdleMs"], val["sharedGatewayAutoscaling"],
					val["sizingProfiles"], val["defaultGatewayId"],
				), false
			},
		},
		{
			collection:    "assignments",
			aggregate:     "assignments",
			filter:        map[string]any{},
			placementOnly: true,
			fingerprint: func(rec map[string]any) (string, string, bool) {
				gid := asString(rec["gateway_id"])
				uid := asString(rec["uid"])
				if gid == "" || uid == "" {
					return "", "", false
				}
				return gid + "/" + uid, jsonFingerprint(rec["state"], rec["epoch"], rec["updated_by_operation_id"]), false
			},
		},
		{
			collection: glmGatewaysCollectionName,
			aggregate:  "fleetRegistry",
			filter:     map[string]any{},
			fingerprint: func(rec map[string]any) (string, string, bool) {
				id := asString(rec["gateway_id"])
				if id == "" {
					return "", "", false
				}
				hb, _ := rec["heartbeat"].(map[string]any)
				mounted, _ := hb["mountedCustomers"].([]any)
				mountedStrs := make([]string, 0, len(mounted))
				for _, m := range mounted {
					if s, ok := m.(string); ok {
						mountedStrs = append(mountedStrs, s)
					}
				}
				sort.Strings(mountedStrs)
				vm, _ := rec["vm"].(map[string]any)
				kube, _ := rec["kubernetes"].(map[string]any)
				builder, _ := hb["configuredBuilder"].(map[string]any)
				lastHb, ok := parseJSONNumberInt64(hb["lastHeartbeatAt"])
				reachable := ok && lastHb+gatewayUnreachableAfterMs+1 > h.now().UnixMilli()
				return id, jsonFingerprint(
					rec["release"], rec["lifecycle"], vm["status"], vm["instanceId"], kube["status"],
					hb["status"], hb["version"], builder["state"], builder["generation"], mountedStrs, reachable,
				), false
			},
		},
		{
			collection: glmOperationsCollectionName,
			aggregate:  "operations",
			filter:     map[string]any{"statuses": []string{"pending", "running"}, "includeMigrationRecovery": true},
			fingerprint: func(rec map[string]any) (string, string, bool) {
				id := asString(rec["id"])
				kind := asString(rec["kind"])
				if id == "" {
					return "", "", false
				}
				if kind == "migrate-user" {
					input, _ := rec["input"].(map[string]any)
					src := asString(input["source"])
					if src == leaseSource || src == placementSource {
						receipts, _ := rec["native_return_source_recovery_receipts"].([]any)
						return id, jsonFingerprint(
							rec["status"], rec["retry_requested_at"], rec["source_recovery_requested_at"],
							rec["scheduler_handoff_released"], len(receipts),
						), false
					}
					return "", "", false
				}
				if kind == "prewarm-gateway" && (rec["status"] == "running" || rec["status"] == "pending") {
					output, _ := rec["output"].(map[string]any)
					switch output["prewarmState"] {
					case "handoff":
						return id, "handoff", false
					case "booting", "repairing", "repair-parking":
						return id, "blocking", true
					}
				}
				return "", "", false
			},
		},
	}

	var started []*WatchSubscriptionHandle
	for _, spec := range specs {
		sub, err := subscribeWatch(ctx, h.watchClient, h.store, platformstate.WatchRequest{
			Aggregate: spec.aggregate,
			Filter:    spec.filter,
		}, platformstate.WatchOptions{})
		if err != nil {
			h.log(fmt.Sprintf("[glm-controller] fleet event watch failed collection=%s: %s", spec.collection, err.Error()))
			h.emit(FleetEvent{Kind: "error", Collection: spec.collection, Error: err.Error()})
			continue
		}
		started = append(started, sub)
		go h.runFleetWatch(ctx, spec, sub)
	}

	h.mu.Lock()
	if h.closed || h.watchCancel == nil || ctx.Err() != nil {
		h.mu.Unlock()
		for _, s := range started {
			s.Close()
		}
		return
	}
	h.subs = started
	h.mu.Unlock()
}

func (h *FleetEventHub) runFleetWatch(ctx context.Context, spec fleetWatchSpec, sub *WatchSubscriptionHandle) {
	primed := false
	fingerprints := map[string]string{}
	updateFP := func(key string, rec map[string]any) bool {
		if rec == nil {
			_, existed := fingerprints[key]
			delete(fingerprints, key)
			return existed
		}
		k, fp, quietOnEntry := spec.fingerprint(rec)
		if k == "" {
			_, existed := fingerprints[key]
			delete(fingerprints, key)
			return existed
		}
		prior, existed := fingerprints[k]
		if existed && prior == fp {
			return false
		}
		fingerprints[k] = fp
		return existed || !quietOnEntry
	}

	for {
		select {
		case <-ctx.Done():
			return
		case err, ok := <-sub.Errors:
			if !ok {
				return
			}
			if err != nil {
				h.log(fmt.Sprintf("[glm-controller] fleet event watch failed collection=%s: %s", spec.collection, err.Error()))
				h.emit(FleetEvent{Kind: "error", Collection: spec.collection, Error: err.Error()})
			}
		case ev, ok := <-sub.Events:
			if !ok {
				return
			}
			nowMs := h.now().UnixMilli()
			switch ev.Kind {
			case platformstate.WatchEventResync:
				continue
			case platformstate.WatchEventSnapshot:
				fingerprints = map[string]string{}
				for _, rec := range ev.Records {
					k, fp, _ := spec.fingerprint(rec)
					if k != "" {
						fingerprints[k] = fp
					}
				}
				h.emit(FleetEvent{Kind: "placement-reset", Collection: spec.collection, At: nowMs})
				if !primed {
					primed = true
					continue
				}
				h.emit(FleetEvent{Kind: "changed", Collection: spec.collection, At: nowMs, Placement: false, PlacementOnly: spec.placementOnly})
			case platformstate.WatchEventChanges:
				placement := false
				for _, ch := range ev.Changes {
					if updateFP(ch.Key, ch.Record) {
						placement = true
					}
				}
				if !primed {
					primed = true
					continue
				}
				h.emit(FleetEvent{Kind: "changed", Collection: spec.collection, At: nowMs, Placement: placement, PlacementOnly: spec.placementOnly})
			}
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, event string, data map[string]any) {
	payload, _ := json.Marshal(data)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, string(payload))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func handleFleetEvents(hub *FleetEventHub, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if hub == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "fleet-events hub unavailable"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		closeAfterFirst := r.URL.Query().Get("once") == "1"
		placementOnly := r.URL.Query().Get("placement") == "1"

		readyData := map[string]any{"at": now().UnixMilli()}
		if placementOnly {
			readyData["placementChanges"] = true
		}
		writeSSEEvent(w, "ready", readyData)

		events, unsub := hub.Subscribe()
		defer unsub()

		keepalive := time.NewTicker(30 * time.Second)
		defer keepalive.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-keepalive.C:
				_, _ = w.Write([]byte(": keepalive\n\n"))
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			case ev, ok := <-events:
				if !ok {
					return
				}
				switch ev.Kind {
				case "placement-reset":
					if placementOnly {
						writeSSEEvent(w, "placement-reset", map[string]any{"collection": ev.Collection, "at": ev.At})
					}
				case "changed":
					if placementOnly && !ev.Placement {
						continue
					}
					if !placementOnly && ev.PlacementOnly {
						continue
					}
					evName := "changed"
					if placementOnly {
						evName = "placement-changed"
					}
					writeSSEEvent(w, evName, map[string]any{"collection": ev.Collection, "at": ev.At})
					if closeAfterFirst {
						return
					}
				case "error":
					if placementOnly {
						writeSSEEvent(w, "error", map[string]any{"collection": ev.Collection})
					} else {
						writeSSEEvent(w, "error", map[string]any{"collection": ev.Collection, "error": ev.Error})
					}
				}
			}
		}
	}
}
