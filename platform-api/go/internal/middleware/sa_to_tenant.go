package middleware

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	gatewaySAPrefix        = "octogee-gw-"
	retiredGatewaySAPrefix = "octogee-gateway-"
	sharedGatewaySAName    = "octogee-gateway"
	defaultProductAPISA    = "octogee-product-api"
)

var PlatformActors = []string{
	"glm-controller",
	"octogee-api",
	"artifact-worker",
	"cron",
	"llm-broker",
	"npm-cache-proxy",
	"product-api",
}

type BoundTenant struct {
	Kind                string `json:"kind"`
	GatewayID           string `json:"gatewayId,omitempty"`
	OwnerUID            string `json:"ownerUid,omitempty"`
	SAName              string `json:"saName,omitempty"`
	PodName             string `json:"podName,omitempty"`
	PodUID              string `json:"podUid,omitempty"`
	FinalHomeCheckpoint bool   `json:"finalHomeCheckpoint,omitempty"`
	Actor               string `json:"actor,omitempty"`
}

type boundTenantCtxKey struct{}

func WithBoundTenant(ctx context.Context, tenant BoundTenant) context.Context {
	return context.WithValue(ctx, boundTenantCtxKey{}, tenant)
}

func BoundTenantFromContext(ctx context.Context) (BoundTenant, bool) {
	if ctx == nil {
		return BoundTenant{}, false
	}
	t, ok := ctx.Value(boundTenantCtxKey{}).(BoundTenant)
	return t, ok
}

type TenantBindingResult string

const (
	BindingOK            TenantBindingResult = "ok"
	BindingOKPlatform    TenantBindingResult = "ok_platform"
	BindingSharedGateway TenantBindingResult = "shared_gateway"
	BindingNSMismatch    TenantBindingResult = "ns_mismatch"
	BindingUnknownTenant TenantBindingResult = "unknown_tenant"
	BindingMalformedSA   TenantBindingResult = "malformed_sa"
	BindingUnknownSA     TenantBindingResult = "unknown_sa"
)

type SaToTenantResult struct {
	Attached bool
	Tenant   BoundTenant
	Result   TenantBindingResult
	Retiring bool
}

type ServiceAccountIdentity struct {
	Namespace string
	SAName    string
	PodUID    string
}

type TenantStateReader interface {
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	FindGatewayRootByServiceAccountName(ctx context.Context, saName string) (*platformstate.GatewayRoot, error)
	GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error)
	FindVMRuntimeByInstanceID(ctx context.Context, instanceID string) (gatewayID string, vmHome map[string]any, err error)
}

func isDNSLabel(value string) bool {
	if len(value) < 1 || len(value) > 63 {
		return false
	}
	if value[0] == '-' || value[len(value)-1] == '-' {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || c == '-') {
			return false
		}
	}
	return true
}

func GatewayVmPodName(gatewayID, instanceID string) string {
	return "octogee-gateway-" + gatewayID + "-vm-" + instanceID
}

func EffectiveGatewayServiceAccountName(root *platformstate.GatewayRoot, gatewayID string) string {
	if root != nil && root.ServiceAccountName != nil && strings.TrimSpace(*root.ServiceAccountName) != "" {
		return strings.TrimSpace(*root.ServiceAccountName)
	}
	if root != nil && root.ServiceAccount != nil {
		if name, _ := root.ServiceAccount["name"].(string); strings.TrimSpace(name) != "" {
			return strings.TrimSpace(name)
		}
	}
	return gatewaySAPrefix + gatewayID
}

func platformActorFromSA(saName string) string {
	switch saName {
	case "octogee-glm-controller":
		return "glm-controller"
	case "octogee-api":
		return "octogee-api"
	case "octogee-artifact-worker":
		return "artifact-worker"
	case "octogee-cron":
		return "cron"
	case "llm-broker":
		return "llm-broker"
	case "octogee-npm-cache-proxy":
		return "npm-cache-proxy"
	}
	productSA := strings.TrimSpace(os.Getenv("PRODUCT_API_SERVICE_ACCOUNT"))
	if productSA == "" {
		productSA = defaultProductAPISA
	}
	if saName == productSA {
		return "product-api"
	}
	return ""
}

func gatewayIdentityAdmitted(root *platformstate.GatewayRoot, podUID string) bool {
	if root == nil {
		return false
	}
	if root.DesiredStatus != "retired" {
		return true
	}
	if root.RetirementClaim == nil || podUID == "" {
		return false
	}
	phase, _ := root.RetirementClaim["phase"].(string)
	return phase == "claimed"
}

func HomeCheckpointOutstanding(vmHome map[string]any) bool {
	if vmHome == nil {
		return false
	}
	reqAt, hasReq := asFloat64(vmHome["checkpointRequestedAt"])
	if !hasReq || reqAt <= 0 {
		return false
	}
	lastCP, _ := vmHome["lastCheckpoint"].(map[string]any)
	if lastCP == nil {
		return true
	}
	compAt, hasComp := asFloat64(lastCP["completedAt"])
	if !hasComp {
		return true
	}
	ackAt, hasAck := asFloat64(vmHome["checkpointAcknowledgedAt"])
	return compAt < reqAt || !hasAck || ackAt < reqAt
}

func asFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	default:
		return 0, false
	}
}

func attachGatewayTenant(gatewayID string, ownerUID *string, finalHomeCheckpoint, retiring bool) SaToTenantResult {
	uid := ""
	if ownerUID != nil {
		uid = *ownerUID
	}
	return SaToTenantResult{
		Attached: true,
		Result:   BindingOK,
		Retiring: retiring,
		Tenant: BoundTenant{
			Kind:                "gateway",
			GatewayID:           gatewayID,
			OwnerUID:            uid,
			FinalHomeCheckpoint: finalHomeCheckpoint,
		},
	}
}

func MapComputeInstanceToTenant(ctx context.Context, store TenantStateReader, instanceID string) (SaToTenantResult, error) {
	if instanceID == "" {
		return SaToTenantResult{Result: BindingMalformedSA}, nil
	}
	gatewayID, vmHome, err := store.FindVMRuntimeByInstanceID(ctx, instanceID)
	if err != nil {
		return SaToTenantResult{}, err
	}
	if gatewayID == "" {
		return SaToTenantResult{Result: BindingUnknownTenant}, nil
	}
	root, err := store.GetGatewayRoot(ctx, gatewayID)
	if err != nil {
		return SaToTenantResult{}, err
	}
	if root == nil {
		return SaToTenantResult{Result: BindingUnknownTenant}, nil
	}
	if root.DesiredStatus == "retired" {
		if !HomeCheckpointOutstanding(vmHome) {
			return SaToTenantResult{Result: BindingUnknownTenant}, nil
		}
		return attachGatewayTenant(gatewayID, root.OwnerUID, true, false), nil
	}
	return attachGatewayTenant(gatewayID, root.OwnerUID, false, false), nil
}

func MapSAToTenant(ctx context.Context, store TenantStateReader, id ServiceAccountIdentity, expectedNamespace string) (SaToTenantResult, error) {
	return MapSAToTenantWithGatewayNamespace(ctx, store, id, expectedNamespace, "")
}

func MapSAToTenantWithGatewayNamespace(ctx context.Context, store TenantStateReader, id ServiceAccountIdentity, expectedNamespace, gatewayNamespace string) (SaToTenantResult, error) {
	if expectedNamespace == "" {
		expectedNamespace = "octogee"
	}
	gatewayNamespace = strings.TrimSpace(gatewayNamespace)
	inControlPlaneNS := id.Namespace == expectedNamespace
	inGatewayNS := gatewayNamespace != "" && id.Namespace == gatewayNamespace
	if !inControlPlaneNS && !inGatewayNS {
		return SaToTenantResult{Result: BindingNSMismatch}, nil
	}
	if id.SAName == sharedGatewaySAName {
		return SaToTenantResult{Result: BindingSharedGateway}, nil
	}
	if actor := platformActorFromSA(id.SAName); actor != "" {
		if !inControlPlaneNS {
			return SaToTenantResult{Result: BindingNSMismatch}, nil
		}
		return SaToTenantResult{
			Attached: true,
			Result:   BindingOKPlatform,
			Tenant:   BoundTenant{Kind: "platform", Actor: actor},
		}, nil
	}
	if strings.HasPrefix(id.SAName, gatewaySAPrefix) {
		suffix := strings.TrimPrefix(id.SAName, gatewaySAPrefix)
		if !isDNSLabel(suffix) {
			return SaToTenantResult{Result: BindingMalformedSA}, nil
		}
		root, err := store.GetGatewayRoot(ctx, suffix)
		if err != nil {
			return SaToTenantResult{}, err
		}
		if !gatewayIdentityAdmitted(root, id.PodUID) {
			return SaToTenantResult{Result: BindingUnknownTenant}, nil
		}
		if EffectiveGatewayServiceAccountName(root, suffix) != id.SAName {
			return SaToTenantResult{Result: BindingUnknownTenant}, nil
		}
		return attachGatewayTenant(suffix, root.OwnerUID, false, root.DesiredStatus == "retired"), nil
	}
	if strings.HasPrefix(id.SAName, retiredGatewaySAPrefix) {
		return SaToTenantResult{Result: BindingUnknownSA}, nil
	}
	if !isDNSLabel(id.SAName) {
		return SaToTenantResult{Result: BindingUnknownSA}, nil
	}
	root, err := store.FindGatewayRootByServiceAccountName(ctx, id.SAName)
	if err != nil {
		var dup *platformstate.DuplicateRecordError
		if errors.As(err, &dup) {
			return SaToTenantResult{Result: BindingUnknownTenant}, nil
		}
		return SaToTenantResult{}, err
	}
	if !gatewayIdentityAdmitted(root, id.PodUID) {
		return SaToTenantResult{Result: BindingUnknownTenant}, nil
	}
	if EffectiveGatewayServiceAccountName(root, root.GatewayID) != id.SAName {
		return SaToTenantResult{Result: BindingUnknownTenant}, nil
	}
	return attachGatewayTenant(root.GatewayID, root.OwnerUID, false, root.DesiredStatus == "retired"), nil
}

func MapReviewToTenant(ctx context.Context, store TenantStateReader, review ExtendedReviewResult, expectedNamespace string) (SaToTenantResult, error) {
	return MapReviewToTenantWithGatewayNamespace(ctx, store, review, expectedNamespace, "")
}

func MapReviewToTenantWithGatewayNamespace(ctx context.Context, store TenantStateReader, review ExtendedReviewResult, expectedNamespace, gatewayNamespace string) (SaToTenantResult, error) {
	if expectedNamespace == "" {
		expectedNamespace = "octogee"
	}
	if review.ComputeInstance != nil {
		if review.Namespace != expectedNamespace {
			return SaToTenantResult{Result: BindingNSMismatch}, nil
		}
		return MapComputeInstanceToTenant(ctx, store, review.ComputeInstance.InstanceID)
	}
	return MapSAToTenantWithGatewayNamespace(ctx, store, ServiceAccountIdentity{
		Namespace: review.Namespace,
		SAName:    review.SAName,
		PodUID:    review.PodUID,
	}, expectedNamespace, gatewayNamespace)
}
