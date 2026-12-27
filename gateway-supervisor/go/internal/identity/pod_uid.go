package identity

import (
	"os"
	"strings"
)

const DefaultPodUIDFile = "/var/run/octogee/pod-info/uid"

// CurrentPodUID reads the current pod UID from the Downward API file configured
// by OCTOGEE_POD_UID_FILE (when present and non-empty), falling back to the
// POD_UID environment variable. Reading the mounted file ensures a restored Pod
// Snapshot observes the new Pod UID rather than a frozen env var.
func CurrentPodUID(lookup func(string) string) string {
	if lookup == nil {
		lookup = os.Getenv
	}
	path := strings.TrimSpace(lookup("OCTOGEE_POD_UID_FILE"))
	if path == "" {
		path = DefaultPodUIDFile
	}
	if raw, err := os.ReadFile(path); err == nil {
		if uid := strings.TrimSpace(string(raw)); uid != "" {
			return uid
		}
	}
	return strings.TrimSpace(lookup("POD_UID"))
}
