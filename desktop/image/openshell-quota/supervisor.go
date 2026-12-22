package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
)

var imageIDPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// The root-only socket's sole client is the pinned driver. Validate its
// supervisor contract before moving the companion onto the private bridge.
// The workload itself must never have a network interface.
func routeSupervisor(req, host object, labels map[string]string, pin string) error {
	if raw, empty := isNullOrAbsent(req, "NetworkingConfig"); !empty {
		var cfg struct{ EndpointsConfig map[string]json.RawMessage }
		if json.Unmarshal(raw, &cfg) != nil || len(cfg.EndpointsConfig) != 0 {
			return errors.New("unexpected network attachment")
		}
	}
	var mode string
	if raw, empty := isNullOrAbsent(host, "NetworkMode"); !empty && json.Unmarshal(raw, &mode) != nil {
		return errors.New("invalid network mode")
	}
	if labels[roleKey] != "supervisor" {
		// The extractor and identity resolver omit the mode. Never let Docker
		// give either one the default bridge.
		if mode == "" && (labels[roleKey] == "" || labels[roleKey] == "identity") {
			host["NetworkMode"] = json.RawMessage(`"none"`)
			return nil
		}
		if mode != "none" {
			return errors.New("OpenShell workload and helpers require network none")
		}
		return nil
	}
	var image, user string
	var entrypoint, drop, add, security []string
	var readOnly bool
	if mode != "bridge" || labels[ownerKey] != "openshell" ||
		json.Unmarshal(req["Image"], &image) != nil || image != pin ||
		json.Unmarshal(req["User"], &user) != nil || user != "65534:65534" ||
		json.Unmarshal(req["Entrypoint"], &entrypoint) != nil || !slices.Equal(entrypoint, []string{"/openshell-supervisor"}) ||
		json.Unmarshal(host["ReadonlyRootfs"], &readOnly) != nil || !readOnly ||
		json.Unmarshal(host["CapDrop"], &drop) != nil || !slices.Equal(drop, []string{"ALL"}) ||
		json.Unmarshal(host["SecurityOpt"], &security) != nil || !slices.Contains(security, "no-new-privileges:true") {
		return errors.New("unexpected Docker supervisor configuration")
	}
	if raw, empty := isNullOrAbsent(host, "CapAdd"); !empty && (json.Unmarshal(raw, &add) != nil || len(add) != 0) {
		return errors.New("supervisor requires empty CapAdd")
	}
	host["NetworkMode"] = json.RawMessage(`"octo-supervisors"`)
	return nil
}
