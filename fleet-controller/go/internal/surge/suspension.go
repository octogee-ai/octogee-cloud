package surge

import (
	"context"
	"errors"
)

// SuspensionProof identifies an eviction to confirm. It does not authorize
// a migration rollback, source retirement or agent store erasure.
type SuspensionProof struct {
	UID                 string `json:"uid"`
	DeletionID          string `json:"deletionId"`
	PodUID              string `json:"podUid"`
	RetiredMigrationID  string `json:"retiredMigrationId"`
	ReturnedMigrationID string `json:"returnedMigrationId"`
}

func (c *SurgeRuntimeClient) ConfirmSharedEviction(ctx context.Context, pod SurgePod, gateway, operation, slug string, proof SuspensionProof) error {
	if proof.UID == "" || proof.DeletionID == "" || proof.PodUID == "" || proof.PodUID != pod.UID || proof.RetiredMigrationID == "" || proof.ReturnedMigrationID == "" || proof.RetiredMigrationID == proof.ReturnedMigrationID {
		return errors.New("invalid Shared eviction scope")
	}
	var out struct {
		MigrationID, Slug string
		Unmounted         *bool
		Suspension        *SuspensionProof
	}
	status, err := c.signedPost(ctx, pod, gateway, "/unmount/"+gateway, operation, map[string]any{"migrationId": operation, "slug": slug, "suspension": proof}, &out)
	if err != nil {
		return err
	}
	if status != 200 || out.MigrationID != operation || out.Slug != slug || out.Unmounted == nil || *out.Unmounted || out.Suspension == nil || *out.Suspension != proof {
		return errors.New("Shared eviction not confirmed")
	}
	return nil
}
