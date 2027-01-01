package surge

import (
	"context"
	"errors"
	"time"
)

type MoveEndpoint struct {
	Pod                          SurgePod
	GatewayID, MigrationID, Slug string
}
type moveAck struct {
	MigrationID, Slug, Op      string
	Drained                    *bool
	RunningCount               *int
	Resumed                    bool
	OK                         *bool
	Records, Skipped, Failed   []any
	Removed, Created, Existing *int
}

func (c *SurgeRuntimeClient) move(ctx context.Context, at MoveEndpoint, action string, body map[string]any) (moveAck, error) {
	var ack moveAck
	if at.MigrationID == "" || at.GatewayID == "" || !slugRe.MatchString(at.Slug) || at.Pod.UID == "" || at.Pod.PodIP == "" {
		return ack, errors.New("missing migration endpoint")
	}
	body["migrationId"] = at.MigrationID
	body["slug"] = at.Slug
	client := *c
	client.Timeout = 330 * time.Second
	switch action {
	case "quiesce":
		// The supervisor defaults to a 60-second window. Allow 30 seconds
		// beyond its requested window for the response, as in the TS client.
		client.Timeout = 90 * time.Second
		if body["stopMattermost"] == false {
			client.Timeout = 60 * time.Second
		}
	case "resume":
		client.Timeout = 60 * time.Second
	}
	_, err := client.signedPost(ctx, at.Pod, at.GatewayID, "/"+action+"/"+at.GatewayID, at.MigrationID, body, &ack)
	if err != nil {
		return ack, err
	}
	if ack.MigrationID != at.MigrationID || ack.Slug != at.Slug || action == "schedules" && ack.Op != body["op"] {
		return ack, errors.New("migration acknowledgement scope changed")
	}
	return ack, nil
}

var ErrDrainPending = errors.New("source still processing work")

func (c *SurgeRuntimeClient) Drain(ctx context.Context, at MoveEndpoint, pre bool) error {
	body := map[string]any{}
	if pre {
		body["timeoutMs"] = 30000
		body["stopMattermost"] = false
	}
	ack, err := c.move(ctx, at, "quiesce", body)
	if err != nil {
		return err
	}
	if ack.Drained == nil || ack.RunningCount == nil || *ack.RunningCount < 0 || *ack.Drained && *ack.RunningCount != 0 {
		return errors.New("invalid source drain acknowledgement")
	}
	if !*ack.Drained {
		return ErrDrainPending
	}
	return nil
}

var ErrFlushRejected = errors.New("source flush failed")

func (c *SurgeRuntimeClient) Flush(ctx context.Context, at MoveEndpoint) error {
	ack, err := c.move(ctx, at, "flush", map[string]any{"reason": "migration-final"})
	if err != nil {
		return err
	}
	if ack.OK == nil {
		return errors.New("missing source flush acknowledgement")
	}
	if !*ack.OK {
		return ErrFlushRejected
	}
	return nil
}
func (c *SurgeRuntimeClient) Resume(ctx context.Context, at MoveEndpoint, target bool, release string) error {
	body := map[string]any{}
	if target {
		body["role"] = "target"
	} else if release != "" {
		body["releaseScheduleFence"] = release
	}
	ack, err := c.move(ctx, at, "resume", body)
	if err == nil && !ack.Resumed {
		return errors.New("ingress resume failed")
	}
	return err
}

// SnapshotJobs returns both parts of a scoped acknowledgement. The caller
// needs captured records even when a later skip prevents the move.
func (c *SurgeRuntimeClient) SnapshotJobs(ctx context.Context, at MoveEndpoint, scheduler string) (records, skipped []any, err error) {
	ack, err := c.move(ctx, at, "schedules", map[string]any{"op": "snapshot", "schedulerMigrationId": scheduler})
	if err != nil {
		return nil, nil, err
	}
	return ack.Records, ack.Skipped, nil
}
func (c *SurgeRuntimeClient) RemoveJobs(ctx context.Context, at MoveEndpoint, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	ack, err := c.move(ctx, at, "schedules", map[string]any{"op": "remove", "jobIds": ids})
	if err == nil && (ack.Failed == nil || len(ack.Failed) > 0 || ack.Removed == nil || *ack.Removed != len(ids)) {
		return errors.New("partial schedule removal")
	}
	return err
}
func (c *SurgeRuntimeClient) RestoreJobs(ctx context.Context, at MoveEndpoint, records []any) error {
	if records == nil {
		return errors.New("missing schedule snapshot")
	}
	ack, err := c.move(ctx, at, "schedules", map[string]any{"op": "restore", "records": records})
	if err == nil && (ack.Failed == nil || len(ack.Failed) > 0 || ack.Created == nil || ack.Existing == nil || *ack.Created < 0 || *ack.Existing < 0 || *ack.Created+*ack.Existing != len(records)) {
		return errors.New("partial schedule restoration")
	}
	return err
}
