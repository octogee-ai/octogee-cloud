package hosts

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const deadlocked = `{"message":"pq: deadlock detected (40P01)"}`

func TestDeleteVerifiedRepoRetriesOnlyAGitHostFailure(t *testing.T) {
	type answer struct {
		status    int
		gone      bool
		nextOwner string
	}
	for name, tc := range map[string]struct {
		answers []answer
		deletes int
		wantErr string
	}{
		"deadlock then deleted":           {answers: []answer{{status: 500}, {status: 204, gone: true}}, deletes: 2},
		"failure reported after deletion": {answers: []answer{{status: 500, gone: true}}, deletes: 1},
		"lasting failure":                 {answers: []answer{{status: 500}, {status: 500}, {status: 500}, {status: 204, gone: true}}, deletes: 3, wantErr: "deadlock detected"},
		"refusal":                         {answers: []answer{{status: 403}, {status: 204, gone: true}}, deletes: 1, wantErr: "403"},
		"owner changed before the retry":  {answers: []answer{{status: 500, nextOwner: "mallory"}, {status: 204, gone: true}}, deletes: 1, wantErr: errBindingChanged.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner, gone, deletes := "alice", false, 0
				reply := func(status int, body string) (*http.Response, error) {
					return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				host, err := NewGiteaGitHost(GitHostConfig{
					APIBaseURL: "https://gitea.test/api/v1",
					Token:      func() string { return "fixture" },
					HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if gone {
							return reply(http.StatusNotFound, "")
						}
						if r.Method == http.MethodGet {
							return reply(http.StatusOK, `{"name":"app","owner":{"login":"`+owner+`"}}`)
						}
						got := tc.answers[deletes]
						deletes++
						gone = got.gone
						if got.nextOwner != "" {
							owner = got.nextOwner
						}
						if got.status == http.StatusNoContent {
							return reply(got.status, "")
						}
						return reply(got.status, deadlocked)
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				err = host.DeleteVerifiedRepo(t.Context(), GitRepoRef{Owner: "alice", Repo: "app"})
				if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
					t.Errorf("err = %v, want %q", err, tc.wantErr)
				}
				if deletes != tc.deletes {
					t.Errorf("deletes = %d, want %d", deletes, tc.deletes)
				}
				if waited := time.Since(start); waited > 5*time.Second {
					t.Errorf("waited %s, too long for the request that is deleting the project", waited)
				}
			})
		})
	}
}
