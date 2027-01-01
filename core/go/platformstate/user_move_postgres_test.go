package platformstate

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestPostgresMoveAndProjectWritesExcludeEachOther(t *testing.T) {
	t.Parallel()
	const schema = "user_move_test"
	db, cleanup := openTestPool(t, schema)
	defer cleanup()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Users.Create(ctx, NewUserRecord{UID: "u1", CreatedAt: 1}))
	must(db.Users.Admit(ctx, "u1", AdmitUserInput{Slug: "alice", Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	must(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "u1", "ownerActive": true}))
	reserve := func(s *Store, slug string) error {
		return s.Workspaces.ReserveProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": slug, "ownerUid": "u1", "ownerActive": true})
	}
	hold := func(s *Store) error {
		return s.Users.SetFence(ctx, "u1", "migration", map[string]any{"operationId": "move", "state": "preparing", "startedAt": 1}, "absent")
	}
	projects := func() ([]string, error) {
		rows, err := db.Workspaces.ListProjects(ctx, "alice")
		slugs := []string{}
		for _, row := range rows {
			slugs = append(slugs, row.ProjectSlug)
		}
		return slugs, err
	}
	agents := func() ([]string, error) {
		u, err := db.Users.Get(ctx, "u1")
		if err != nil {
			return nil, err
		}
		return u.Agents.AgentIDs, nil
	}
	// holdAndRead reads what a gateway sees as soon as the move holds the user.
	holdAndRead := func(read func() ([]string, error), seen *[]string) func(*Store) error {
		return func(s *Store) error {
			if err := hold(s); err != nil {
				return err
			}
			var err error
			*seen, err = read()
			return err
		}
	}
	// overlap keeps first's transaction open until each queued write, in order,
	// has returned or waits for a lock. It returns the results of the queued
	// writes.
	overlap := func(first func(*Store) error, queued ...func(*Store) error) []error {
		t.Helper()
		done := make([]chan error, len(queued))
		started := false
		must(db.Transaction(ctx, TransactionOptions{Label: "test.overlap"}, func(tx *Store) error {
			if err := first(tx); err != nil || started {
				return err
			}
			started = true
			for i, write := range queued {
				done[i] = make(chan error, 1)
				go func() { done[i] <- write(db) }()
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
					var waiting int
					if err := db.Pool().QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%'||$1||'%'", schema).Scan(&waiting); err != nil {
						return err
					}
					if waiting > i || len(done[i]) > 0 {
						break
					}
					if time.Now().After(deadline) {
						return errors.New("queued write neither finished nor waited")
					}
				}
			}
			return nil
		}))
		results := make([]error, len(queued))
		for i := range queued {
			select {
			case results[i] = <-done[i]:
			case <-time.After(20 * time.Second):
				t.Fatalf("queued write %d did not return", i)
			}
		}
		return results
	}

	var seen []string
	must(overlap(func(tx *Store) error { return reserve(tx, "first") }, holdAndRead(projects, &seen))[0])
	now, err := projects()
	must(err)
	if !slices.Equal(seen, now) {
		t.Fatalf("projects changed from %v to %v after the move held the user", seen, now)
	}
	must(db.Users.SetFence(ctx, "u1", "migration", Clear, nil))

	created := overlap(hold, func(s *Store) error { return reserve(s, "second") })[0]
	now, err = projects()
	must(err)
	if !errors.Is(created, ErrUserMoving) || slices.Contains(now, "second") {
		t.Fatalf("project write that waited for the move returned %v and left %v", created, now)
	}
	must(db.Users.SetFence(ctx, "u1", "migration", Clear, nil))

	const agent = "octogee-alice-proj-first-coach"
	register := func(s *Store) error { return s.Users.RegisterAgents(ctx, "u1", []string{agent}) }
	must(register(db))
	results := overlap(func(tx *Store) error { return tx.Users.RemoveAgents(ctx, "u1", []string{agent}) }, holdAndRead(agents, &seen), register)
	must(results[0])
	now, err = agents()
	must(err)
	if !slices.Equal(seen, now) || slices.Contains(now, agent) != (results[1] == nil) || results[1] != nil && !errors.Is(results[1], ErrUserMoving) {
		t.Fatalf("agents changed from %v to %v after the move held the user; registration returned %v", seen, now, results[1])
	}
}
