package surge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMovesAdvanceOnlyOnAProvenGatewayAnswer(t *testing.T) {
	priv, _ := testKeyPair(t)
	at := MoveEndpoint{GatewayID: "shared-a", MigrationID: "mig-1", Slug: "lin", Pod: SurgePod{UID: "pod-a", PodIP: "10.0.0.1"}}
	in := SurgeUserTransferReq{GatewayID: at.GatewayID, MigrationID: at.MigrationID, Slug: at.Slug, TargetPod: at.Pod}
	held := func(context.Context) error { return nil }
	type calls = map[string]func(*SurgeRuntimeClient) error
	flush := calls{"flush": func(c *SurgeRuntimeClient) error { return c.Flush(t.Context(), at) }}
	resume := calls{
		"resume source": func(c *SurgeRuntimeClient) error { return c.Resume(t.Context(), at, false, "") },
		"resume target": func(c *SurgeRuntimeClient) error { return c.Resume(t.Context(), at, true, "") },
	}
	nativeDrain := calls{"native drain": func(c *SurgeRuntimeClient) error { return c.NativeDrain(t.Context(), at, "cron-1") }}
	sourceReady := calls{"source ready": func(c *SurgeRuntimeClient) error { return c.NativeSourceReady(t.Context(), at) }}
	verify := calls{"verify": func(c *SurgeRuntimeClient) error { return c.VerifyTarget(t.Context(), in) }}
	unmount := calls{"unmount": func(c *SurgeRuntimeClient) error {
		return c.Unmount(t.Context(), at.Pod, at.GatewayID, at.MigrationID, at.Slug)
	}}
	remove := calls{"remove jobs": func(c *SurgeRuntimeClient) error { return c.RemoveJobs(t.Context(), at, []string{"a", "b"}) }}
	restore := calls{"restore jobs": func(c *SurgeRuntimeClient) error { return c.RestoreJobs(t.Context(), at, []any{"a", "b"}) }}
	disklessShared := calls{"verify shared rebuild": func(c *SurgeRuntimeClient) error { return c.VerifyDisklessTarget(t.Context(), at, false) }}
	disklessBuilder := calls{"verify builder rebuild": func(c *SurgeRuntimeClient) error { return c.VerifyDisklessTarget(t.Context(), at, true) }}
	const scope = `"migrationId":"mig-1","slug":"lin"`
	const builderChecks = `"ready":true,"configTransferMode":"configured-builder-system-config","checks":{"customerDir":true,"mountMarked":true,"workspaceGit":true,"gitRemote":true`
	for _, tc := range []struct {
		calls  calls
		answer string
		ok     bool
	}{
		{flush, `{` + scope + `,"ok":true}`, true},
		{flush, `{` + scope + `,"ok":false}`, false},
		{flush, `{` + scope + `}`, false},
		{flush, `{"migrationId":"mig-2","slug":"lin","ok":true}`, false},
		{flush, `{"migrationId":"mig-1","slug":"lin-b","ok":true}`, false},
		{flush, `{` + scope + `,"ok":tr`, false},

		{resume, `{` + scope + `,"resumed":true}`, true},
		{resume, `{` + scope + `,"resumed":false}`, false},
		{resume, `{` + scope + `}`, false},

		{nativeDrain, `{` + scope + `,"drained":true,"runningCount":0}`, true},
		{nativeDrain, `{` + scope + `,"drained":true,"runningCount":1}`, false},
		{nativeDrain, `{` + scope + `,"drained":true}`, false},
		{nativeDrain, `{` + scope + `,"drained":false,"runningCount":0}`, false},

		{sourceReady, `{` + scope + `,"exportable":true}`, true},
		{sourceReady, `{` + scope + `,"exportable":false}`, false},
		{sourceReady, `{` + scope + `,"exportable":true,"note":"other"}`, false},
		{sourceReady, `{"migrationId":"mig-2","slug":"lin","exportable":true}`, false},

		{verify, `{"ready":true}`, true},
		{verify, `{"ready":false}`, false},
		{verify, `{}`, false},

		{unmount, `{` + scope + `,"unmounted":true}`, true},
		{unmount, `{` + scope + `,"unmounted":false}`, true},
		{unmount, `{` + scope + `}`, false},
		{unmount, `{"migrationId":"mig-2","slug":"lin","unmounted":true}`, false},

		{remove, `{` + scope + `,"op":"remove","removed":2,"failed":[]}`, true},
		{remove, `{` + scope + `,"op":"remove","removed":1,"failed":[]}`, false},
		{remove, `{` + scope + `,"op":"remove","removed":2,"failed":["b"]}`, false},
		{remove, `{` + scope + `,"op":"remove","removed":2}`, false},
		{remove, `{` + scope + `,"op":"restore","removed":2,"failed":[]}`, false},

		{restore, `{` + scope + `,"op":"restore","created":1,"existing":1,"failed":[]}`, true},
		{restore, `{` + scope + `,"op":"restore","created":1,"existing":0,"failed":[]}`, false},
		{restore, `{` + scope + `,"op":"restore","created":3,"existing":-1,"failed":[]}`, false},
		{restore, `{` + scope + `,"op":"restore","created":2,"existing":0}`, false},

		{disklessShared, `{` + scope + `,"ready":true,"checks":{"customerDir":true,"mountMarked":true,"coachWired":true}}`, true},
		{disklessShared, `{` + scope + `,"ready":true,"checks":{"customerDir":true,"mountMarked":true}}`, false},
		{disklessShared, `{"migrationId":"mig-2","slug":"lin","ready":true,"checks":{"customerDir":true,"mountMarked":true,"coachWired":true}}`, false},
		{disklessBuilder, `{` + scope + `,` + builderChecks + `,"configuredBuilderOverlay":true}}`, true},
		{disklessBuilder, `{` + scope + `,` + builderChecks + `}}`, false},
		{disklessBuilder, `{` + scope + `,"ready":true,"checks":{"customerDir":true,"mountMarked":true,"coachWired":true}}`, false},
	} {
		for name, call := range tc.calls {
			client := &SurgeRuntimeClient{PrivateKey: priv, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				w.WriteString(tc.answer)
				return w.Result(), nil
			})}
			if err := call(client); (err == nil) != tc.ok {
				t.Errorf("%s on %s: %v", name, tc.answer, err)
			}
		}
	}

	for status, rejected := range map[string]bool{`{` + scope + `,"ok":false}`: true, `{"migrationId":"mig-2","slug":"lin","ok":false}`: false, `{"error":"down"}`: false} {
		client := &SurgeRuntimeClient{PrivateKey: priv, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.WriteHeader(http.StatusInternalServerError)
			w.WriteString(status)
			return w.Result(), nil
		})}
		if err := client.Flush(t.Context(), at); err == nil || errors.Is(err, ErrFlushRejected) != rejected {
			t.Errorf("failed flush %s: %v", status, err)
		}
	}

	var paths []string
	lost := errors.New("custody lost")
	client := &SurgeRuntimeClient{PrivateKey: priv, Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		w := httptest.NewRecorder()
		_ = json.NewEncoder(w).Encode(map[string]any{"migrationId": "mig-1", "slug": "lin", "ok": true, "exportable": true})
		return w.Result(), nil
	})}
	if err := client.NativeFlush(t.Context(), at, func(context.Context) error { return lost }); !errors.Is(err, lost) || len(paths) != 1 {
		t.Errorf("read the source after custody was lost: %v %v", paths, err)
	}
	if err := client.NativeFlush(t.Context(), at, held); err == nil {
		t.Error("accepted a source answer with fields it does not know")
	}
}
