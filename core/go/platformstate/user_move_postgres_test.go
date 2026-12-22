package platformstate

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestPostgresMoveAndProjectWritesExcludeEachOther(t *testing.T) {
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
	projects := func() []string {
		rows, err := db.Workspaces.ListProjects(ctx, "alice")
		must(err)
		slugs := []string{}
		for _, row := range rows {
			slugs = append(slugs, row.ProjectSlug)
		}
		return slugs
	}
	// Runs first in a transaction and keeps it open until second has returned
	// or waits for a lock. onSecond sees what a gateway reads at that moment.
	overlap := func(first, second func(*Store) error, onSecond func()) (error, error) {
		done := make(chan error, 1)
		started := false
		err := db.Transaction(ctx, TransactionOptions{Label: "test.overlap"}, func(tx *Store) error {
			if err := first(tx); err != nil || started {
				return err
			}
			started = true
			go func() {
				err := second(db)
				onSecond()
				done <- err
			}()
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
				var waiting bool
				if err := db.Pool().QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%'||$1||'%')", schema).Scan(&waiting); err != nil {
					return err
				}
				if waiting || len(done) > 0 {
					return nil
				}
			}
			return errors.New("second transaction neither finished nor waited")
		})
		return err, <-done
	}

	var seen []string
	created, held := overlap(func(tx *Store) error { return reserve(tx, "first") }, hold, func() { seen = projects() })
	must(errors.Join(created, held))
	if now := projects(); !slices.Equal(seen, now) {
		t.Fatalf("projects changed from %v to %v after the move held the user", seen, now)
	}
	must(db.Users.SetFence(ctx, "u1", "migration", Clear, nil))

	held, created = overlap(hold, func(s *Store) error { return reserve(s, "second") }, func() {})
	must(held)
	if !errors.Is(created, ErrUserMoving) || slices.Contains(projects(), "second") {
		t.Fatalf("project write that waited for the move returned %v and left %v", created, projects())
	}
}
