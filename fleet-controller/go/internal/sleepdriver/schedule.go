package sleepdriver

import "context"

type ScheduleStore interface {
	ReplayClock
	ResolveNextScheduledWakeAt(ctx context.Context, gatewayID, ownerUID string, nowMs int64) (*int64, error)
}

// ReadSchedule uses the ledger clock for both ticket expiration and the
// immediate deadline assigned to live tickets with no known next run.
func ReadSchedule(ctx context.Context, store ScheduleStore, gatewayID, ownerUID string) (*int64, error) {
	at, err := store.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	return store.ResolveNextScheduledWakeAt(ctx, gatewayID, ownerUID, at)
}

func ScheduleDue(ctx context.Context, store ScheduleStore, gatewayID, ownerUID string) (bool, error) {
	next, err := ReadSchedule(ctx, store, gatewayID, ownerUID)
	if err != nil || next == nil {
		return false, err
	}
	// The deadline may have passed while the schedule lookup was running.
	now, err := store.DatabaseTime(ctx)
	return *next <= now, err
}
