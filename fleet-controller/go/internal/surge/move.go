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
	Drained, Resumed           bool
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
	_, err := client.signedPost(ctx, at.Pod, at.GatewayID, "/"+action+"/"+at.GatewayID, at.MigrationID, body, &ack)
	if err != nil {
		return ack, err
	}
	if ack.MigrationID != at.MigrationID || ack.Slug != at.Slug || action == "schedules" && ack.Op != body["op"] {
		return ack, errors.New("migration acknowledgement scope changed")
	}
	return ack, nil
}
func (c *SurgeRuntimeClient) Drain(ctx context.Context, at MoveEndpoint, pre bool) error {
	body := map[string]any{}
	if pre {
		body["timeoutMs"] = 30000
		body["stopMattermost"] = false
	}
	ack, err := c.move(ctx, at, "quiesce", body)
	if err == nil && !ack.Drained {
		return errors.New("source still processing work")
	}
	return err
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
func (c *SurgeRuntimeClient) Resume(ctx context.Context, at MoveEndpoint, target bool) error {
	body := map[string]any{}
	if target {
		body["role"] = "target"
	}
	ack, err := c.move(ctx, at, "resume", body)
	if err == nil && !ack.Resumed {
		return errors.New("ingress resume failed")
	}
	return err
}
func (c *SurgeRuntimeClient) SnapshotJobs(ctx context.Context, at MoveEndpoint) ([]any, error) {
	ack, err := c.move(ctx, at, "schedules", map[string]any{"op": "snapshot"})
	if err != nil {
		return nil, err
	}
	if ack.Records == nil || ack.Skipped == nil || len(ack.Skipped) > 0 {
		return nil, errors.New("incomplete schedule snapshot")
	}
	return ack.Records, nil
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
