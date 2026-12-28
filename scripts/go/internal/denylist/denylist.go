// Package denylist refuses files that carry private identities or product wording into the public platform repository.
package denylist

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode"
)

type Hit struct {
	File string
	Line int
	Rule string
	Text string
}

type rule struct {
	name    string
	wording bool
	hints   string
	pattern *regexp.Regexp
	accept  func(before, match, after string) bool
}

const personalEmail = "personal email"

var (
	policyFiles = []string{"scripts/lib/factory-deny-list.ts", "scripts/go/internal/denylist/denylist.go", "scripts/go/internal/denylist/denylist_test.go"}
	vendored    = []string{"charts/monitoring/charts/grafana-13.0.1.tgz", "charts/octogee/charts/gitea-12.7.0.tgz"}
	thirdParty  = []string{"gateway/openclaw-tarball/npm-12.2.1.patch"}
	tests       = regexp.MustCompile(`(?:^|/)(?:__tests__|test-setup|fixtures)/|^tests/|\.(?:spec|test)\.[cm]?[jt]sx?$|(?:^|/)test_[^/]+\.py$`)

	rules = []rule{
		{personalEmail, false, "@", regexp.MustCompile(`(?i)@[a-z0-9][a-z0-9.-]*`), personalAddress},
		{"GCP project number", false, "94934561284", regexp.MustCompile(`94934561284`), nil},
		{"service account", false, ".gserviceaccount.com", regexp.MustCompile(`(?i)(?:@|%40)[a-z0-9][a-z0-9.-]*\.gserviceaccount\.com`), serviceAccount},
		{"TEST environment identity", false, "octogee-test -test. gke_", regexp.MustCompile(`(?i)octogee-test|-test\.octogee\.com|gke_(?:[a-z0-9-]+_)?[a-z]+-[a-z]+\d`), testIdentity},
		{"admin host", false, "admin.octogee", regexp.MustCompile(`(?i)admin\.octogee`), nil},
		{"monitoring host", false, "monitoring.octogee", regexp.MustCompile(`(?i)monitoring\.octogee`), nil},
		{"partner or portfolio name", false, "seven mountain wild hobin nucrew", regexp.MustCompile(`(?i)seven peaks|mountain mama|wild card|\bhobin\b|nucrew`), nil},
		{"partner or portfolio name", false, "dan theo studio", regexp.MustCompile(`\bDan\b|\bTheos?\b|\bStudio\b`), partnerName},
		{"Stripe", true, "stripe", regexp.MustCompile(`(?i)\bstripe\b`), nil},
		{"markup", true, "markup", regexp.MustCompile(`(?i)\bmarkups?\b`), nil},
		{"margin", true, "margin", regexp.MustCompile(`(?i)\bmargins?\b`), businessMargin},
		{"trial", true, "trial", regexp.MustCompile(`(?i)\btrials?\b`), nil},
		{"price", true, "$", regexp.MustCompile(`(?i)\$\d+(?:[.,]\d+)*(?:thousand|million|billion|bn|mm|mn|[kmb])?`), price},
		{"price", true, "usd eur gbp", regexp.MustCompile(`(?i)\b\d[\d,]*(?:\.\d+)? ?(?:usd|eur|gbp)\b`), nil},
		{"price", true, "/mo", regexp.MustCompile(`(?i)(?:\d[kmb]?|\$|\}) ?/mo(?:nth)?\b`), nil},
		{"price", true, "usd eur gbp", regexp.MustCompile(`(?i)\b(?:usd|eur|gbp) ?\d`), nil},
		{"price", true, "€ £ ¥", regexp.MustCompile(`[€£¥] ?\d|\d ?[€£¥]`), nil},
		{"price", true, "dollars euros pounds cents", regexp.MustCompile(`(?i)\b\d[\d,]* (?:dollars|euros|pounds|cents)\b`), nil},
	}
)

const (
	accountSuffix = ".gserviceaccount.com"
	contextLimit  = 512
)

var (
	localPart       = regexp.MustCompile(`[\w.+-]*$`)
	projectNumber   = regexp.MustCompile(`\d{6,}`)
	projectID       = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	topLevel        = regexp.MustCompile(`(?i)\.[a-z]{2,}$`)
	publicDomain    = regexp.MustCompile(`(?i)^(?:octogee|squarepointconsulting)\.com$|\.(?:test|example|invalid|localhost)$|(?:^|\.)example\.(?:com|net|org)$|^[a-z0-9-]+\.(?:service|socket|target|timer|mount|slice)$`)
	numberedHosts   = []string{"developer", "cloudbuild", "cloudservices"}
	providerProject = []string{
		"serverless-robot-prod", "container-engine-robot", "compute-system", "gs-project-accounts", "cloud-ml",
		"dataflow-service-producer-prod", "cloudcomposer-accounts", "cloud-redis", "gcf-admin-robot",
	}
)

func personalAddress(before, match, _ string) bool {
	if strings.TrimSpace(before) == "" {
		return false
	}
	domain := strings.TrimRight(match[1:], ".-")
	return topLevel.MatchString(domain) && !strings.HasSuffix(strings.ToLower(domain), accountSuffix) && !publicDomain.MatchString(domain)
}

func serviceAccount(before, match, _ string) bool {
	name := localPart.FindString(before)
	numbered := projectNumber.MatchString(name)
	host := strings.TrimSuffix(strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(match, "%40"), "@")), accountSuffix)
	if host == "appspot" {
		return projectID.MatchString(name) && name != "example"
	}
	if slices.Contains(numberedHosts, host) {
		return numbered
	}
	project, found := strings.CutSuffix(host, ".iam")
	if !found {
		return true
	}
	if strings.HasPrefix(project, "gcp-sa-") || slices.Contains(providerProject, project) {
		return numbered
	}
	return project != "example"
}

func testIdentity(_, match, after string) bool {
	return !strings.EqualFold(match, "octogee-test") || len(after) < 2 || !strings.EqualFold(after[:2], "er")
}

var (
	vertexBrand     = regexp.MustCompile(`\bAI $`)
	cssSide         = regexp.MustCompile(`(?i)^-(?:top|bottom|left|right|block|inline|start|end)\b`)
	markupAttribute = regexp.MustCompile(`^\s*\{|^=["'{]`)
	declaration     = regexp.MustCompile(`^\s*:`)
	declared        = regexp.MustCompile("[{;,\"'`]$")
)

func partnerName(before, match, _ string) bool {
	return match != "Studio" || !vertexBrand.MatchString(before)
}

func businessMargin(before, _, after string) bool {
	for _, code := range []string{".", "<", "</", "--"} {
		if strings.HasSuffix(before, code) {
			return false
		}
	}
	if cssSide.MatchString(after) || markupAttribute.MatchString(after) {
		return false
	}
	if last := final(before); last != "" && strings.Contains(`"'`, last) && strings.HasPrefix(after, last) && declaration.MatchString(after[1:]) {
		return false
	}
	if !declaration.MatchString(after) {
		return true
	}
	context := strings.TrimSpace(before)
	return context != "" && !declared.MatchString(context)
}

var (
	foreignDollar  = regexp.MustCompile(`(?i)\b(?:US|CA|AU|NZ|HK|SG|MX|R)$`)
	attached       = regexp.MustCompile(`[\w$]$`)
	attachedEscape = regexp.MustCompile(`[\w$\\]$`)
	word           = regexp.MustCompile(`^\w`)
	quoted         = regexp.MustCompile("[\"'`=]$")
	priceRange     = regexp.MustCompile(`^\s*[–-]\s*\$?\d`)
	unit           = regexp.MustCompile(`(?i)^\s*(?:/\s*(?:mo|month|yr|year|hr|hour|day|seat|user)\b|per\b|a (?:month|year)\b)`)
	priceWord      = regexp.MustCompile(`(?:^|[^A-Za-z])([A-Za-z]+):?\s+[(~]?$`)
	nextWord       = regexp.MustCompile(`^ +([a-z]{2,})\b`)
	priceWords     = strings.Fields("cost costs pay paid price priced charge charged worth fee only just under over is at")
	codeWords      = strings.Fields("and or then else is in do limit returning where")
)

func price(before, amount, after string) bool {
	foreign := foreignDollar.MatchString(before)
	if word.MatchString(after) {
		return false
	}
	if unescaped, escaped := strings.CutSuffix(before, `\`); escaped {
		if attachedEscape.MatchString(unescaped) && !foreignDollar.MatchString(unescaped) {
			return false
		}
		return len(amount) > 2 || unit.MatchString(after) || followsPriceWord(unescaped)
	}
	if attached.MatchString(before) && !foreign {
		return false
	}
	if len(amount) > 2 {
		return true
	}
	literal := quoted.MatchString(before)
	if !literal && priceRange.MatchString(after) || !strings.HasSuffix(before, "=") && unit.MatchString(after) || followsPriceWord(before) {
		return true
	}
	next := nextWord.FindStringSubmatch(after)
	return !literal && !strings.HasSuffix(before, "-") && next != nil && !slices.Contains(codeWords, next[1])
}

func followsPriceWord(before string) bool {
	previous := priceWord.FindStringSubmatch(before)
	return previous != nil && slices.Contains(priceWords, strings.ToLower(previous[1])) && previous[1] != strings.ToUpper(previous[1])
}

func final(text string) string {
	if text == "" {
		return ""
	}
	return text[len(text)-1:]
}

// Check returns the refused text of one file, at most once for each rule and line.
func Check(file string, content []byte) []Hit {
	if slices.Contains(policyFiles, file) || tests.MatchString(file) || bytes.IndexByte(content, 0) >= 0 {
		return nil
	}
	var hits []Hit
	lowered := bytes.ToLower(content)
	for _, rule := range rules {
		if !slices.ContainsFunc(strings.Fields(rule.hints), func(hint string) bool { return bytes.Contains(lowered, []byte(hint)) }) {
			continue
		}
		if rule.wording && slices.Contains(vendored, file) || rule.name == personalEmail && slices.Contains(thirdParty, file) {
			continue
		}
		line, counted := 1, 0
		for _, at := range rule.pattern.FindAllIndex(content, -1) {
			start, end := bytes.LastIndexByte(content[:at[0]], '\n')+1, len(content)
			if next := bytes.IndexByte(content[at[1]:], '\n'); next >= 0 {
				end = at[1] + next
			}
			line += bytes.Count(content[counted:start], []byte{'\n'})
			counted = start
			match := string(content[at[0]:at[1]])
			before, after := bytes.TrimLeftFunc(content[start:at[0]], unicode.IsSpace), content[at[1]:end]
			before, after = before[max(0, len(before)-contextLimit):], after[:min(contextLimit, len(after))]
			if rule.accept != nil && !rule.accept(string(before), match, string(after)) {
				continue
			}
			if !slices.ContainsFunc(hits, func(hit Hit) bool { return hit.Line == line && hit.Rule == rule.name }) {
				hits = append(hits, Hit{file, line, rule.name, match})
			}
		}
	}
	slices.SortStableFunc(hits, func(a, b Hit) int { return a.Line - b.Line })
	return hits
}

// Git publishes the target of a symbolic link, not the file behind it.
func published(path string) ([]byte, error) {
	if target, err := os.Readlink(path); err == nil {
		return []byte(target), nil
	}
	return os.ReadFile(path)
}

// Scan checks every readable file below root except Git data and installed packages.
func Scan(root string) (files int, hits []Hit, err error) {
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return 0, nil, err
	}
	var paths []string
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == ".git" || entry.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if entry.Type().IsRegular() || entry.Type()&fs.ModeSymlink != 0 {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	found, failures, binary := make([][]Hit, len(paths)), make([]error, len(paths)), make([]bool, len(paths))
	next := make(chan int)
	var workers sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		workers.Go(func() {
			for i := range next {
				content, err := published(paths[i])
				if err != nil {
					failures[i] = err
					continue
				}
				relative, err := filepath.Rel(root, paths[i])
				binary[i], failures[i] = bytes.IndexByte(content, 0) >= 0, err
				found[i] = Check(filepath.ToSlash(relative), content)
			}
		})
	}
	for i := range paths {
		next <- i
	}
	close(next)
	workers.Wait()
	for i := range paths {
		if failures[i] != nil {
			return 0, nil, failures[i]
		}
		if !binary[i] {
			files++
		}
		hits = append(hits, found[i]...)
	}
	if files == 0 {
		return 0, nil, fmt.Errorf("%s holds no text files to check", root)
	}
	return files, hits, nil
}

func Refusal(hits []Hit) string {
	var text strings.Builder
	fmt.Fprintf(&text, "publish refused by the deny list (%d hits):", len(hits))
	for _, hit := range hits {
		fmt.Fprintf(&text, "\n  %s:%d %s: %q", hit.File, hit.Line, hit.Rule, hit.Text)
	}
	return text.String()
}
