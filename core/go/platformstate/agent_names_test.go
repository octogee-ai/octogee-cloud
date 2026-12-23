package platformstate

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestPostgresOwnAgentNames(t *testing.T) {
	db, cleanup := openTestPool(t, fmt.Sprintf("agent_names_%d", time.Now().UnixNano()))
	defer cleanup()
	ctx := t.Context()
	for _, statement := range []string{
		"INSERT INTO " + db.Schema() + ".users(uid, slug) VALUES ('a', 'alice'), ('b', 'alice-proj-taken'), ('c', NULL)",
		"INSERT INTO " + db.Schema() + ".workspaces(slug, id, owner_uid) VALUES ('alice', 'wa', 'a'), ('alice-proj-b', 'wc', 'c')",
	} {
		if _, err := db.Pool().Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		slug        string
		names, want []string
	}{
		{"alice", []string{"alice-proj-app-coach", "alice-proj-x-proj-y-coach"}, []string{"alice-proj-app-coach", "alice-proj-x-proj-y-coach"}},
		{"alice", []string{"alice-proj-taken-coach", "alice-proj-app-coach"}, []string{"alice-proj-app-coach"}},
		{"alice", []string{"alice-proj-b-proj-c-coach"}, []string{}},
		{"alice", []string{"alice-coach", "bob-proj-app-coach"}, []string{}},
		{"alice-proj-b", []string{"alice-proj-b-proj-c-coach"}, []string{}},
		{"carol-proj-b", []string{"carol-proj-b-proj-c-coach"}, []string{}},
		{"alice", nil, []string{}},
	} {
		got, err := db.OwnAgentNames(ctx, tc.slug, tc.names)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s owns %v of %v, want %v (%v)", tc.slug, got, tc.names, tc.want, err)
		}
	}
}
