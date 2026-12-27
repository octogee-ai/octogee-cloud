package sysconfig

import (
	"context"
	"errors"
	"strconv"
	"strings"
)

func PreflightDurableConfig(ctx context.Context, dir string, desired, baseline map[string]any, ids []string, includeDefaults bool, lookup func(string) string) ([]ConfigProjectionOmission, error) {
	return validateProjection(desired, baseline, ids, includeDefaults, func(config map[string]any) ([]string, error) {
		return privateValidation(ctx, dir, config, lookup, true)
	})
}
func validateProjection(desired, baseline map[string]any, ids []string, includeDefaults bool, validate func(map[string]any) ([]string, error)) ([]ConfigProjectionOmission, error) {
	fields, err := fieldsToProject(desired, baseline, ids, includeDefaults)
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		issues, err := validate(baseline)
		if err != nil {
			return nil, err
		}
		if len(issues) > 0 {
			return nil, errors.New("target rejected its config baseline")
		}
		return []ConfigProjectionOmission{}, nil
	}
	skipped := []ConfigProjectionOmission{}
	baselineChecked := false
	for len(fields) > 0 {
		candidate := cloneMap(baseline)
		byName := map[string]string{}
		for _, f := range fields {
			writeRosterField(candidate, f.path, f.value, true)
			byName[strings.Join(f.path, ".")] = f.reportPath
			path := ""
			for i, key := range f.path {
				if _, e := strconv.Atoi(key); e == nil {
					path += "[" + key + "]"
					continue
				}
				if i > 0 {
					path += "."
				}
				path += key
			}
			byName[path] = f.reportPath
		}
		issues, err := validate(candidate)
		if err != nil {
			return nil, err
		}
		if len(issues) == 0 {
			break
		}
		if !baselineChecked {
			baselineChecked = true
			baseIssues, err := validate(baseline)
			if err != nil {
				return nil, err
			}
			if len(baseIssues) > 0 {
				return nil, errors.New("target rejected its config baseline")
			}
		}
		rejected := map[string]bool{}
		for _, issue := range issues {
			path, ok := byName[issue]
			if !ok {
				return nil, errors.New("target rejected an unrelated config field")
			}
			rejected[path] = true
		}
		accepted := fields[:0]
		for _, f := range fields {
			if rejected[f.reportPath] {
				skipped = append(skipped, ConfigProjectionOmission{Path: f.reportPath, Reason: "target_rejected"})
			} else {
				accepted = append(accepted, f)
			}
		}
		fields = accepted
	}
	return skipped, nil
}
