package surge

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type TransferAttempt struct {
	PreserveSource  bool
	BuilderAck      func(map[string]any) error
	SourceGatewayID string
	Claim           platformstate.MigrationTransferClaim
	PrepareStores   func(context.Context) error
}

func (c *SurgeRuntimeClient) TransferAcross(ctx context.Context, in SurgeUserTransferReq, mode string, transfer TransferAttempt, check func(context.Context) error) error {
	if mode != "keys" && mode != "pre" && mode != "final" || transfer.SourceGatewayID == "" || transfer.SourceGatewayID == in.GatewayID || in.GatewayID == "" || in.MigrationID == "" || !slugRe.MatchString(in.Slug) || transfer.Claim.Attempt < 1 || transfer.Claim.AttemptID == "" || transfer.Claim.LeaseOwner == "" || in.SourcePod.UID == "" || in.TargetPod.UID == "" || in.SourcePod.UID == in.TargetPod.UID || !net.ParseIP(in.SourcePod.PodIP).IsPrivate() || !net.ParseIP(in.TargetPod.PodIP).IsPrivate() || in.SourcePod.PodIP == in.TargetPod.PodIP || check == nil || mode == "final" && transfer.PrepareStores == nil {
		return errors.New("invalid cross-gateway transfer claim")
	}
	return c.transferMode(ctx, in, mode, check, &transfer)
}

type importReceipt struct {
	BuilderHandoff                    map[string]any
	VerificationPending               string
	MigrationID, Slug, CertificatePEM string
	Port                              int
	Imported                          *bool
}

func (c *SurgeRuntimeClient) VerifyTarget(ctx context.Context, in SurgeUserTransferReq) error {
	client := *c
	client.Timeout = 150 * time.Second
	var out struct{ Ready bool }
	_, err := client.signedPost(ctx, in.TargetPod, in.GatewayID, "/verify/"+in.GatewayID, in.MigrationID, map[string]any{"migrationId": in.MigrationID, "slug": in.Slug}, &out)
	if err != nil {
		return err
	}
	if !out.Ready {
		return errors.New("target verification incomplete")
	}
	return nil
}

func (c *SurgeRuntimeClient) Unmount(ctx context.Context, pod SurgePod, gatewayID, migrationID, slug string) error {
	client := *c
	client.Timeout = 270 * time.Second
	var out struct {
		MigrationID, Slug string
		Unmounted         *bool
	}
	_, err := client.signedPost(ctx, pod, gatewayID, "/unmount/"+gatewayID, migrationID, map[string]any{"migrationId": migrationID, "slug": slug}, &out)
	if err != nil {
		return err
	}
	if out.MigrationID != migrationID || out.Slug != slug || out.Unmounted == nil {
		return errors.New("invalid source unmount acknowledgement")
	}
	return nil
}
