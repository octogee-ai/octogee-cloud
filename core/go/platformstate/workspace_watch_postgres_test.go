package platformstate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresWorkspaceAccessWatches(t *testing.T) {
	db, cleanup := openTestPool(t, "go_workspace_watch")
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "owner", "ownerActive": true}))
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "bruno", "id": "ws2", "ownerUid": "other", "ownerActive": true}))
	pid := "demo"
	project := WorkspaceChannelScope{WorkspaceSlug: "alice", ProjectSlug: &pid}

	subscribe := func(aggregate string) *WatchSubscription {
		t.Helper()
		sub, err := db.Watch(ctx, WatchRequest{Aggregate: aggregate}, WatchOptions{PollInterval: 100 * time.Millisecond})
		must(err)
		t.Cleanup(sub.Close)
		nextWorkspaceEvent(t, ctx, sub, WatchEventSnapshot)
		return sub
	}
	expect := func(sub *WatchSubscription, kind WatchChangeType, key string) {
		t.Helper()
		ev := nextWorkspaceEvent(t, ctx, sub, WatchEventChanges)
		if len(ev.Changes) != 1 || ev.Changes[0].Type != kind || ev.Changes[0].Key != key {
			t.Fatalf("expected %s %s, got %+v", kind, key, ev.Changes)
		}
	}

	members := subscribe("workspaceMembers")
	must(db.Workspaces.PutMember(ctx, map[string]any{"workspaceSlug": "alice", "uid": "u2", "role": "member", "canonicalSource": "mattermost-general", "canonicalState": "active"}))
	expect(members, WatchChangeAdded, "alice/u2")
	must(db.Workspaces.PutMember(ctx, map[string]any{"workspaceSlug": "alice", "uid": "u2", "role": "member", "canonicalSource": "mattermost-general", "canonicalState": "revoking"}))
	expect(members, WatchChangeModified, "alice/u2")
	must(db.Workspaces.DeleteMember(ctx, "alice", "u2"))
	expect(members, WatchChangeRemoved, "alice/u2")

	projects := subscribe("workspaceProjects")
	must(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": pid, "ownerUid": "owner", "ownerActive": true, "giteaRepoName": pid, "visibility": "private", "provisioningState": "active"}))
	expect(projects, WatchChangeAdded, "alice/demo")

	channels := subscribe("workspaceChannels")
	must(db.Workspaces.PutChannel(ctx, WorkspaceChannelScope{WorkspaceSlug: "alice"}, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": "abcdefghijklmnopqrstuvwxyz"}))
	expect(channels, WatchChangeAdded, "alice/general")
	must(db.Workspaces.PutChannel(ctx, project, map[string]any{"channelId": "general", "kind": "general", "mattermostChannelId": "bbbbbbbbbbbbbbbbbbbbbbbbbb"}))
	expect(channels, WatchChangeAdded, "alice/demo/general")

	projectMembers := subscribe("workspaceProjectMembers")
	must(db.Workspaces.PutProjectMember(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": pid, "uid": "u2", "role": "member"}))
	expect(projectMembers, WatchChangeAdded, "alice/demo/u2")
	must(db.Workspaces.DeleteProjectMember(ctx, "alice", pid, "u2"))
	expect(projectMembers, WatchChangeRemoved, "alice/demo/u2")
}

func nextWorkspaceEvent(t *testing.T, ctx context.Context, sub *WatchSubscription, kind WatchEventKind) WatchEvent {
	t.Helper()
	select {
	case ev := <-sub.Events:
		if ev.Kind != kind {
			t.Fatalf("expected %s, got %s", kind, ev.Kind)
		}
		return ev
	case err := <-sub.Errors:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s", kind)
	}
	return WatchEvent{}
}

type watchPollTracer chan struct{}

func (polls watchPollTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.Contains(q.SQL, "AS regressed") {
		select {
		case polls <- struct{}{}:
		default:
		}
	}
	return ctx
}

func (watchPollTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestPostgresWatchReportsAChangeAfterAnOlderTransactionEnds(t *testing.T) {
	db, cleanup := openTestPool(t, "go_watch_older_transaction")
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "owner", "ownerActive": true}))
	polls := make(watchPollTracer)
	cfg := db.Pool().Config()
	cfg.ConnConfig.Tracer = polls
	watchPool, err := pgxpool.NewWithConfig(ctx, cfg)
	must(err)
	defer watchPool.Close()
	sub, err := NewStore(StoreOptions{Pool: watchPool, Schema: db.Schema()}).Watch(ctx, WatchRequest{Aggregate: "workspaceMembers"}, WatchOptions{PollInterval: 50 * time.Millisecond})
	must(err)
	defer sub.Close()
	nextWorkspaceEvent(t, ctx, sub, WatchEventSnapshot)

	older, err := db.Pool().Begin(ctx)
	must(err)
	defer func() { _ = older.Rollback(context.Background()) }()
	_, err = older.Exec(ctx, "SELECT pg_current_xact_id()")
	must(err)
	must(db.Workspaces.PutMember(ctx, map[string]any{"workspaceSlug": "alice", "uid": "u2", "role": "member", "canonicalSource": "mattermost-general", "canonicalState": "active"}))
	// The second poll to start proves that the first one finished.
	for range 2 {
		select {
		case <-polls:
		case err := <-sub.Errors:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal("watch stopped polling")
		}
	}
	select {
	case ev := <-sub.Events:
		t.Fatalf("reported %+v while an older transaction could still commit", ev.Changes)
	default:
	}
	must(older.Rollback(ctx))
	ev := nextWorkspaceEvent(t, ctx, sub, WatchEventChanges)
	if len(ev.Changes) != 1 || ev.Changes[0].Type != WatchChangeAdded || ev.Changes[0].Key != "alice/u2" {
		t.Fatalf("expected the delayed member, got %+v", ev.Changes)
	}
}
