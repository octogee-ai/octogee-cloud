package platformstate

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestPostgresOwnAgentNames(t *testing.T) {
	t.Parallel()
	db, cleanup := openTestPool(t, fmt.Sprintf("agent_names_%d", time.Now().UnixNano()))
	defer cleanup()
	ctx := t.Context()
	for _, statement := range []string{
		"INSERT INTO " + db.Schema() + ".users(uid, slug) VALUES ('a', 'alice'), ('b', 'alice-proj-taken'), ('c', NULL), ('d', 'dora')",
		"INSERT INTO " + db.Schema() + ".workspaces(slug, id, owner_uid) VALUES ('alice', 'wa', 'a'), ('alice-proj-b', 'wc', 'c'), ('erin', 'we', 'c')",
		"INSERT INTO " + db.Schema() + ".workspace_projects(workspace_slug, project_slug, owner_uid) VALUES ('alice', 'app', 'a'), ('alice', 'given', 'c')",
	} {
		if _, err := db.Pool().Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		uid, slug   string
		names, want []string
	}{
		{"a", "alice", []string{"alice-proj-app-coach", "alice-proj-x-proj-y-coach"}, []string{"alice-proj-app-coach", "alice-proj-x-proj-y-coach"}},
		{"a", "alice", []string{"alice-proj-taken-coach", "alice-proj-app-coach"}, []string{"alice-proj-app-coach"}},
		{"a", "alice", []string{"alice-proj-b-proj-c-coach"}, []string{}},
		{"a", "alice", []string{"alice-coach", "bob-proj-app-coach"}, []string{}},
		{"a", "alice", []string{"alice-proj-given-coach", "alice-proj-app-coach"}, []string{"alice-proj-app-coach"}},
		{"c", "alice-proj-b", []string{"alice-proj-b-proj-c-coach"}, []string{}},
		{"d", "carol-proj-b", []string{"carol-proj-b-proj-c-coach"}, []string{}},
		{"a", "alice", nil, []string{}},
		{"former-owner", "alice", []string{"alice-proj-app-coach"}, []string{}},
		{"former-owner", "dora", []string{"dora-proj-app-coach"}, []string{}},
		{"former-owner", "erin", []string{"erin-proj-app-coach"}, []string{}},
		{"former-owner", "nobody", []string{"nobody-proj-app-coach"}, []string{"nobody-proj-app-coach"}},
	} {
		got, err := db.OwnAgentNames(ctx, tc.uid, tc.slug, tc.names)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s of %s owns %v of %v, want %v (%v)", tc.uid, tc.slug, got, tc.names, tc.want, err)
		}
	}
}
