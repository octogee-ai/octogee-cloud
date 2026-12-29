// Package operator selects an active deployment and checks its database binding.
package operator

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type Deployment struct{ ID, Environment, Project, KubeContext, Namespace string }

func SelectDeployment(env string) (Deployment, error) {
	file := os.Getenv("OCTOGEE_DEPLOYMENT_TARGETS")
	if file == "" {
		file = "../../../product/shared/deployment-targets.json"
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return Deployment{}, err
	}
	var doc struct {
		SchemaVersion int
		ActiveTargets map[string]string
		Targets       map[string]struct {
			Environment, Lifecycle, ClusterProjectID, Namespace, FirebaseProjectID, KubeContext, Region, ClusterName string
		}
	}
	if err = json.Unmarshal(raw, &doc); err != nil {
		return Deployment{}, err
	}
	id := doc.ActiveTargets[env]
	t := doc.Targets[id]
	if doc.SchemaVersion != 1 || id == "" || t.Environment != env || t.Lifecycle != "active" || t.ClusterProjectID == "" || t.Namespace == "" {
		return Deployment{}, errors.New("deployment target is missing or inactive")
	}
	for other, key := range doc.ActiveTargets {
		if other == env {
			continue
		}
		o := doc.Targets[key]
		if o.Environment != other || o.Lifecycle != "active" || t.ClusterProjectID == o.ClusterProjectID && t.Namespace == o.Namespace || t.FirebaseProjectID != "" && t.FirebaseProjectID == o.FirebaseProjectID {
			return Deployment{}, errors.New("deployment targets must be isolated")
		}
	}
	if pinned := os.Getenv("DEPLOYMENT_TARGET_ID"); pinned != "" && pinned != id {
		return Deployment{}, errors.New("deployment target differs from selected environment")
	}
	kubeContext := t.KubeContext
	if kubeContext == "" && t.Region != "" && t.ClusterName != "" {
		kubeContext = "gke_" + t.ClusterProjectID + "_" + t.Region + "_" + t.ClusterName
	}
	return Deployment{ID: id, Environment: env, Project: t.ClusterProjectID, KubeContext: kubeContext, Namespace: t.Namespace}, nil
}

func (target Deployment) Open(ctx context.Context) (*platformstate.Store, error) {
	db := map[string]string{}
	for _, pair := range os.Environ() {
		if strings.HasPrefix(pair, "PLATFORM_DB_") {
			key, value, _ := strings.Cut(pair, "=")
			db[key] = value
		}
	}
	if db["PLATFORM_DB_HOST"] == "" {
		return nil, errors.New("run through with-platform-state with the matching environment")
	}
	settings, err := platformstate.SettingsFromEnv(db)
	if err != nil {
		return nil, err
	}
	pool, err := platformstate.NewPool(ctx, settings, "octogee-operator")
	if err != nil {
		return nil, err
	}

	if err = platformstate.AssertDeploymentTarget(ctx, pool, target.ID, platformstate.DefaultSchema); err != nil {
		pool.Close()
		return nil, err
	}
	return platformstate.NewStore(platformstate.StoreOptions{Pool: pool}), nil
}
