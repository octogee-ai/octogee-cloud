package internalroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
)

type attachmentFixture struct{ *uploadFixture }

func (f *attachmentFixture) ListPrefix(_ context.Context, prefix string) ([]string, error) {
	var keys []string
	for key := range f.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func TestWorkspaceAttachments(t *testing.T) {
	_, d := projectFixture(t, func(r *http.Request) (*http.Response, error) {
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/repos/team/custom") {
		case "/issues/1":
			return projectResponse(200, `{"number":1}`), nil
		case "/issues/2":
			return projectResponse(200, `{"number":2,"pull_request":{}}`), nil
		case "/issues/1/comments":
			return projectResponse(200, "[]"), nil
		default:
			return projectResponse(404, ""), nil
		}
	})
	f := &attachmentFixture{&uploadFixture{objects: map[string][]byte{}, revisions: map[string]int{}}}
	h := NewPublicWorkspaceHandler(d, f)
	const query = "?slug=team&project=app"
	upload := func(number string, want int) issueAsset {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, err := form.CreateFormFile("file", "../report?#%.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte("data")); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/issues/"+number+"/attachments"+query, &body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		r = r.WithContext(middleware.WithAuthUser(r.Context(), middleware.AuthUser{UID: "u1"}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		var result struct{ Attachment issueAsset }
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Attachment
	}
	upload("2", 404)
	upload("3", 404)
	if len(f.objects) != 0 {
		t.Fatal("write to non-issue")
	}
	a := upload("1", 201)
	prefix := "customers/team/projects/app/.issue-assets/1/"
	key := prefix + a.ID + "/report.txt"
	if !attachmentID.MatchString(a.ID) || a.Name != "report.txt" || a.Size != 4 || a.CreatedAt == "" || string(f.objects[key]) != "data" || !strings.HasSuffix(a.URL, key) {
		t.Fatal(a, f.objects)
	}
	f.objects[prefix+"invalid/foreign"] = nil
	f.objects[prefix+"not/listed/here"] = nil
	out := fileCall(t, h, "u1", "GET", "/issues/1"+query, "", 200, a.ID)
	if strings.Contains(out, "foreign") || !strings.Contains(out, `"size":4`) {
		t.Fatal(out)
	}
	for _, test := range []struct {
		path   string
		status int
		want   string
	}{
		{"2/attachments/" + a.ID, 404, "Issue not found"},
		{"1/attachments/bad", 404, "Attachment not found"},
		{"1/attachments/" + a.ID, 200, `"removed":true`},
		{"1/attachments/" + a.ID, 404, "Attachment not found"},
	} {
		fileCall(t, h, "u1", "DELETE", "/issues/"+test.path+query, "", test.status, test.want)
	}
	fileCall(t, h, "u1", "GET", "/issues/1"+query, "", 200, `"attachments":[]`)
}

func TestWorkspacePulse(t *testing.T) {
	for _, provider := range []string{"github", "gitea"} {
		t.Run(provider, func(t *testing.T) {
			today := time.Now().UTC().Truncate(24 * time.Hour)
			day := func(n int) string { return today.AddDate(0, 0, -n).Format(time.RFC3339) }
			var requests atomic.Int32
			transport := rtFunc(func(r *http.Request) (*http.Response, error) {
				requests.Add(1)
				path := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/team/custom")
				q := r.URL.Query()
				if provider == "github" {
					path = strings.TrimPrefix(path, "/repos/octo/demo")
					if r.Header.Get("Authorization") != "Bearer fixture" || q.Get("per_page") != "100" {
						t.Error("missing GitHub caller or paging")
					}
				} else if r.Header.Get("Sudo") != "ws-alice" || q.Get("limit") != "100" {
					t.Error("missing Gitea caller or paging")
				}
				switch {
				case path == "/search/issues" || q.Get("type") == "pulls" && q.Get("state") == "closed":
					merged := fmt.Sprintf(`[{"title":"feat(ui): deliver","pull_request":{"merged":true,"merged_at":%[1]q},"created_at":%[2]q,"closed_at":%[1]q,"additions":7},{"title":"Update package to v2","merged":true,"merged_at":%[1]q,"closed_at":%[1]q,"created_at":%[3]q},{"title":"fix: prior","merged":true,"merged_at":%[4]q,"closed_at":%[4]q},{"title":"today","merged":true,"merged_at":%[5]q,"closed_at":%[5]q}]`, day(1), day(2), day(3), day(8), day(0))
					if provider == "github" {
						if !strings.HasPrefix(q.Get("q"), "repo:octo/demo is:pr is:merged merged:") {
							t.Error(q)
						}
						merged = `{"items":` + merged + "}"
					}
					return projectResponse(200, merged), nil
				case path == "/pulls" || q.Get("type") == "pulls":
					return projectResponse(200, fmt.Sprintf(`[{"number":9,"title":"old","created_at":%q},{"created_at":%q}]`, day(10), day(1))), nil
				case path == "/issues" && q.Get("labels") == "bug":
					return projectResponse(200, `[{"number":1},{"pull_request":{}}]`), nil
				case path == "/issues":
					return projectResponse(200, fmt.Sprintf(`[{"number":1,"labels":[{"name":"bug"}],"created_at":%q,"closed_at":%q},{"pull_request":{},"created_at":%q}]`, day(7), day(1), day(1))), nil
				case path == "/commits":
					return projectResponse(200, fmt.Sprintf(`[{"commit":{"message":"Revert it\nbody","committer":{"date":%q}}},{"created":%q}]`, day(1), day(0))), nil
				default:
					t.Error(path, q)
					return projectResponse(404, ""), nil
				}
			})
			store, d := projectFixture(t, transport)
			if provider == "github" {
				store.projs["team/app"].RepoSource = fileObject{"provider": "github", "owner": "octo", "repo": "demo"}
				d.Github = projects.NewGithubClient(&http.Client{Transport: transport})
				d.ReadFreshToken = func(_ context.Context, uid, id string) (string, string, error) {
					if uid != "u1" || id != "github" {
						t.Fatal(uid, id)
					}
					return "fixture", "", nil
				}
			}
			h := NewPublicWorkspaceHandler(d, nil)
			fileCall(t, h, "u1", "GET", "/pulse?slug=alice", "", 403, "PROJECT_ONLY")
			out := fileCall(t, h, "u1", "GET", "/pulse?slug=team&project=app", "", 200, `"trendPrs":[0,0,0,0,1,2]`)
			for _, want := range []string{`"leadTimeMedianHours":36`, `"days":10`, `"deps":1`, `"added":7`, `"openedThisWeek":1`, `"closedThisWeek":1`, `"openNow":1`, `"subject":"Revert it"`, `"fixes":1`, `"newCapabilityShare":1`} {
				if !strings.Contains(out, want) {
					t.Fatalf("missing %s in %s", want, out)
				}
			}
			if requests.Load() != 5 {
				t.Fatal(requests.Load())
			}
		})
	}
}
