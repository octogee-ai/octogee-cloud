package deploymenttarget

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
)

type object = map[string]any

var (
	platformFields = []string{"clusterName", "namespace", "siteOrigin", "appOrigin", "apiOrigin", "gitOrigin", "mattermostOrigin", "gatewayValuesFile"}
	hostedFields   = []string{"secretNameSuffix", "clusterProjectId", "firebaseProjectId", "hostingProjectId", "customerHostingProjectId", "region", "previewOrigin", "pinEnvironment"}
	hostedMarkers  = []string{"clusterProjectId", "firebaseProjectId", "hostingProjectId", "customerHostingProjectId", "artifactRegistry", "cloudSql", "kms", "storage", "ingress"}
	ingressFields  = []string{"edgeStaticIpName", "mattermostStaticIpName", "giteaStaticIpName", "previewStaticIpName"}
	hostedSections = []struct {
		name   string
		fields []string
	}{
		{"artifactRegistry", []string{"projectId", "location", "repository"}},
		{"cloudSql", []string{"projectId", "region", "instance", "mattermostPasswordSecret", "giteaPasswordSecret", "connectionNameSecret", "platformStateInstance", "agentStoreDatabase"}},
		{"kms", []string{"projectId", "location", "keyRing", "key"}},
		{"storage", []string{"projectId", "location"}},
		{"ingress", ingressFields},
	}
	boundaryFields = []string{"controlPlaneCidr", "privateServicesCidr"}
	projectID      = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
)

func record(value any, label string) (object, error) {
	if o, ok := value.(object); ok {
		return o, nil
	}
	return nil, fmt.Errorf("%s must be an object", label)
}

func requireStrings(value object, label string, fields ...string) error {
	for _, name := range fields {
		if s, _ := value[name].(string); s == "" {
			return fmt.Errorf("%s.%s must be a non-empty string", label, name)
		}
	}
	return nil
}

// Struct decoding matches names without regard to case, so only exact names may reach it.
func knownFields(target object) object {
	only := func(value object, names ...string) object {
		out := object{}
		for _, name := range names {
			if v, set := value[name]; set {
				out[name] = v
			}
		}
		return out
	}
	fields := only(target, slices.Concat(platformFields, hostedFields, []string{"environment", "lifecycle", "kubeContext", "promotionSourceTargetId", "projectRunnerApiServerEgressCidrs"})...)
	section := func(name string, names ...string) {
		if value, ok := target[name].(object); ok {
			fields[name] = only(value, names...)
		}
	}
	for _, s := range hostedSections {
		section(s.name, append(slices.Clone(s.fields), "pointInTimeRecoveryEnabled")...)
	}
	section("networkBoundary", boundaryFields...)
	return fields
}

func validate(document any) error {
	manifest, err := record(document, "deployment targets manifest")
	if err != nil {
		return err
	}
	if manifest["schemaVersion"] != float64(1) {
		return errors.New("deployment targets manifest.schemaVersion must be 1")
	}
	active, err := record(manifest["activeTargets"], "deployment targets manifest.activeTargets")
	if err != nil {
		return err
	}
	entries, err := record(manifest["targets"], "deployment targets manifest.targets")
	if err != nil {
		return err
	}
	targets, hosted := map[string]object{}, map[string]object{}
	for _, id := range slices.Sorted(maps.Keys(entries)) {
		if id == "" {
			return errors.New("deployment targets manifest.targets has a target without a name")
		}
		target, err := record(entries[id], "deployment target "+id)
		if err != nil {
			return err
		}
		targets[id] = target
		isHosted, err := validateTarget(id, target)
		if err != nil {
			return err
		}
		if isHosted {
			hosted[id] = target
		}
	}
	for _, check := range []func() error{
		func() error { return validateActive(active, targets) },
		func() error { return validateIsolation(active, targets) },
		func() error { return validatePromotionSources(hosted) },
		func() error { return validateIngress(hosted) },
		func() error { return validateCustomerHosting(hosted) },
	} {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

func validateTarget(id string, target object) (bool, error) {
	label := "deployment target " + id
	if err := requireStrings(target, label, "environment", "lifecycle"); err != nil {
		return false, err
	}
	if !slices.Contains([]any{"active", "candidate", "frozen"}, target["lifecycle"]) {
		return false, fmt.Errorf("%s.lifecycle is invalid: %s", label, target["lifecycle"])
	}
	fields := slices.Clone(platformFields)
	for _, optional := range []string{"kubeContext", "pinEnvironment"} {
		if _, set := target[optional]; set {
			fields = append(fields, optional)
		}
	}
	if err := requireStrings(target, label, fields...); err != nil {
		return false, err
	}
	_, promotes := target["promotionSourceTargetId"]
	if !slices.ContainsFunc(hostedMarkers, func(name string) bool { _, set := target[name]; return set }) {
		if promotes {
			return false, fmt.Errorf("%s.promotionSourceTargetId requires hosted release settings", label)
		}
		return false, nil
	}
	if err := validateHosted(label, target); err != nil {
		return false, err
	}
	if target["environment"] == "prod" {
		return true, requireStrings(target, label, "promotionSourceTargetId")
	}
	if promotes {
		return false, fmt.Errorf("%s.promotionSourceTargetId is only valid for prod", label)
	}
	return true, nil
}

func validateHosted(label string, target object) error {
	if err := requireStrings(target, label, hostedFields...); err != nil {
		return err
	}
	if !hostCIDRs(target["projectRunnerApiServerEgressCidrs"]) {
		return fmt.Errorf("%s.projectRunnerApiServerEgressCidrs must contain unique canonical IPv4 /32 CIDRs", label)
	}
	for _, section := range hostedSections {
		value, err := record(target[section.name], label+"."+section.name)
		if err != nil {
			return err
		}
		if err := requireStrings(value, label+"."+section.name, section.fields...); err != nil {
			return err
		}
	}
	if _, ok := target["cloudSql"].(object)["pointInTimeRecoveryEnabled"].(bool); !ok {
		return fmt.Errorf("%s.cloudSql.pointInTimeRecoveryEnabled must be a boolean", label)
	}
	if boundary, set := target["networkBoundary"]; set {
		value, err := record(boundary, label+".networkBoundary")
		if err != nil {
			return err
		}
		return requireStrings(value, label+".networkBoundary", boundaryFields...)
	}
	return nil
}

func hostCIDRs(value any) bool {
	list, _ := value.([]any)
	seen := map[string]bool{}
	for _, item := range list {
		text, _ := item.(string)
		prefix, err := netip.ParsePrefix(text)
		if err != nil || !prefix.Addr().Is4() || prefix.Bits() != 32 || prefix.Addr().IsUnspecified() || prefix.String() != text || seen[text] {
			return false
		}
		seen[text] = true
	}
	return len(list) > 0
}

func validateActive(active object, targets map[string]object) error {
	for _, environment := range slices.Sorted(maps.Keys(active)) {
		if err := requireStrings(active, "deployment targets manifest.activeTargets", environment); err != nil {
			return err
		}
		id := active[environment].(string)
		target := targets[id]
		switch {
		case target == nil:
			return fmt.Errorf("Active deployment target does not exist: %s", id)
		case target["environment"] != environment:
			return fmt.Errorf("Active deployment target %s belongs to %s", id, target["environment"])
		case target["lifecycle"] != "active":
			return fmt.Errorf("Active deployment target %s must be active", id)
		}
	}
	return nil
}

func validateIsolation(active object, targets map[string]object) error {
	environments := slices.Sorted(maps.Keys(active))
	for i, first := range environments {
		a := targets[active[first].(string)]
		for _, second := range environments[i+1:] {
			b := targets[active[second].(string)]
			if a["firebaseProjectId"] != nil && a["firebaseProjectId"] == b["firebaseProjectId"] {
				return fmt.Errorf("active deployment targets for %s and %s share Firebase project %s", first, second, a["firebaseProjectId"])
			}
			if a["clusterProjectId"] != nil && a["clusterProjectId"] == b["clusterProjectId"] && a["namespace"] == b["namespace"] {
				return fmt.Errorf("active deployment targets for %s and %s share cluster namespace %s/%s", first, second, a["clusterProjectId"], a["namespace"])
			}
		}
	}
	return nil
}

func validatePromotionSources(targets map[string]object) error {
	for _, id := range slices.Sorted(maps.Keys(targets)) {
		if targets[id]["environment"] != "prod" {
			continue
		}
		source := targets[id]["promotionSourceTargetId"].(string)
		if targets[source] == nil {
			return fmt.Errorf("deployment target %s.promotionSourceTargetId does not exist: %s", id, source)
		}
		if targets[source]["environment"] != "test" {
			return fmt.Errorf("deployment target %s.promotionSourceTargetId must belong to test", id)
		}
	}
	return nil
}

func validateIngress(targets map[string]object) error {
	type owner struct{ target, field string }
	owners := map[[2]string]owner{}
	for _, id := range slices.Sorted(maps.Keys(targets)) {
		project, ingress := targets[id]["clusterProjectId"].(string), targets[id]["ingress"].(object)
		distinct := map[string]bool{}
		for _, name := range ingressFields {
			identity := ingress[name].(string)
			distinct[identity] = true
			key := [2]string{project, identity}
			if used, taken := owners[key]; taken && used.target != id {
				return fmt.Errorf("deployment target %s ingress identity %s is already used by %s.%s", id, identity, used.target, used.field)
			} else if !taken {
				owners[key] = owner{id, name}
			}
		}
		if len(distinct) != 1 && len(distinct) != len(ingressFields) {
			return fmt.Errorf("deployment target %s ingress must use either four distinct identities or one shared edge identity", id)
		}
	}
	return nil
}

func validateCustomerHosting(targets map[string]object) error {
	reserved, owners := map[any]bool{}, map[string]string{}
	for _, target := range targets {
		for _, name := range []string{"firebaseProjectId", "hostingProjectId", "clusterProjectId"} {
			reserved[target[name]] = true
		}
	}
	for _, id := range slices.Sorted(maps.Keys(targets)) {
		project := targets[id]["customerHostingProjectId"].(string)
		label := "deployment target " + id + ".customerHostingProjectId"
		switch {
		case !projectID.MatchString(project):
			return errors.New(label + " is invalid")
		case reserved[project]:
			return errors.New(label + " must be isolated")
		case owners[project] != "":
			return errors.New(label + " is already used by " + owners[project])
		}
		owners[project] = id
	}
	return nil
}
