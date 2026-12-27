package platformstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	DefaultChangeChannel     = "platform_state"
	DefaultWatchPollInterval = 2 * time.Second
	DefaultWatchInitialRetry = 250 * time.Millisecond
	DefaultWatchMaxRetry     = 30 * time.Second
)

var (
	xid8TextRe    = regexp.MustCompile(`^\d{1,20}$`)
	channelNameRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

type WatchEventKind string

const (
	WatchEventSnapshot WatchEventKind = "snapshot"
	WatchEventChanges  WatchEventKind = "changes"
	WatchEventResync   WatchEventKind = "resync"
)

type WatchChangeType string

const (
	WatchChangeAdded    WatchChangeType = "added"
	WatchChangeModified WatchChangeType = "modified"
	WatchChangeRemoved  WatchChangeType = "removed"
)

type WatchChange struct {
	Type   WatchChangeType
	Key    string
	Record map[string]any
}

type WatchEvent struct {
	Kind    WatchEventKind
	Records []map[string]any
	Changes []WatchChange
	Cursor  string
	Reason  string
}

type WatchRequest struct {
	Aggregate  string
	Filter     map[string]any
	ResumeFrom string
}

type WatchSource struct {
	Aggregate  string
	Operation  string
	SelectAll  func(params *SQLParams) string
	SelectKeys func(keys []string, params *SQLParams) string
	KeyOf      func(row map[string]any) string
	MayMatch   func(filterKeys map[string][]any) bool
}

type WatchOptions struct {
	Channel      string
	PollInterval time.Duration
	InitialRetry time.Duration
	MaxRetry     time.Duration
}

type WatchSubscription struct {
	Events <-chan WatchEvent
	Errors <-chan error
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *WatchSubscription) Close() {
	s.cancel()
	<-s.done
}

func buildWatchSource(req WatchRequest) (WatchSource, error) {
	f := req.Filter
	switch req.Aggregate {
	case "operations":
		statuses, _ := f["statuses"].([]string)
		includeRecovery, _ := f["includeMigrationRecovery"].(bool)
		watched := append([]string(nil), statuses...)
		if includeRecovery {
			watched = append(watched, "failed", "rolled-back")
		}
		matching := func(p *SQLParams) string {
			active := "status = ANY(" + p.Add(statuses, "text[]") + ")"
			if !includeRecovery {
				return active
			}
			return fmt.Sprintf("(%s OR (kind = 'migrate-user' AND status = ANY(%s) AND (retry_requested_at IS NOT NULL OR source_recovery_requested_at IS NOT NULL OR scheduler_handoff IS NOT NULL)))", active, p.Add([]string{"failed", "rolled-back"}, "text[]"))
		}
		return WatchSource{
			Aggregate: "operations",
			Operation: "watch operations",
			SelectAll: func(p *SQLParams) string {
				return "SELECT * FROM $schema.operations WHERE " + matching(p) + " ORDER BY id"
			},
			SelectKeys: func(keys []string, p *SQLParams) string {
				return "SELECT * FROM $schema.operations WHERE " + matching(p) + " AND id = ANY(" + p.Add(keys, "text[]") + ")"
			},
			KeyOf: func(row map[string]any) string { s, _ := rowString(row, "id"); return s },
			MayMatch: func(fk map[string][]any) bool {
				vals, ok := fk["status"]
				if !ok {
					return true
				}
				for _, v := range vals {
					if vs, ok := v.(string); ok {
						for _, w := range watched {
							if w == vs {
								return true
							}
						}
					}
				}
				return false
			},
		}, nil
	case "gateways":
		gwID, _ := f["gatewayId"].(string)
		cond := func(p *SQLParams) string {
			if gwID == "" {
				return ""
			}
			return " AND gateway_id = " + p.Add(gwID, "text")
		}
		return WatchSource{
			Aggregate: "gateways",
			Operation: "watch gateways",
			SelectAll: func(p *SQLParams) string {
				return "SELECT * FROM $schema.gateways WHERE true" + cond(p) + " ORDER BY gateway_id"
			},
			SelectKeys: func(keys []string, p *SQLParams) string {
				return "SELECT * FROM $schema.gateways WHERE gateway_id = ANY(" + p.Add(keys, "text[]") + ")" + cond(p)
			},
			KeyOf:    func(row map[string]any) string { s, _ := rowString(row, "gateway_id"); return s },
			MayMatch: func(fk map[string][]any) bool { return filterKeyIncludes(fk["gateway_id"], gwID) },
		}, nil
	case "assignments":
		gwID, _ := f["gatewayId"].(string)
		cond := func(p *SQLParams) string {
			if gwID == "" {
				return ""
			}
			return " AND a.gateway_id = " + p.Add(gwID, "text")
		}
		return WatchSource{
			Aggregate: "assignments",
			Operation: "watch assignments",
			SelectAll: func(p *SQLParams) string {
				return "SELECT a.* FROM $schema.gateway_assignments a WHERE true" + cond(p) + " ORDER BY a.gateway_id, a.uid"
			},
			SelectKeys: func(keys []string, p *SQLParams) string {
				gwIDs := make([]string, 0, len(keys))
				uids := make([]string, 0, len(keys))
				for _, key := range keys {
					g, u, ok := strings.Cut(key, "/")
					if !ok {
						continue
					}
					gwIDs = append(gwIDs, g)
					uids = append(uids, u)
				}
				return "SELECT a.* FROM $schema.gateway_assignments a JOIN unnest(" + p.Add(gwIDs, "text[]") + ", " + p.Add(uids, "text[]") + ") AS k(gateway_id, uid) USING (gateway_id, uid) WHERE true" + cond(p)
			},
			KeyOf: func(row map[string]any) string {
				g, _ := rowString(row, "gateway_id")
				u, _ := rowString(row, "uid")
				return g + "/" + u
			},
			MayMatch: func(fk map[string][]any) bool { return filterKeyIncludes(fk["gateway_id"], gwID) },
		}, nil
	case "fleetRegistry":
		gwID, _ := f["gatewayId"].(string)
		cond := func(p *SQLParams) string {
			if gwID == "" {
				return ""
			}
			return " AND gateway_id = " + p.Add(gwID, "text")
		}
		return WatchSource{
			Aggregate: "fleetRegistry",
			Operation: "watch fleetRegistry",
			SelectAll: func(p *SQLParams) string {
				return "SELECT * FROM $schema.fleet_registry WHERE true" + cond(p) + " ORDER BY gateway_id"
			},
			SelectKeys: func(keys []string, p *SQLParams) string {
				return "SELECT * FROM $schema.fleet_registry WHERE gateway_id = ANY(" + p.Add(keys, "text[]") + ")" + cond(p)
			},
			KeyOf:    func(row map[string]any) string { s, _ := rowString(row, "gateway_id"); return s },
			MayMatch: func(fk map[string][]any) bool { return filterKeyIncludes(fk["gateway_id"], gwID) },
		}, nil
	case "sleepState":
		gwID, _ := f["gatewayId"].(string)
		sleepState, _ := f["sleepState"].(string)
		conds := func(p *SQLParams) string {
			var parts []string
			if gwID != "" {
				parts = append(parts, "gateway_id = "+p.Add(gwID, "text"))
			}
			if sleepState != "" {
				parts = append(parts, "sleep_state = "+p.Add(sleepState, "text"))
			}
			if len(parts) == 0 {
				return ""
			}
			return " AND " + strings.Join(parts, " AND ")
		}
		return WatchSource{
			Aggregate: "sleepState",
			Operation: "watch sleepState",
			SelectAll: func(p *SQLParams) string {
				return "SELECT * FROM $schema.gateway_sleep_state WHERE true" + conds(p) + " ORDER BY gateway_id"
			},
			SelectKeys: func(keys []string, p *SQLParams) string {
				return "SELECT * FROM $schema.gateway_sleep_state WHERE gateway_id = ANY(" + p.Add(keys, "text[]") + ")" + conds(p)
			},
			KeyOf: func(row map[string]any) string { s, _ := rowString(row, "gateway_id"); return s },
			MayMatch: func(fk map[string][]any) bool {
				return filterKeyIncludes(fk["gateway_id"], gwID) && filterKeyIncludes(fk["sleep_state"], sleepState)
			},
		}, nil
	case "builders":
		uid, _ := f["uid"].(string)
		gwID, _ := f["gatewayId"].(string)
		conds := func(p *SQLParams) string {
			var parts []string
			if uid != "" {
				parts = append(parts, "b.uid = "+p.Add(uid, "text"))
			}
			if gwID != "" {
				parts = append(parts, "b.gateway_id = "+p.Add(gwID, "text"))
			}
			if len(parts) == 0 {
				return "true"
			}
			return strings.Join(parts, " AND ")
		}
		return WatchSource{
			Aggregate: "builders",
			Operation: "watch users",
			SelectAll: func(p *SQLParams) string { return selectUsersSQL + " WHERE " + conds(p) + " ORDER BY b.uid" },
			SelectKeys: func(keys []string, p *SQLParams) string {
				return selectUsersSQL + " WHERE " + conds(p) + " AND b.uid = ANY(" + p.Add(keys, "text[]") + ")"
			},
			KeyOf: func(row map[string]any) string { s, _ := rowString(row, "uid"); return s },
			MayMatch: func(fk map[string][]any) bool {
				return filterKeyIncludes(fk["uid"], uid) && filterKeyIncludes(fk["gateway_id"], gwID)
			},
		}, nil
	case "migrationTasks":
		statuses, _ := f["statuses"].([]string)
		cond := func(p *SQLParams) string {
			if len(statuses) == 0 {
				return ""
			}
			return " AND status = ANY(" + p.Add(statuses, "text[]") + ")"
		}
		return WatchSource{
			Aggregate: "migrationTasks",
			Operation: "watch migrationTasks",
			SelectAll: func(p *SQLParams) string {
				return "SELECT * FROM $schema.migration_transfer_tasks WHERE true" + cond(p) + " ORDER BY id"
			},
			SelectKeys: func(keys []string, p *SQLParams) string {
				return "SELECT * FROM $schema.migration_transfer_tasks WHERE id = ANY(" + p.Add(keys, "text[]") + ")" + cond(p)
			},
			KeyOf: func(row map[string]any) string { s, _ := rowString(row, "id"); return s },
			MayMatch: func(fk map[string][]any) bool {
				if len(statuses) == 0 || fk["status"] == nil {
					return true
				}
				for _, v := range fk["status"] {
					if vs, ok := v.(string); ok {
						for _, s := range statuses {
							if s == vs {
								return true
							}
						}
					}
				}
				return false
			},
		}, nil
	case "workspaceMembers", "workspaceProjects", "workspaceChannels", "workspaceProjectMembers":
		return workspaceWatchSource(req.Aggregate), nil
	default:
		return WatchSource{}, fmt.Errorf("unsupported watch aggregate %q", req.Aggregate)
	}
}

var workspaceWatchTables = map[string][2]string{
	"workspaceMembers":        {"workspace_members", "workspace_slug || '/' || uid"},
	"workspaceProjects":       {"workspace_projects", "workspace_slug || '/' || project_slug"},
	"workspaceChannels":       {"workspace_channels", "channel_key"},
	"workspaceProjectMembers": {"workspace_project_members", "workspace_slug || '/' || project_slug || '/' || uid"},
}

func workspaceWatchSource(aggregate string) WatchSource {
	table, key := workspaceWatchTables[aggregate][0], workspaceWatchTables[aggregate][1]
	selectRows := "SELECT " + key + " AS record_key, revision::text AS revision FROM $schema." + table
	return WatchSource{
		Aggregate: aggregate,
		Operation: "watch " + aggregate,
		SelectAll: func(*SQLParams) string { return selectRows + " ORDER BY 1" },
		SelectKeys: func(keys []string, p *SQLParams) string {
			return selectRows + " WHERE " + key + " = ANY(" + p.Add(keys, "text[]") + ")"
		},
		KeyOf:    func(row map[string]any) string { s, _ := rowString(row, "record_key"); return s },
		MayMatch: func(map[string][]any) bool { return true },
	}
}

func filterKeyIncludes(vals []any, wanted string) bool {
	if wanted == "" || vals == nil {
		return true
	}
	for _, v := range vals {
		if s, ok := v.(string); ok && s == wanted {
			return true
		}
	}
	return false
}

func Watch(ctx context.Context, pool *pgxpool.Pool, schema string, req WatchRequest, opts WatchOptions) (*WatchSubscription, error) {
	if schema == "" {
		schema = DefaultSchema
	}
	schemaIdent := pgx.Identifier{schema}.Sanitize()
	source, err := buildWatchSource(req)
	if err != nil {
		return nil, err
	}
	channel := opts.Channel
	if channel == "" {
		channel = DefaultChangeChannel
	}
	if !channelNameRe.MatchString(channel) {
		return nil, fmt.Errorf("invalid PostgreSQL LISTEN channel %q", channel)
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultWatchPollInterval
	}
	initialRetry := opts.InitialRetry
	if initialRetry <= 0 {
		initialRetry = DefaultWatchInitialRetry
	}
	maxRetry := opts.MaxRetry
	if maxRetry <= 0 {
		maxRetry = DefaultWatchMaxRetry
	}

	watchCtx, cancel := context.WithCancel(ctx)
	events := make(chan WatchEvent, 32)
	errCh := make(chan error, 8)
	done := make(chan struct{})
	wakeCh := make(chan struct{}, 1)

	release := subscribeNotifications(pool, channel, source.Aggregate, wakeCh, initialRetry, maxRetry)

	go func() {
		defer close(done)
		defer close(events)
		defer close(errCh)
		defer cancel()
		defer release()

		w := &postgresWatcher{
			pool:        pool,
			schemaIdent: schemaIdent,
			source:      source,
			resumeFrom:  req.ResumeFrom,
			known:       make(map[string]string),
			retryDelay:  initialRetry,
			pollInt:     pollInterval,
			initRetry:   initialRetry,
			maxRetry:    maxRetry,
			events:      events,
			errCh:       errCh,
		}
		for watchCtx.Err() == nil {
			delay := w.step(watchCtx)
			if watchCtx.Err() != nil {
				break
			}
			if delay <= 0 {
				continue
			}
			timer := time.NewTimer(delay)
			select {
			case <-watchCtx.Done():
				timer.Stop()
			case <-wakeCh:
				timer.Stop()
			case <-timer.C:
			}
		}
	}()

	return &WatchSubscription{
		Events: events,
		Errors: errCh,
		cancel: cancel,
		done:   done,
	}, nil
}

type postgresWatcher struct {
	pool        *pgxpool.Pool
	schemaIdent string
	source      WatchSource
	cursor      string
	resumeFrom  string
	delivered   bool
	pendingSync string
	known       map[string]string
	retryDelay  time.Duration
	pollInt     time.Duration
	initRetry   time.Duration
	maxRetry    time.Duration
	events      chan<- WatchEvent
	errCh       chan<- error
}

func (w *postgresWatcher) emitEvent(ctx context.Context, ev WatchEvent) bool {
	select {
	case w.events <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

func (w *postgresWatcher) emitError(err error) {
	select {
	case w.errCh <- err:
	default:
	}
}

func (w *postgresWatcher) step(ctx context.Context) time.Duration {
	var err error
	if w.cursor == "" {
		err = w.snapshot(ctx)
	} else {
		err = w.poll(ctx)
	}
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		w.emitError(&BackendFailureError{Backend: "postgresql", Operation: w.source.Operation, Cause: err})
		if w.delivered {
			w.pendingSync = "backend-restart"
			w.cursor = ""
		}
		d := w.retryDelay
		w.retryDelay = min(w.retryDelay*2, w.maxRetry)
		return d
	}
	w.retryDelay = w.initRetry
	if w.cursor == "" {
		return 0
	}
	return w.pollInt
}

func (w *postgresWatcher) snapshot(ctx context.Context) error {
	var horizon string
	var resync string
	var rows []map[string]any

	err := WithReadSnapshot(ctx, w.pool, w.schemaIdent, func(query func(string, ...any) (pgx.Rows, error)) error {
		hRowsRaw, err := query("SELECT pg_snapshot_xmin(pg_current_snapshot())::text AS horizon")
		if err != nil {
			return err
		}
		hRows, err := scanRows(hRowsRaw)
		if err != nil {
			return err
		}
		horizon, _ = rowString(hRows[0], "horizon")

		if w.resumeFrom != "" {
			if !xid8TextRe.MatchString(w.resumeFrom) {
				resync = "cursor-expired"
			} else if _, err := strconv.ParseUint(w.resumeFrom, 10, 64); err != nil {
				resync = "cursor-expired"
			} else {
				cRowsRaw, err := query(
					`SELECT s.horizon < $1::xid8 AS ahead,
					        COALESCE((SELECT purged_through >= $1::xid8 FROM $schema.change_log_retention), false) AS expired
					   FROM (SELECT pg_snapshot_xmin(pg_current_snapshot()) AS horizon) s`,
					w.resumeFrom,
				)
				if err != nil {
					return err
				}
				cRows, err := scanRows(cRowsRaw)
				if err != nil {
					return err
				}
				if expired, _ := rowBool(cRows[0], "expired"); expired {
					resync = "cursor-expired"
				} else if ahead, _ := rowBool(cRows[0], "ahead"); ahead {
					resync = "backend-restart"
				}
			}
		}

		params := &SQLParams{}
		dRowsRaw, err := query(w.source.SelectAll(params), params.Values...)
		if err != nil {
			return err
		}
		rows, err = scanRows(dRowsRaw)
		return err
	})
	if err != nil {
		return err
	}

	w.resumeFrom = ""
	if w.pendingSync != "" {
		resync = w.pendingSync
		w.pendingSync = ""
	}
	if resync != "" {
		if !w.emitEvent(ctx, WatchEvent{Kind: WatchEventResync, Reason: resync}) {
			return nil
		}
	}

	known := make(map[string]string, len(rows))
	for _, row := range rows {
		key := w.source.KeyOf(row)
		b, _ := json.Marshal(row)
		known[key] = string(b)
	}
	w.known = known
	w.cursor = horizon
	w.delivered = true
	w.emitEvent(ctx, WatchEvent{Kind: WatchEventSnapshot, Records: rows, Cursor: horizon})
	return nil
}

func (w *postgresWatcher) poll(ctx context.Context) error {
	cursor := w.cursor
	var resync string
	var horizon string
	var keys []string
	var rows []map[string]any

	err := WithReadSnapshot(ctx, w.pool, w.schemaIdent, func(query func(string, ...any) (pgx.Rows, error)) error {
		hRowsRaw, err := query(
			`SELECT s.horizon::text AS horizon,
			        s.horizon < $1::xid8 AS regressed,
			        COALESCE((SELECT purged_through >= $1::xid8 FROM $schema.change_log_retention), false) AS expired
			   FROM (SELECT pg_snapshot_xmin(pg_current_snapshot()) AS horizon) s`,
			cursor,
		)
		if err != nil {
			return err
		}
		hRows, err := scanRows(hRowsRaw)
		if err != nil {
			return err
		}
		if expired, _ := rowBool(hRows[0], "expired"); expired {
			resync = "cursor-expired"
			return nil
		}
		if regressed, _ := rowBool(hRows[0], "regressed"); regressed {
			resync = "backend-restart"
			return nil
		}
		horizon, _ = rowString(hRows[0], "horizon")
		if horizon == cursor {
			return nil
		}
		eRowsRaw, err := query(
			`SELECT record_key, filter_keys FROM $schema.change_log
			 WHERE aggregate = $1::text AND txid >= $2::xid8 AND txid < $3::xid8
			 ORDER BY txid, seq`,
			w.source.Aggregate, cursor, horizon,
		)
		if err != nil {
			return err
		}
		eRows, err := scanRows(eRowsRaw)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, entry := range eRows {
			k, _ := rowString(entry, "record_key")
			if seen[k] {
				continue
			}
			fkMap := map[string][]any{}
			if rawFK, ok := entry["filter_keys"].(map[string]any); ok {
				for fkName, fkVal := range rawFK {
					if arr, ok := fkVal.([]any); ok {
						fkMap[fkName] = arr
					}
				}
			}
			if _, isKnown := w.known[k]; !isKnown && !w.source.MayMatch(fkMap) {
				continue
			}
			seen[k] = true
			keys = append(keys, k)
		}
		if len(keys) == 0 {
			return nil
		}
		params := &SQLParams{}
		dRowsRaw, err := query(w.source.SelectKeys(keys, params), params.Values...)
		if err != nil {
			return err
		}
		rows, err = scanRows(dRowsRaw)
		return err
	})
	if err != nil {
		return err
	}
	if resync != "" {
		w.pendingSync = resync
		w.cursor = ""
		return nil
	}

	current := make(map[string]map[string]any, len(rows))
	for _, row := range rows {
		current[w.source.KeyOf(row)] = row
	}
	var changes []WatchChange
	for _, k := range keys {
		if rec, exists := current[k]; exists {
			b, _ := json.Marshal(rec)
			state := string(b)
			prevState, wasKnown := w.known[k]
			if wasKnown && prevState == state {
				continue
			}
			ct := WatchChangeAdded
			if wasKnown {
				ct = WatchChangeModified
			}
			changes = append(changes, WatchChange{Type: ct, Key: k, Record: rec})
			w.known[k] = state
		} else if _, wasKnown := w.known[k]; wasKnown {
			delete(w.known, k)
			changes = append(changes, WatchChange{Type: WatchChangeRemoved, Key: k, Record: nil})
		}
	}
	w.cursor = horizon
	if len(changes) > 0 {
		w.emitEvent(ctx, WatchEvent{Kind: WatchEventChanges, Changes: changes, Cursor: horizon})
	}
	return nil
}

var _ = errors.Is
