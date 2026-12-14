package internalroutes

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"golang.org/x/sync/errgroup"
)

const pulseWeek = 7 * 24 * time.Hour

var pulseType = regexp.MustCompile(`^([a-z]+)(\([^)]*\))*!?:`)
var pulseDependency = regexp.MustCompile(`(?i)^bump\s|^update\b.*\bto\b|^\[snyk\]|\(deps(-dev)?\)|dependabot|renovate`)

type pulseWindow struct {
	merged, commits, added, removed        int64
	opened, closed, bugsOpened, bugsClosed int
	feat, fix, chore, other, deps          int
	leads                                  []float64
	reverts                                []fileObject
}

func pulseDate(raw string) time.Time {
	for _, format := range []string{time.RFC3339, time.DateOnly} {
		if date, err := time.Parse(format, raw); err == nil {
			return date
		}
	}
	return time.Time{}
}
func (w *pulseWindow) pull(pr fileObject, merged time.Time) {
	w.merged++
	title := strings.TrimSpace(bodyString(pr, "title"))
	if pulseDependency.MatchString(title) {
		w.deps++
	} else {
		kind := ""
		if match := pulseType.FindStringSubmatch(title); match != nil {
			kind = match[1]
		}
		switch kind {
		case "feat":
			w.feat++
		case "fix":
			w.fix++
		case "chore":
			w.chore++
		default:
			w.other++
		}
	}
	w.added += agentNumber(pr["additions"])
	w.removed += agentNumber(pr["deletions"])
	if start := pulseDate(bodyString(pr, "created_at")); !start.IsZero() {
		w.leads = append(w.leads, merged.Sub(start).Hours())
	}
}
func (w *pulseWindow) report() fileObject {
	var median, share any
	if n := len(w.leads); n > 0 {
		sort.Float64s(w.leads)
		median = (w.leads[n/2] + w.leads[(n-1)/2]) / 2
	}
	if typed := w.feat + w.fix + w.chore + w.other; typed > 0 {
		share = float64(w.feat) / float64(typed)
	}
	return fileObject{
		"speed":   fileObject{"prsMerged": w.merged, "commits": w.commits, "leadTimeMedianHours": median},
		"quality": fileObject{"reverts": len(w.reverts), "fixes": w.fix},
		"impact":  fileObject{"feat": w.feat, "fix": w.fix, "chore": w.chore, "other": w.other, "issuesClosed": w.closed, "issuesOpened": w.opened, "newCapabilityShare": share},
		"loc":     fileObject{"added": w.added, "removed": w.removed},
		"deps":    w.deps,
	}
}

type pulseRange struct{ since, until time.Time }

func (p pulseRange) includes(v time.Time) bool { return !v.Before(p.since) && v.Before(p.until) }

// Keep each provider's pagination and filters. Enforce both UTC boundaries
// locally because GitHub search includes the final day and Gitea filters by
// update date even for closed PRs.
func (t *workspaceTarget) pulsePage(ctx context.Context, kind string, bounds pulseRange, page int) ([]any, error) {
	q := url.Values{"page": {strconv.Itoa(page)}}
	if t.github {
		q.Set("per_page", "100")
	} else {
		q.Set("limit", "100")
	}
	path := "/issues"
	switch kind {
	case "merged":
		if t.github {
			return t.searchMerged(ctx, bounds.since, bounds.until, page)
		}
		q.Set("state", "closed")
		q.Set("type", "pulls")
		q.Set("since", bounds.since.Format(time.RFC3339))
	case "commits":
		path = "/commits"
		q.Set("since", bounds.since.Format(time.RFC3339))
		q.Set("until", bounds.until.Format(time.RFC3339))
		if !t.github {
			for _, key := range []string{"stat", "verification", "files"} {
				q.Set(key, "false")
			}
		}
	case "open":
		q.Set("state", "open")
		if t.github {
			path = "/pulls"
			q.Set("sort", "created")
			q.Set("direction", "asc")
		} else {
			q.Set("type", "pulls")
		}
	case "issues", "bugs":
		if !t.github {
			q.Set("type", "issues")
		}
		if kind == "issues" {
			q.Set("state", "all")
			q.Set("since", bounds.since.Format(time.RFC3339))
		} else {
			q.Set("state", "open")
			q.Set("labels", "bug")
		}
	default:
		return nil, errIssueProvider
	}
	raw, err := t.call(ctx, "GET", path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	rows, ok := raw.([]any)
	if !ok {
		return nil, errIssueProvider
	}
	return rows, nil
}

func (t *workspaceTarget) pulseRows(ctx context.Context, kind string, bounds pulseRange) ([]fileObject, error) {
	var rows []fileObject
	for page := 1; page <= 10; page++ {
		batch, err := t.pulsePage(ctx, kind, bounds, page)
		if err != nil {
			return nil, err
		}
		for _, item := range batch {
			row, ok := item.(fileObject)
			if !ok {
				return nil, errIssueProvider
			}
			if kind == "bugs" && row["pull_request"] != nil {
				continue
			}
			rows = append(rows, row)
		}
		if len(batch) < 100 {
			break
		}
	}
	return rows, nil
}

func (w *pulseWindow) ingest(kind string, bounds pulseRange, rows []fileObject, github bool) {
	for _, row := range rows {
		switch kind {
		case "merged":
			meta, _ := row["pull_request"].(fileObject)
			if !github && ((meta != nil && (meta["merged"] != true || bodyString(meta, "merged_at") == "")) || (meta == nil && row["merged"] != true)) {
				continue
			}
			stamp := bodyString(meta, "merged_at")
			if stamp == "" {
				stamp = bodyString(row, "merged_at")
			}
			if github {
				if bodyString(row, "closed_at") == "" {
					continue
				}
				if stamp == "" {
					stamp = bodyString(row, "closed_at")
				}
			}
			if merged := pulseDate(stamp); bounds.includes(merged) {
				w.pull(row, merged)
			}
		case "issues":
			if row["pull_request"] != nil {
				continue
			}
			bug := slices.Contains(issueNames(row["labels"]), "bug")
			if bounds.includes(pulseDate(bodyString(row, "created_at"))) {
				w.opened++
				if bug {
					w.bugsOpened++
				}
			}
			if bounds.includes(pulseDate(bodyString(row, "closed_at"))) {
				w.closed++
				if bug {
					w.bugsClosed++
				}
			}
		case "commits":
			commit := agentObject(row["commit"])
			stamp := bodyString(row, "created")
			if stamp == "" {
				stamp = bodyString(agentObject(commit["committer"]), "date")
			}
			if stamp == "" {
				stamp = bodyString(agentObject(commit["author"]), "date")
			}
			if !bounds.includes(pulseDate(stamp)) {
				continue
			}
			w.commits++
			subject, _, _ := strings.Cut(bodyString(commit, "message"), "\n")
			subject = strings.TrimSuffix(subject, "\r")
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(subject)), "revert") {
				w.reverts = append(w.reverts, fileObject{"subject": subject, "url": bodyString(row, "html_url")})
			}
		}
	}
}

func (t *workspaceTarget) pulseReport(ctx context.Context, now time.Time) (fileObject, error) {
	today := now.UTC().Truncate(24 * time.Hour)
	week := func(i int) pulseRange {
		end := today.Add(-time.Duration(i) * pulseWeek)
		return pulseRange{end.Add(-pulseWeek), end}
	}
	// One query per stream when the combined range fits. Repeat narrower
	// windows only when the provider's 1,000 item cap could hide activity.
	var windows [6]pulseWindow
	windows[0].reverts = []fileObject{}
	var open, bugs []fileObject
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	for _, kind := range []string{"bugs", "open", "issues", "commits", "merged"} {
		group.Go(func() error {
			n := 2
			if kind == "merged" {
				n = len(windows)
			}
			if kind == "open" || kind == "bugs" {
				n = 1
			}
			rows, err := t.pulseRows(ctx, kind, pulseRange{week(n - 1).since, today})
			if err != nil {
				return err
			}
			switch kind {
			case "bugs":
				bugs = rows
				return nil
			case "open":
				open = rows
				return nil
			}
			for i := range n {
				batch := rows
				if len(rows) >= 1000 {
					batch, err = t.pulseRows(ctx, kind, week(i))
					if err != nil {
						return err
					}
				}
				windows[i].ingest(kind, week(i), batch, t.github)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	stale := []fileObject{}
	for _, pr := range open {
		created := pulseDate(bodyString(pr, "created_at"))
		if created.IsZero() || now.Sub(created) < pulseWeek {
			continue
		}
		stale = append(stale, fileObject{"number": agentNumber(pr["number"]), "title": bodyString(pr, "title"), "url": bodyString(pr, "html_url"), "days": int(now.Sub(created) / (24 * time.Hour))})
	}
	sort.SliceStable(stale, func(i, j int) bool { return agentNumber(stale[i]["days"]) > agentNumber(stale[j]["days"]) })
	var trend [6]int64
	for i := range windows {
		trend[len(windows)-i-1] = windows[i].merged
	}
	cur := &windows[0]
	return fileObject{"current": cur.report(), "previous": windows[1].report(), "trendPrs": trend,
		"week":    fileObject{"since": week(0).since.Format(time.DateOnly), "until": today.Format(time.DateOnly)},
		"reverts": cur.reverts, "stalePrs": stale, "bugs": fileObject{"openedThisWeek": cur.bugsOpened, "closedThisWeek": cur.bugsClosed, "openNow": len(bugs)}}, nil
}

func (t *workspaceTarget) pulse(w http.ResponseWriter, r *http.Request, _ fileObject) {
	result, err := t.pulseReport(r.Context(), time.Now())
	if err != nil {
		server.WriteError(w, 502, "activity_provider_failed")
		return
	}
	server.WriteJSON(w, 200, result)
}
