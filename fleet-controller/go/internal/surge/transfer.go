package surge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"time"
)

func (c *SurgeRuntimeClient) Quiesce(ctx context.Context, in SurgeUserTransferReq) error {
	client := *c
	client.Timeout = 40 * time.Second
	var out struct{ Drained bool }
	_, err := client.signedPost(ctx, in.SourcePod, in.GatewayID, "/quiesce/"+in.GatewayID, in.MigrationID, map[string]any{
		"migrationId": in.MigrationID, "slug": in.Slug, "timeoutMs": 30000, "stopMattermost": false,
	}, &out)
	if err != nil {
		return err
	}
	if !out.Drained {
		return errors.New("waiting for source quiescence")
	}
	return nil
}

func (c *SurgeRuntimeClient) TransferShared(ctx context.Context, in SurgeUserTransferReq, check func(context.Context) error) error {
	if !slugRe.MatchString(in.Slug) || in.GatewayID == "" || in.SourcePod.UID == "" || in.TargetPod.UID == "" || in.SourcePod.UID == in.TargetPod.UID || net.ParseIP(in.SourcePod.PodIP) == nil || net.ParseIP(in.TargetPod.PodIP) == nil || in.SourcePod.PodIP == in.TargetPod.PodIP || in.MigrationID != "surge-"+in.GatewayID+"-"+in.TargetPod.UID {
		return errors.New("invalid shared migration identity")
	}
	for _, mode := range []string{"keys", "final"} {
		if err := c.transferMode(ctx, in, mode, check); err != nil {
			return err
		}
	}
	return nil
}
func (c *SurgeRuntimeClient) transferMode(ctx context.Context, in SurgeUserTransferReq, mode string, check func(context.Context) error) error {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	call := func(pod SurgePod, phase string, fields map[string]any, out any) error {
		if err := check(ctx); err != nil {
			return err
		}
		fields["migrationId"] = in.MigrationID
		fields["slug"] = in.Slug
		fields["mode"] = mode
		fields["rpcPhase"] = phase
		if mode == "final" {
			fields["configTransferMode"] = "activation-manifest"
		}
		client := *c
		client.Timeout = 120 * time.Second
		switch phase {
		case "push-rsync-state":
			client.Timeout = 480 * time.Second
		case "finish-rsync-import":
			client.Timeout = 720 * time.Second
		}
		_, err := client.signedPost(ctx, pod, in.GatewayID, "/"+phase+"/"+in.GatewayID, in.MigrationID, fields, out)
		return err
	}
	var prepare struct {
		Port           int
		CertificatePEM string
	}
	if err := call(in.TargetPod, "prepare-rsync-import", map[string]any{"transferUser": "migration", "transferKey": hex.EncodeToString(key), "sourcePodIp": in.SourcePod.PodIP}, &prepare); err != nil {
		return err
	}
	abort := func(cause error) error {
		if ctx.Err() != nil || check(ctx) != nil {
			return cause
		}
		return errors.Join(cause, call(in.TargetPod, "abort-rsync-import", map[string]any{}, nil))
	}
	if prepare.Port < 1 || prepare.Port > 65535 || prepare.CertificatePEM == "" {
		return abort(errors.New("invalid migration transport receipt"))
	}
	push := map[string]any{
		"transferUser": "migration", "transferKey": hex.EncodeToString(key), "targetHost": in.TargetPod.PodIP,
		"targetPort": prepare.Port, "targetCertificatePem": prepare.CertificatePEM,
	}
	finish := map[string]any{}
	if mode == "final" {
		push["includeActivationManifest"] = true
		finish["loadStrategy"] = "standard"
	}
	if err := call(in.SourcePod, "push-rsync-state", push, nil); err != nil {
		var e *SchedulerError
		if mode != "keys" || !errors.As(err, &e) || e.Status != 404 || e.Code != "no export paths" {
			return abort(err)
		}
	}
	if err := call(in.TargetPod, "finish-rsync-import", finish, nil); err != nil {
		return abort(err)
	}
	return nil
}
