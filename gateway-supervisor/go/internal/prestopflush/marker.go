package prestopflush

import (
	"os"
	"path/filepath"
	"strings"
)

type PreStopMarker struct {
	File  string
	PodID string
}

func PodPreStopMarker(openclawDir string, lookup func(string) string) PreStopMarker {
	if lookup == nil {
		lookup = os.Getenv
	}
	podID := strings.TrimSpace(lookup("POD_UID"))
	if podID == "" {
		host, _ := os.Hostname()
		podID = host
	}
	return PreStopMarker{
		File:  filepath.Join(openclawDir, "prestop-started"),
		PodID: podID,
	}
}

func MarkPreStopStarted(marker PreStopMarker) error {
	return os.WriteFile(marker.File, []byte(marker.PodID+"\n"), 0o600)
}
