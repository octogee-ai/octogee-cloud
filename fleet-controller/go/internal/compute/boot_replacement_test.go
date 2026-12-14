package compute

import (
	"maps"
	"net/http"
	"testing"
	"time"
)

func TestVerifyBootReplacement(t *testing.T) {
	const target = "https://www.googleapis.com/compute/v1/projects/fleet/zones/us-west1-b/instances/retained"
	start := time.Date(2026, 11, 21, 16, 52, 43, 0, time.UTC)
	stamp := func(s int) string { return start.Add(time.Duration(s) * time.Second).Format(time.RFC3339) }
	w := BootReplacementWindow{InstanceName: "retained", Zone: "us-west1-b", PreviousInstanceID: "1", InstanceID: "2", StartedAt: start.UnixMilli(), EndedAt: start.Add(10 * time.Second).UnixMilli()}
	type op = map[string]any
	deleted := op{"operationType": "delete", "targetLink": target, "targetId": "1", "status": "DONE", "insertTime": stamp(0), "endTime": stamp(5)}
	inserted := op{"operationType": "insert", "targetLink": target, "targetId": "2", "status": "DONE", "insertTime": stamp(6), "endTime": stamp(10)}
	changed := func(key string, v any) op { r := maps.Clone(inserted); r[key] = v; return r }
	for _, tc := range []struct {
		name  string
		items []op
		next  string
		code  int
		want  bool
	}{
		{"exact pair in reverse order plus old insertion", []op{inserted, deleted, changed("insertTime", stamp(-1))}, "", 200, true},
		{"adjacent", []op{deleted, changed("insertTime", stamp(5))}, "", 200, true},
		{"missing", []op{deleted}, "", 200, false},
		{"paginated", []op{inserted, deleted}, "next", 200, false},
		{"partial", []op{inserted, deleted}, "", 206, false},
		{"failed request", nil, "", 503, false},
		{"extra deletion", []op{deleted, inserted, deleted}, "", 200, false},
		{"different VM", []op{deleted, changed("targetLink", target+"-other")}, "", 200, false},
		{"different ID", []op{deleted, changed("targetId", "3")}, "", 200, false},
		{"unfinished", []op{deleted, changed("status", "RUNNING")}, "", 200, false},
		{"failed", []op{deleted, changed("error", op{})}, "", 200, false},
		{"HTTP error", []op{deleted, changed("httpErrorStatusCode", 404)}, "", 200, false},
		{"malformed extra change", []op{deleted, inserted, changed("insertTime", "")}, "", 200, false},
		{"overlap", []op{deleted, changed("insertTime", stamp(4))}, "", 200, false},
		{"outside", []op{deleted, changed("endTime", stamp(11))}, "", 200, false},
		{"backwards", []op{deleted, changed("endTime", stamp(5))}, "", 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := NewGCEVmClient(NewComputeHTTPClient("fleet", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				q := r.URL.Query()
				if r.Method != "GET" || r.URL.Path != "/compute/v1/projects/fleet/zones/us-west1-b/operations" || q.Get("filter") != `targetLink eq "https://www\.googleapis\.com/compute/v1/projects/fleet/zones/us-west1-b/instances/retained"` || q.Get("maxResults") != "500" {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				return jsonResp(tc.code, op{"items": tc.items, "nextPageToken": tc.next}), nil
			})))
			got, err := client.VerifyBootReplacement(t.Context(), w)
			if calls != 1 || got != tc.want || (err != nil) != (tc.code != 200) {
				t.Fatalf("got %v error %v calls %d", got, err, calls)
			}
		})
	}
}
