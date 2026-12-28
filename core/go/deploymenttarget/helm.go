package deploymenttarget

import (
	"fmt"
	"strings"
)

// HelmValues renders the chart values that depend on one hosted target.
func (t *Target) HelmValues() (string, error) {
	if !t.Hosted() {
		return "", fmt.Errorf("Deployment target %s has no hosted deployment settings", t.ID)
	}
	registry, project := t.ArtifactRepository(), t.FirebaseProjectID
	account := func(name string) string { return name + "@" + project + ".iam.gserviceaccount.com" }
	mattermost := "http://mattermost." + t.Namespace + ".svc.cluster.local:8065"
	iap := "iap-oauth-credentials"
	if t.Region == "us-west1" {
		iap = ""
	}
	var b strings.Builder
	line := func(indent int, key string, value ...any) {
		b.WriteString(strings.Repeat("  ", indent) + key + ":")
		if len(value) > 0 {
			b.WriteString(" " + quoted(value[0]))
		}
		b.WriteByte('\n')
	}
	line(0, "global")
	line(1, "deploymentTargetId", t.ID)
	line(1, "deploymentProjectId", project)
	line(1, "customerHostingProjectId", t.CustomerHostingProjectID)
	line(0, "projectRunner")
	line(1, "apiServerEgressCidrs", t.ProjectRunnerAPIServerEgressCIDRs)
	if boundary := t.NetworkBoundary; boundary != nil {
		line(0, "networkPolicy")
		line(1, "enforceDefaultDeny", true)
		line(1, "controlPlaneCidr", boundary.ControlPlaneCIDR)
		line(1, "privateServicesCidr", boundary.PrivateServicesCIDR)
	}
	line(0, "cloud-sql-proxy")
	line(1, "connectionName", t.CloudSQLConnection())
	line(0, "edgeIngress")
	line(1, "staticIpName", t.Ingress.EdgeStaticIPName)
	line(0, "gateway-edge")
	line(1, "ingress")
	line(2, "staticIpName", t.Ingress.EdgeStaticIPName)
	line(1, "image")
	line(2, "repository", registry+"/gateway-edge")
	line(0, "mattermost")
	line(1, "ingress")
	line(2, "staticIpName", t.Ingress.MattermostStaticIPName)
	line(2, "iap")
	line(3, "oauthClientCredentialsSecretName", iap)
	line(0, "gitea")
	line(1, "webIngress")
	line(2, "staticIpName", t.Ingress.GiteaStaticIPName)
	line(2, "iap")
	line(3, "oauthClientCredentialsSecretName", iap)
	line(0, "gatewayFleet")
	line(1, "previewIngress")
	line(2, "staticIpName", t.Ingress.PreviewStaticIPName)
	line(0, "octogee-api")
	line(1, "image")
	line(2, "repository", registry+"/octogee-api")
	line(1, "serviceAccount")
	line(2, "annotations")
	line(3, "iam.gke.io/gcp-service-account", account("octogee-api"))
	line(1, "gatewayServiceAccount", account("octogee-gateway"))
	line(1, "env")
	line(2, "MM_URL", mattermost)
	line(2, "MM_INTERNAL_URL", mattermost)
	line(2, "OCTOGEE_KMS_KEY_NAME", t.KMSKeyName())
	line(0, "llmBroker")
	line(1, "image")
	line(2, "repository", registry+"/llm-broker")
	line(1, "gcpServiceAccount", account("octogee-llm-broker"))
	line(0, "serviceAccount")
	line(1, "gcpServiceAccount", account("octogee-gateway"))
	line(0, "glm-controller")
	line(1, "image")
	line(2, "repository", registry+"/glm-controller")
	line(1, "gcpServiceAccount", account("octogee-glm-controller"))
	line(1, "kmsKeyName", t.KMSKeyName())
	line(1, "gatewayServiceAccount", account("octogee-gateway"))
	line(1, "workloadIdentityProject", t.ClusterProjectID)
	line(1, "platformRelease")
	line(2, "gatewayImageRepository", registry+"/octogee-gateway")
	line(2, "gatewayEdgeImageRepository", registry+"/gateway-edge")
	return b.String(), nil
}
