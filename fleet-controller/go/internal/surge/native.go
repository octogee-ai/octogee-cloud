package surge

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

func (c *SurgeRuntimeClient) NativeDrain(ctx context.Context, src MoveEndpoint, scheduler string) error {
	ack, err := c.move(ctx, src, "quiesce", map[string]any{"schedulerHandoff": true, "schedulerMigrationId": scheduler, "retainNonportable": true})
	if err == nil && (ack.Drained == nil || !*ack.Drained || ack.RunningCount == nil || *ack.RunningCount != 0) {
		return errors.New("native scheduler not quiesced")
	}
	return err
}
func (c *SurgeRuntimeClient) NativeFlush(ctx context.Context, src MoveEndpoint, check func(context.Context) error) error {
	ack, err := c.move(ctx, src, "flush", map[string]any{"reason": "native-return"})
	if err != nil {
		return err
	}
	if ack.OK == nil || !*ack.OK {
		return errors.New("native writer flush failed")
	}
	if err := check(ctx); err != nil {
		return err
	}
	return c.NativeSourceReady(ctx, src)
}

func (c *SurgeRuntimeClient) NativeSourceReady(ctx context.Context, src MoveEndpoint) error {
	var out map[string]any
	status, err := c.signedPost(ctx, src.Pod, src.GatewayID, "/source-activation-ready/"+src.GatewayID, "source-activation-ready/"+src.MigrationID, map[string]any{"slug": src.Slug, "migrationId": src.MigrationID}, &out)
	if err != nil {
		return err
	}
	if status != 200 || len(out) != 3 || out["slug"] != src.Slug || out["migrationId"] != src.MigrationID || out["exportable"] != true {
		return errors.New("native source activation unavailable")
	}
	return nil
}
func (c *SurgeRuntimeClient) NativeStage(ctx context.Context, src, dst MoveEndpoint, scheduler string, check func(context.Context) error) (map[string]any, error) {
	call := func(at MoveEndpoint, phase string, fields map[string]any) (*SchedulerMigrationResult, map[string]any, error) {
		if err := check(ctx); err != nil {
			return nil, nil, err
		}
		fields["phase"], fields["migrationId"], fields["slug"] = phase, scheduler, at.Slug
		var out map[string]any
		_, err := c.signedPost(ctx, at.Pod, at.GatewayID, "/scheduler/"+at.GatewayID, scheduler, fields, &out)
		if err != nil {
			return nil, nil, err
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return nil, nil, err
		}
		var result SchedulerMigrationResult
		if json.Unmarshal(raw, &result) != nil || result.OperationID != scheduler || result.Phase != phase || !result.Drained || result.AgentIDs == nil {
			return nil, nil, errors.New("native scheduler receipt changed")
		}
		return &result, out, nil
	}
	requester, out, err := call(dst, "stage-requester", map[string]any{})
	if err != nil {
		return nil, err
	}
	target, ok := out["stageRequesterProfileId"]
	name, isName := target.(string)
	if !ok || len(requester.AgentIDs) > 0 || target != nil && (!isName || strings.TrimSpace(name) == "" || len(name) > 512) {
		return nil, errors.New("native scheduler requester unavailable")
	}
	exported, rsp, err := call(src, "export", map[string]any{"targetRequesterProfileId": target, "retainNonportable": true})
	if err != nil {
		return nil, err
	}
	scope, err := acknowledgementScope(exported, scheduler, "export", src.Slug)
	if err != nil {
		return nil, err
	}
	s := exported.Snapshot
	if s == nil || s.OperationID != scheduler || s.Version != 1 || s.Jobs == nil || s.Scratch == nil {
		return nil, errors.New("native scheduler export incomplete")
	}
	ids := slices.Clone(s.AgentIDs)
	slices.Sort(ids)
	if !slices.Equal(ids, scope) {
		return nil, errors.New("native scheduler export scope changed")
	}
	staged, _, err := call(dst, "stage", map[string]any{"agentIds": exported.AgentIDs, "snapshot": rsp["snapshot"]})
	if err != nil {
		return nil, err
	}
	next, err := acknowledgementScope(staged, scheduler, "stage", dst.Slug)
	if err != nil || !slices.Equal(scope, next) {
		return nil, errors.New("native scheduler stage scope changed")
	}
	return map[string]any{"operationId": scheduler, "agentIds": scope, "retainedJobIds": s.RetainedJobIDs, "snapshot": rsp["snapshot"]}, nil
}
