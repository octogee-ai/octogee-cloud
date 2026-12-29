package main

import (
	"os"
	"testing"
	"time"
)

func TestUnpublishedCandidate(t *testing.T) {
	var c candidate
	if c.isolated() {
		t.Fatal("accepted an absent disposition")
	}
	off, on := false, true
	c = candidate{snapshot, &off, []string{}}
	if !c.isolated() {
		t.Fatal("rejected isolated snapshot")
	}
	c.Deployable = &on
	if c.isolated() {
		t.Fatal("allowed promotion")
	}
	c.Deployable = &off
	c.DefaultEnvironments = []string{"test"}
	if c.isolated() {
		t.Fatal("allowed default deployment")
	}
}

func TestProductEvidence(t *testing.T) {
	dir := os.Getenv("OCTOGEE_TEST_MATTERMOST_EVIDENCE")
	if dir == "" {
		dir = "../../../../../.github/evidence/mattermost"
		if _, err := os.Stat("../../../../../product"); os.IsNotExist(err) {
			t.Skip("Product supplies the evidence bundle")
		}
	}
	at := time.Date(2026, 7, 11, 17, 30, 0, 0, time.UTC)
	data, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = data.verify(at); err != nil {
		t.Fatal(err)
	}
	for label, mutate := range map[string]func(*bundle){
		"statement":    func(d *bundle) { d.statement = append(d.statement, '\n') },
		"image":        func(d *bundle) { d.Artifact.Platform.ManifestDigest = "different" },
		"revision":     func(d *bundle) { d.Provenance.SourceCommit = "different" },
		"archive":      func(d *bundle) { d.archive = append(d.archive, 0) },
		"raw report":   func(d *bundle) { d.VulnerabilityScan.RawReport.SHA256 = "different" },
		"unrecorded":   func(d *bundle) { d.VulnerabilityScan.Disposition.AcceptedFindings = nil },
		"critical":     func(d *bundle) { n := 1; d.VulnerabilityScan.CriticalCount = &n },
		"other target": func(d *bundle) { d.VulnerabilityScan.Findings = []finding{{findingID, "HIGH", []string{"a", "b"}}} },
	} {
		copy := data
		mutate(&copy)
		if err := copy.verify(at); err == nil {
			t.Errorf("accepted changed %s", label)
		}
	}
	if err := data.verify(data.VulnerabilityScan.Disposition.ExpiresAt); err == nil {
		t.Fatal("accepted expired evidence")
	}
}
