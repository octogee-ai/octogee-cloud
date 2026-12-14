package surge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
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
		if err := c.transferMode(ctx, in, mode, check, nil); err != nil {
			return err
		}
	}
	return nil
}
func (c *SurgeRuntimeClient) transferMode(ctx context.Context, in SurgeUserTransferReq, mode string, check func(context.Context) error, transfer *TransferAttempt) error {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	call := func(pod SurgePod, phase string, fields map[string]any, out *importReceipt) error {
		if err := check(ctx); err != nil {
			return err
		}
		fields["migrationId"] = in.MigrationID
		fields["slug"] = in.Slug
		fields["mode"] = mode
		fields["rpcPhase"] = phase
		gatewayID := in.GatewayID
		if transfer != nil {
			if phase == "push-rsync-state" {
				gatewayID = transfer.SourceGatewayID
			} else {
				fields["transferAttemptId"] = transfer.Claim.AttemptID
				if phase == "prepare-rsync-import" {
					fields["transferAttempt"] = transfer.Claim.Attempt
				}
			}
		} else if mode == "final" {
			fields["configTransferMode"] = "activation-manifest"
		}
		client := *c
		client.Timeout = 330 * time.Second
		if phase == "finish-rsync-import" {
			client.Timeout = 45 * time.Minute
		}
		_, err := client.signedPost(ctx, pod, gatewayID, "/"+phase+"/"+gatewayID, in.MigrationID, fields, out)
		if err != nil {
			return fmt.Errorf("transfer %s %s: %w", mode, phase, err)
		}
		if out != nil && (out.Imported == nil || *out.Imported != (phase != "abort-rsync-import") || out.MigrationID != in.MigrationID || out.Slug != in.Slug) {
			return errors.New("invalid transfer receipt for " + phase)
		}
		return nil
	}
	var prepare importReceipt
	if err := call(in.TargetPod, "prepare-rsync-import", map[string]any{"transferUser": "migration", "transferKey": hex.EncodeToString(key), "sourcePodIp": in.SourcePod.PodIP}, &prepare); err != nil {
		return err
	}
	abort := func(cause error) error {
		if ctx.Err() != nil || check(ctx) != nil {
			return cause
		}
		return errors.Join(cause, call(in.TargetPod, "abort-rsync-import", map[string]any{}, &importReceipt{}))
	}
	if prepare.Port < 1 || prepare.Port > 65535 || prepare.CertificatePEM == "" {
		return abort(errors.New("invalid migration transport receipt"))
	}
	push := map[string]any{
		"transferUser": "migration", "transferKey": hex.EncodeToString(key), "targetHost": in.TargetPod.PodIP,
		"targetPort": prepare.Port, "targetCertificatePem": prepare.CertificatePEM,
	}
	finish := map[string]any{}
	if mode == "final" || mode == "pre" {
		push["includeActivationManifest"] = true
		if transfer == nil {
			finish["loadStrategy"] = "standard"
		}
	}
	if err := call(in.SourcePod, "push-rsync-state", push, &importReceipt{}); err != nil {
		var e *SchedulerError
		if mode != "keys" || !errors.As(err, &e) || e.Status != 404 || e.Code != "no export paths" {
			return abort(err)
		}
	}
	if transfer != nil && mode == "final" {
		if err := check(ctx); err != nil {
			return err
		}
		if err := transfer.PrepareStores(ctx); err != nil {
			return abort(fmt.Errorf("transfer %s prepare-stores: %w", mode, err))
		}
	}
	builder := transfer != nil && transfer.PreserveSource && (mode == "pre" || mode == "final")
	if builder {
		finish["loadStrategy"] = "expedited"
		finish["preserveSource"] = true
		if mode == "final" {
			finish["acknowledgeBuilderHandoff"] = true
		}
	}
	var receipt importReceipt
	if err := call(in.TargetPod, "finish-rsync-import", finish, &receipt); err != nil {
		if !builder || mode != "final" {
			return abort(err)
		}
		finish["readBuilderHandoffOnly"] = true
		receipt = importReceipt{}
		if retry := call(in.TargetPod, "finish-rsync-import", finish, &receipt); retry != nil {
			return errors.Join(err, retry)
		}
	}
	if builder && mode == "final" {
		if receipt.VerificationPending != "" || transfer.BuilderAck == nil {
			return errors.New("builder activation unverified")
		}
		return transfer.BuilderAck(receipt.BuilderHandoff)
	}
	return nil
}
