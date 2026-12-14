package adminapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"
)

const (
	logPageSize    = 1000
	historyEntries = 1000
	historyPages   = 20
	followOverlap  = 10 * time.Second
	followPoll     = 5 * time.Second
)

type logStream struct {
	source  LogEntriesSource
	query   logsQuery
	now     func() time.Time
	out     http.ResponseWriter
	started bool
}

func handleAdminLogs(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q, err := parseLogsQuery(r.URL.RawQuery)
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		// The TS admin logs route only accepts a verified operator or
		// interactive admin. An internal service key must not grant log access.
		if actor, ok := ActorFromRequest(r); !ok || !actor.verifiedBearer || !actor.IsAdmin {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Admin access required"})
			return
		}
		if deps.LogsSource == nil || !logName.MatchString(deps.Namespace) {
			writeJSON(w, 503, map[string]any{"error": "logs are not configured for this environment"})
			return
		}
		ns := deps.Namespace
		q.scope = fmt.Sprintf(`((resource.type="k8s_container" AND resource.labels.namespace_name=%q) OR (resource.type="gce_instance" AND jsonPayload.container.metadata."ai.octogee.namespace"=%q))`, ns, ns) + q.scope
		stream := logStream{source: deps.LogsSource, query: q, now: deps.Now, out: w}
		ctx := r.Context()
		if q.follow {
			err = stream.follow(ctx)
		} else {
			err = stream.history(ctx)
		}
		if err == nil || ctx.Err() != nil {
			return
		}
		if !stream.started {
			writeJSON(w, 500, map[string]any{"error": errInternalError})
			return
		}
		if deps.Log != nil {
			deps.Log("fleet log stream failed")
		}
		// Once NDJSON has started, a clean EOF would look like success to the CLI.
		panic(http.ErrAbortHandler)
	}
}

func (s *logStream) start() {
	if s.started {
		return
	}
	s.started = true
	s.out.Header().Set("Content-Type", "application/x-ndjson")
	s.out.Header().Set("Cache-Control", "no-store")
	s.out.WriteHeader(200)
}

func (s *logStream) history(ctx context.Context) error {
	from := s.now().Add(-s.query.since).UTC().Format(logTimeFormat)
	filter := s.query.scope + fmt.Sprintf(` AND timestamp>="%s"`, from)
	var entries []fleetLogEntry
	var page string
	for i := 0; i < historyPages; i++ {
		rows, next, err := s.source.List(ctx, filter, "timestamp desc", logPageSize, page)
		if err != nil {
			return err
		}
		for _, row := range rows {
			e, err := normalizeFleetLog(logObject(row))
			if err != nil {
				return err
			}
			if s.query.matches(e) {
				entries = append(entries, e)
			}
			if len(entries) == historyEntries {
				break
			}
		}
		page = next
		if page == "" || len(entries) == historyEntries {
			break
		}
	}
	slices.Reverse(entries)
	if page != "" || len(entries) == historyEntries {
		entries = append(entries, fleetLogEntry{Timestamp: s.now().UTC().Format(logTimeFormat), Severity: "WARNING", Service: "fleet", Instance: "admin-api", Message: "Older entries in this window were not read. Shorten since or add a filter.", Details: map[string]any{"truncated": true}})
	}
	// Hold headers until all required history pages succeed.
	s.start()
	enc := json.NewEncoder(s.out)
	for _, entry := range entries {
		if err := enc.Encode(entry); err != nil {
			return err
		}
	}
	return nil
}

func logKey(row map[string]any) [32]byte {
	if id := asString(row["insertId"]); id != "" {
		return sha256.Sum256([]byte(id))
	}
	payload := row["textPayload"]
	if payload == nil {
		payload = row["jsonPayload"]
	}
	raw, _ := json.Marshal([]any{row["logName"], row["timestamp"], payload})
	return sha256.Sum256(raw)
}

// Poll by receive time to include late entries. Advance only after observing a
// timestamp and keep the same filter across every page in the current poll.
func (s *logStream) follow(ctx context.Context) error {
	cursor := s.now()
	seen := map[[32]byte]time.Time{}
	enc := json.NewEncoder(s.out)
	for ctx.Err() == nil {
		from := cursor.Add(-followOverlap).UTC().Format(logTimeFormat)
		filter := s.query.scope + fmt.Sprintf(` AND receiveTimestamp>="%s"`, from)
		var page string
		for {
			rows, next, err := s.source.List(ctx, filter, "timestamp asc", logPageSize, page)
			if err != nil {
				return err
			}
			s.start()
			for _, row := range rows {
				raw := logObject(row)
				key := logKey(raw)
				if _, ok := seen[key]; ok {
					continue
				}
				at, err := time.Parse(time.RFC3339Nano, asString(raw["receiveTimestamp"]))
				if err != nil {
					at = cursor
				}
				if at.After(cursor) {
					cursor = at
				}
				seen[key] = at
				e, err := normalizeFleetLog(raw)
				if err != nil {
					return err
				}
				if s.query.matches(e) {
					if err := enc.Encode(e); err != nil {
						return err
					}
				}
			}
			if err := http.NewResponseController(s.out).Flush(); err != nil {
				return err
			}
			if next == "" || ctx.Err() != nil {
				break
			}
			page = next
		}
		for k, t := range seen {
			if t.Before(cursor.Add(-followOverlap)) {
				delete(seen, k)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(followPoll):
		}
	}
	return ctx.Err()
}
