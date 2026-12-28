// Package deploymenttarget reads and checks the registry of installs the platform can target.
package deploymenttarget

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

const RegistryEnv = "OCTOGEE_DEPLOYMENT_TARGETS"

type Target struct {
	ID                                string `json:"-"`
	Environment                       string
	Lifecycle                         string
	PromotionSourceTargetID           string
	ClusterName                       string
	KubeContext                       string
	Namespace                         string
	SiteOrigin                        string
	AppOrigin                         string
	APIOrigin                         string
	GitOrigin                         string
	MattermostOrigin                  string
	PreviewOrigin                     string
	GatewayValuesFile                 string
	PinEnvironment                    string
	SecretNameSuffix                  string
	ClusterProjectID                  string
	FirebaseProjectID                 string
	HostingProjectID                  string
	CustomerHostingProjectID          string
	Region                            string
	ProjectRunnerAPIServerEgressCIDRs []string
	ArtifactRegistry                  struct{ ProjectID, Location, Repository string }
	CloudSQL                          struct {
		ProjectID, Region, Instance                                         string
		MattermostPasswordSecret, GiteaPasswordSecret, ConnectionNameSecret string
		PlatformStateInstance, AgentStoreDatabase                           string
		PointInTimeRecoveryEnabled                                          bool
	}
	KMS             struct{ ProjectID, Location, KeyRing, Key string }
	Storage         struct{ ProjectID, Location string }
	Ingress         struct{ EdgeStaticIPName, MattermostStaticIPName, GiteaStaticIPName, PreviewStaticIPName string }
	NetworkBoundary *struct{ ControlPlaneCIDR, PrivateServicesCIDR string }
}

type Registry struct {
	ActiveTargets map[string]string
	Targets       map[string]*Target
}

func Load(path string) (*Registry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("deployment targets manifest is not readable at %s (set %s to its location): %w", path, RegistryEnv, err)
	}
	var document any
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, fmt.Errorf("deployment targets manifest at %s is not valid JSON: %w", path, err)
	}
	if err := validate(document); err != nil {
		return nil, err
	}
	manifest := document.(object)
	registry := &Registry{ActiveTargets: map[string]string{}, Targets: map[string]*Target{}}
	for environment, id := range manifest["activeTargets"].(object) {
		registry.ActiveTargets[environment] = id.(string)
	}
	for id, entry := range manifest["targets"].(object) {
		target := &Target{}
		canonical, err := json.Marshal(knownFields(entry.(object)))
		if err == nil {
			err = json.Unmarshal(canonical, target)
		}
		if err != nil {
			return nil, fmt.Errorf("deployment target %s: %w", id, err)
		}
		target.ID = id
		if target.Hosted() {
			target.KubeContext = "gke_" + target.ClusterProjectID + "_" + target.Region + "_" + target.ClusterName
		}
		registry.Targets[id] = target
	}
	return registry, nil
}

func (r *Registry) Active(environment string) (*Target, error) {
	id, active := r.ActiveTargets[environment]
	target := r.Targets[id]
	if !active || target == nil {
		return nil, fmt.Errorf("Unknown deployment environment: %s", environment)
	}
	return target, nil
}

func (r *Registry) Target(id string) (*Target, error) {
	target := r.Targets[id]
	if target == nil {
		return nil, fmt.Errorf("Unknown deployment target: %s", id)
	}
	return target, nil
}

func (t *Target) Hosted() bool { return t.ClusterProjectID != "" }

func (t *Target) ArtifactRepository() string {
	a := t.ArtifactRegistry
	return a.Location + "-docker.pkg.dev/" + a.ProjectID + "/" + a.Repository
}

func (t *Target) CloudSQLConnection() string {
	return t.CloudSQL.ProjectID + ":" + t.CloudSQL.Region + ":" + t.CloudSQL.Instance
}

func (t *Target) KMSKeyName() string {
	k := t.KMS
	return "projects/" + k.ProjectID + "/locations/" + k.Location + "/keyRings/" + k.KeyRing + "/cryptoKeys/" + k.Key
}

type field struct {
	name, value string
	hosted      bool
}

func (t *Target) fields() []field {
	sql := t.CloudSQL
	enforce, controlPlane, privateServices := "false", "", ""
	if b := t.NetworkBoundary; b != nil {
		enforce, controlPlane, privateServices = "true", b.ControlPlaneCIDR, b.PrivateServicesCIDR
	}
	return []field{
		{"environment", t.Environment, false},
		{"target_id", t.ID, false},
		{"lifecycle", t.Lifecycle, false},
		{"secret_name_suffix", t.SecretNameSuffix, true},
		{"cluster_project_id", t.ClusterProjectID, true},
		{"firebase_project_id", t.FirebaseProjectID, true},
		{"hosting_project_id", t.HostingProjectID, true},
		{"customer_hosting_project_id", t.CustomerHostingProjectID, true},
		{"region", t.Region, true},
		{"cluster_name", t.ClusterName, false},
		{"kube_context", t.KubeContext, t.KubeContext == ""},
		{"namespace", t.Namespace, false},
		{"artifact_registry_project_id", t.ArtifactRegistry.ProjectID, true},
		{"artifact_registry_location", t.ArtifactRegistry.Location, true},
		{"artifact_registry_name", t.ArtifactRegistry.Repository, true},
		{"artifact_registry_repository", t.ArtifactRepository(), true},
		{"cloud_sql_project_id", sql.ProjectID, true},
		{"cloud_sql_region", sql.Region, true},
		{"cloud_sql_instance_name", sql.Instance, true},
		{"cloud_sql_connection_name", t.CloudSQLConnection(), true},
		{"cloud_sql_mattermost_password_secret_name", sql.MattermostPasswordSecret, true},
		{"cloud_sql_gitea_password_secret_name", sql.GiteaPasswordSecret, true},
		{"cloud_sql_connection_name_secret_name", sql.ConnectionNameSecret, true},
		{"cloud_sql_point_in_time_recovery_enabled", fmt.Sprint(sql.PointInTimeRecoveryEnabled), true},
		{"cloud_sql_platform_state_instance_name", sql.PlatformStateInstance, true},
		{"cloud_sql_agent_store_database_name", sql.AgentStoreDatabase, true},
		{"kms_project_id", t.KMS.ProjectID, true},
		{"kms_location", t.KMS.Location, true},
		{"kms_key_name", t.KMSKeyName(), true},
		{"storage_project_id", t.Storage.ProjectID, true},
		{"storage_location", t.Storage.Location, true},
		{"site_origin", t.SiteOrigin, false},
		{"app_origin", t.AppOrigin, false},
		{"api_origin", t.APIOrigin, false},
		{"git_origin", t.GitOrigin, false},
		{"mattermost_origin", t.MattermostOrigin, false},
		{"preview_origin", t.PreviewOrigin, true},
		{"gateway_values_file", t.GatewayValuesFile, false},
		{"pin_environment", t.PinEnvironment, t.PinEnvironment == ""},
		{"network_policy_enforce_default_deny", enforce, false},
		{"network_policy_control_plane_cidr", controlPlane, false},
		{"network_policy_private_services_cidr", privateServices, false},
	}
}

// Output renders the target as key=value lines (github) or one JSON object (json).
// Fields only a hosted target has are left out for any other target.
func (t *Target) Output(format string) (string, error) {
	var out []string
	for _, f := range t.fields() {
		if f.hosted && !t.Hosted() {
			continue
		}
		if format == "json" {
			out = append(out, quoted(f.name)+":"+quoted(f.value))
			continue
		}
		if strings.ContainsAny(f.value, "\r\n") {
			return "", fmt.Errorf("Deployment target output %s contains a newline", f.name)
		}
		out = append(out, f.name+"="+f.value+"\n")
	}
	if format == "json" {
		return "{" + strings.Join(out, ",") + "}", nil
	}
	return strings.Join(out, ""), nil
}

func quoted(value any) string {
	var b strings.Builder
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		panic(err)
	}
	return strings.TrimSuffix(b.String(), "\n")
}
