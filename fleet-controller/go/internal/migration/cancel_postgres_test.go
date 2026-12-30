package migration

import (
	"errors"
	"testing"
)

// Punctuation is normalized in the task key. A different operation can
// occupy that key without changing either the journal or the attempt ID.
func TestPostgresCancelRefusesAnotherMovesFailedImport(t *testing.T) {
	f := builderCutoverDB(t)
	c := f.build(t, "activate", "lease", "move:one", func(_ *builderCutoverCase, s *builderCutoverSpec) {
		s.Ack = nil
		s.Output["sourcePodUid"] = "source-pod"
	})
	c.stageTo("quiesced")
	c.sql("UPDATE $schema.migration_transfer_tasks SET status='failed', error='interrupted' WHERE mode='final' AND migration_id=$1", c.in.MigrationID)
	op, err := f.db.Journal.GetOperation(f.ctx, c.in.OperationID)
	f.check(err)
	opts := CancelOptions{AllowUncommittedFinal: true}
	plan, err := PlanCancelWithOptions(f.ctx, f.db, *op, opts)
	f.check(err)
	c.sql("UPDATE $schema.migration_transfer_tasks SET migration_id='mig-move_one' WHERE mode='final' AND migration_id=$1", c.in.MigrationID)
	var refused *CancelRefusal
	if _, err = PlanCancelWithOptions(f.ctx, f.db, *op, opts); !errors.As(err, &refused) {
		t.Errorf("planned cancellation against a different migration: %v", err)
	}
	if err = ApplyCancel(f.ctx, f.db, *op, plan, c.now, map[string]any{"cancelledBy": "operator"}); !errors.As(err, &refused) {
		t.Errorf("applied stale cancellation against a different migration: %v", err)
	}
	current, err := f.db.Journal.GetOperation(f.ctx, c.in.OperationID)
	f.check(err)
	if current.Revision != op.Revision {
		t.Fatal("cancellation changed the journal")
	}
}
