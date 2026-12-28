package openshellusage_test

import (
	"encoding/json/v2"
	"fmt"
	"testing"

	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func TestAuditReceiptMatchesPreUpgradeClaim(t *testing.T) {
	raw := []byte(`{"kind":"controller-placement-audit-v1","workerId":"node","bootId":"01234567-89ab-4def-8123-0123456789ab","tenantId":"tenant","builderId":"builder","placementId":"placement","workspaceId":"ws","epoch":1,"workloadId":"audit","sessionId":"first","fromMs":555,"toMs":555}`)
	var receipt usage.AuditReceipt
	if err := json.Unmarshal(raw, &receipt, json.RejectUnknownMembers(true)); err != nil || !receipt.Valid() {
		t.Fatal("same-millisecond completion lost", err)
	}
	digest, err := receipt.Runtime().Binding()
	if err != nil || fmt.Sprintf("%x", digest) != "85909c5a83dec1f541fda9d8f971b9600c3b2cefd1ba06123a26535b308a9349" {
		t.Fatal("lost the pre-upgrade assignment binding", err)
	}
	for _, mutate := range []func(*usage.AuditReceipt){
		func(a *usage.AuditReceipt) { a.Kind = "customer" },
		func(a *usage.AuditReceipt) { a.ToMS = a.FromMS - 1 },
		func(a *usage.AuditReceipt) { a.ToMS = a.FromMS + 3_001 },
		func(a *usage.AuditReceipt) { a.FromMS = 0 },
		func(a *usage.AuditReceipt) { a.SessionID = "" },
		func(a *usage.AuditReceipt) { a.Epoch = 0 },
		func(a *usage.AuditReceipt) { a.BootID = "unknown" },
	} {
		bad := receipt
		mutate(&bad)
		if bad.Valid() {
			t.Fatal("invalid audit receipt accepted", bad)
		}
	}
}
