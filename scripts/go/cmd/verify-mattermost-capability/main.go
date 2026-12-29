// Command verify-mattermost-capability checks the unpublished candidate against
// the pinned registry statement and the Product checkout's recorded scan.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
	"unicode/utf8"
)

const (
	snapshot        = "unpublished-11.10-source-snapshot"
	repo            = "mattermostdevelopment/mattermost-team-edition"
	tag             = "cce485f"
	indexDigest     = "sha256:ae8c456735a4709deb473cbf37d246e02511ee47b8b6684fadc6980a61d9bfd3"
	image           = repo + ":" + tag + "@" + indexDigest
	manifest        = "sha256:72ed85c315007672567a6d2f4134f58e3bdd2a044f9f6aea2934d9371cba6c75"
	config          = "sha256:13bee4ba09d5a8db1676dd4125fe2fd3f9ed10a93c7a4be9da7d5cb6c5125575"
	revision        = "cce485f60598d8eada1c0afb50d29fa172163bd4"
	statementDigest = "sha256:2bade35578e5e5e4778138f8b6f14fe1de3bf3a3584f3aaae7c829d300cc69a4"
	findingID       = "CVE-2026-39822"
)

type candidate struct {
	ReleaseClass        string
	Deployable          *bool
	DefaultEnvironments []string
}

func (c candidate) isolated() bool {
	return c.ReleaseClass == snapshot && c.Deployable != nil && !*c.Deployable && c.DefaultEnvironments != nil && len(c.DefaultEnvironments) == 0
}

type finding struct {
	ID, Severity string
	Targets      []string
}
type bundle struct {
	statement, archive []byte
	Candidate          candidate
	Artifact           struct {
		Repository, Tag, IndexDigest string
		Platform                     struct{ OS, Architecture, ManifestDigest, ConfigDigest string }
	}
	Provenance        struct{ SourceCommit, StatementDigest, BuilderPlatform, SignatureDisposition string }
	VulnerabilityScan struct {
		Scanner, Version, ArtifactName string
		HighCount                      int
		CriticalCount                  *int
		RawReport                      struct {
			SHA256, GzipSHA256         string
			ByteLength, GzipByteLength int
		}
		Findings    []finding
		Disposition struct {
			Status, Rationale  string
			AcceptedFindings   []string
			ExpiresAt          time.Time
			SourceReachability struct {
				SourceCommit            string
				AffectedSymbolsObserved []string
			}
		}
	}
}

func load(dir string) (bundle, error) {
	var b bundle
	prefix := filepath.Join(dir, "mattermost-"+tag+"-")
	raw, err := os.ReadFile(prefix + "evidence.json")
	if err != nil {
		return b, err
	}
	if err = json.Unmarshal(raw, &b); err != nil {
		return b, err
	}
	if b.statement, err = os.ReadFile(prefix + "slsa.json"); err != nil {
		return b, err
	}
	b.archive, err = os.ReadFile(prefix + "trivy-0.71.1.json.gz")
	return b, err
}

func digest(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }

func (b bundle) verify(at time.Time) error {
	if !b.Candidate.isolated() {
		return errors.New("candidate must remain unpublished and non-deployable")
	}
	a, p := b.Artifact, b.Provenance
	if a.Repository != repo || a.Tag != tag || a.IndexDigest != indexDigest || a.Platform.OS != "linux" || a.Platform.Architecture != "amd64" || a.Platform.ManifestDigest != manifest || a.Platform.ConfigDigest != config {
		return errors.New("candidate differs from pinned linux/amd64 image")
	}
	// The digest pins the complete SLSA statement, including source, platform and subject.
	statement := bytes.TrimSuffix(b.statement, []byte("\n"))
	if len(statement) != 2058 || digest(statement) != statementDigest || p.StatementDigest != statementDigest || p.SourceCommit != revision || p.BuilderPlatform != "linux/amd64" || p.SignatureDisposition != "not-supplied" {
		return errors.New("provenance differs from the pinned registry statement")
	}
	scan := b.VulnerabilityScan
	if scan.Scanner != "trivy" || scan.Version != "0.71.1" || scan.ArtifactName != image || scan.CriticalCount == nil || *scan.CriticalCount != 0 || len(scan.Findings) != 1 {
		return errors.New("unexpected scan or critical findings")
	}
	raw := scan.RawReport
	if digest(b.archive) != raw.GzipSHA256 || len(b.archive) != raw.GzipByteLength {
		return errors.New("scan archive mismatch")
	}
	gz, err := gzip.NewReader(bytes.NewReader(b.archive))
	if err != nil {
		return err
	}
	defer gz.Close()
	report, err := io.ReadAll(io.LimitReader(gz, 16<<20))
	if err != nil {
		return err
	}
	if digest(report) != raw.SHA256 || len(report) != raw.ByteLength || len(report) >= 16<<20 {
		return errors.New("raw scan report mismatch")
	}
	if err = checkReport(report, scan.Findings[0], scan.HighCount); err != nil {
		return err
	}
	d := scan.Disposition
	reach := d.SourceReachability
	if d.Status != "accepted" || !slices.Equal(d.AcceptedFindings, []string{findingID}) || utf8.RuneCountInString(d.Rationale) < 200 || reach.SourceCommit != revision || reach.AffectedSymbolsObserved == nil || len(reach.AffectedSymbolsObserved) != 0 {
		return errors.New("expected explicit disposition and source reachability for the recorded finding")
	}
	if !at.Before(d.ExpiresAt) {
		return errors.New("Trivy accepted finding disposition is expired")
	}
	return nil
}

func checkReport(raw []byte, recorded finding, count int) error {
	var report struct {
		ArtifactName string
		Metadata     struct {
			ImageConfig struct{ Architecture string }
			RepoDigests []string
		}
		Results []struct {
			Target          string
			Vulnerabilities []struct{ VulnerabilityID, Severity string }
		}
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return err
	}
	if report.ArtifactName != image || report.Metadata.ImageConfig.Architecture != "amd64" || !slices.Contains(report.Metadata.RepoDigests, repo+"@"+indexDigest) {
		return errors.New("wrong scan artifact")
	}
	var targets []string
	for _, r := range report.Results {
		for _, v := range r.Vulnerabilities {
			switch v.Severity {
			case "CRITICAL":
				return errors.New("critical finding in scan")
			case "HIGH":
				if v.VulnerabilityID != findingID {
					return errors.New("unexpected high finding")
				}
				targets = append(targets, r.Target)
			}
		}
	}
	expected := slices.Clone(recorded.Targets)
	slices.Sort(expected)
	slices.Sort(targets)
	if recorded.ID != findingID || recorded.Severity != "HIGH" || count == 0 || len(targets) != count || !slices.Equal(targets, expected) {
		return errors.New("recorded findings differ from scan targets")
	}
	return nil
}

func main() {
	b, err := load("../../../.github/evidence/mattermost")
	if err == nil {
		err = b.verify(time.Now())
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Mattermost capability evidence:", err)
		os.Exit(1)
	}
	fmt.Println("Mattermost capability artifact evidence verified")
}
