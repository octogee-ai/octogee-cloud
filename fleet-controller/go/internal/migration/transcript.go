package migration

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Mirror the history projection in core/src/agent-transcripts.ts. The source
// stays frozen and retains ownership. Never share queues, tools or credentials.
var transcriptRelations = []string{
	"schema_meta", "openclaw_schema_meta", "conversations", "session_nodes", "session_entry_snapshots", "session_participants",
	"session_members", "session_windows", "session_conversations", "transcript_events",
	"transcript_event_identities", "transcript_rewrite_watermarks", "session_transcript_archives",
	"session_transcript_cold_archives", "session_transcript_cold_archive_chunks", "memory_session_tombstones",
}

func (h StoreHandoff) TranscriptRead(ctx context.Context, tx pgx.Tx, allow bool, current func() error) error {
	if err := h.lock(ctx, tx, handoffLockWait, current); err != nil {
		return err
	}
	for _, a := range h.Anchors {
		var owner string
		if err := tx.QueryRow(ctx, "SELECT r.rolname FROM pg_namespace n JOIN pg_roles r ON r.oid=n.nspowner WHERE n.nspname=$1", a.Schema).Scan(&owner); err != nil {
			return err
		}
		if owner != h.Source.Owner {
			return errors.New("transcript source owner changed")
		}
		if err := assertStoreIdentity(ctx, tx, a); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
   WHERE n.nspname=$1 AND c.relname=ANY($2::text[]) AND c.relkind='r' AND c.relowner=n.nspowner ORDER BY c.relname`, a.Schema, transcriptRelations)
		if err != nil {
			return err
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(names) < 2 {
			return errors.New("missing transcript relations")
		}
		for i, name := range names {
			names[i] = pgx.Identifier{a.Schema, name}.Sanitize()
		}
		schema, target, tables := schemaIdentifier(a.Schema), schemaIdentifier(h.Target.Owner), strings.Join(names, ", ")
		statements := []string{"REVOKE SELECT ON TABLE " + tables + " FROM " + target, "REVOKE USAGE ON SCHEMA " + schema + " FROM " + target}
		if allow {
			statements = []string{"GRANT USAGE ON SCHEMA " + schema + " TO " + target, "GRANT SELECT ON TABLE " + tables + " TO " + target}
		}
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+schemaIdentifier(owner)); err != nil {
			return err
		}
		for _, q := range statements {
			if _, err := tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, "RESET ROLE"); err != nil {
			return err
		}
	}
	return current()
}
