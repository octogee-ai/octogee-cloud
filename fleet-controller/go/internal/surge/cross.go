package surge

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// OperatorRebind identifies an existing home attached to a new allocation.
// Fleet signs it only for the receiving VM after checking the retirement plan.
type OperatorRebind struct {
	Generation        int    `json:"generation,omitempty"`
	ReturnMigrationID string `json:"returnMigrationId,omitempty"`
	UID               string `json:"uid"`
	LeaseID           string `json:"leaseId"`
	SourceGatewayID   string `json:"sourceGatewayId"`
	SourceEpoch       int    `json:"sourceEpoch"`
	TargetPodUID      string `json:"targetPodUid"`
	ClaimStartedAt    int64  `json:"claimStartedAt"`
}

type TransferAttempt struct {
	OperatorRebind  *OperatorRebind
	PreserveSource  bool
	TargetHeld      bool
	BuilderAck      func(map[string]any) error
	SourceGatewayID string
	Claim           platformstate.MigrationTransferClaim
	PrepareStores   func(context.Context) error
}

func (c *SurgeRuntimeClient) TransferAcross(ctx context.Context, in SurgeUserTransferReq, mode string, transfer TransferAttempt, check func(context.Context) error) error {
	if mode != "keys" && mode != "pre" && mode != "final" || transfer.SourceGatewayID == "" || transfer.SourceGatewayID == in.GatewayID || in.GatewayID == "" || in.MigrationID == "" || !slugRe.MatchString(in.Slug) || transfer.Claim.Attempt < 1 || transfer.Claim.AttemptID == "" || transfer.Claim.LeaseOwner == "" || in.SourcePod.UID == "" || in.TargetPod.UID == "" || in.SourcePod.UID == in.TargetPod.UID || !net.ParseIP(in.SourcePod.PodIP).IsPrivate() || !net.ParseIP(in.TargetPod.PodIP).IsPrivate() || in.SourcePod.PodIP == in.TargetPod.PodIP || check == nil || mode == "final" && transfer.PrepareStores == nil || transfer.TargetHeld && (mode != "final" || !transfer.PreserveSource || transfer.OperatorRebind != nil) {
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
	Finished                          bool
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

// VerifyDisklessTarget binds readiness to the requested import and checks
// that an isolated target actually verified the configured Builder overlay.
func (c *SurgeRuntimeClient) VerifyDisklessTarget(ctx context.Context, at MoveEndpoint, builder bool) error {
	const configured = "configured-builder-system-config"
	client := *c
	client.Timeout = 150 * time.Second
	body := map[string]any{"migrationId": at.MigrationID, "slug": at.Slug}
	if builder {
		body["configTransferMode"] = configured
	}
	var out struct {
		Ready                                 bool
		Slug, MigrationID, ConfigTransferMode string
		Checks                                map[string]bool
	}
	_, err := client.signedPost(ctx, at.Pod, at.GatewayID, "/verify/"+at.GatewayID, at.MigrationID, body, &out)
	if err != nil {
		return err
	}
	valid := out.Checks["customerDir"] && out.Checks["mountMarked"]
	if builder {
		valid = valid && out.ConfigTransferMode == configured && out.Checks["configuredBuilderOverlay"] && out.Checks["workspaceGit"] && out.Checks["gitRemote"]
	} else {
		valid = valid && out.ConfigTransferMode == "" && out.Checks["coachWired"]
	}
	if !valid || !out.Ready || out.Slug != at.Slug || out.MigrationID != at.MigrationID {
		return errors.New("diskless verification did not match the imported owner")
	}
	return nil
}
