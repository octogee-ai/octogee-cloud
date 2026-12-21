package adminapi

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
)

type mapReleaseAuthority map[string]*ResolvedGatewayRelease

func (m mapReleaseAuthority) ResolveBySourceSHA(_ context.Context, sha string) (*ResolvedGatewayRelease, error) {
	if r, ok := m[sha]; ok {
		return r, nil
	}
	return nil, errors.New("not found")
}

func TestVerifyPriorRelease(t *testing.T) {
	oldSHA := strings.Repeat("a", 40)
	oldOC := strings.Repeat("1", 40)
	healthyOC := strings.Repeat("6", 40)
	otherOC := strings.Repeat("9", 40)

	gwImg := "us-central1-docker.pkg.dev/test/repo/octogee-gateway:old@sha256:" + strings.Repeat("b", 64)
	edgeImg := "us-central1-docker.pkg.dev/test/repo/gateway-edge:old@sha256:" + strings.Repeat("c", 64)
	payload := map[string]any{
		"imageRepository": "us-central1-docker.pkg.dev/test/repo/octogee-gateway",
		"imageTag":        "old@sha256:" + strings.Repeat("b", 64),
		"gatewayEdgeImage": map[string]any{
			"imageRepository": "us-central1-docker.pkg.dev/test/repo/gateway-edge",
			"imageTag":        "old@sha256:" + strings.Repeat("c", 64),
		},
		"openclawSourceSha": oldOC,
	}
	images := map[string]any{"gateway": gwImg, "gateway-edge": edgeImg}
	registry := mapReleaseAuthority{
		oldSHA: {
			SourceSHA:         oldSHA,
			OpenClawSourceSHA: oldOC,
			Payload:           payload,
		},
	}

	makeSnap := func(doctor map[string]any, imgs map[string]any) map[string]any {
		return map[string]any{
			"input": map[string]any{
				"sourceRecovery": map[string]any{
					"sourceSha": oldSHA,
					"images":    imgs,
				},
			},
			"fence": map[string]any{
				"doctor": doctor,
			},
		}
	}

	docLen1 := map[string]any{"requestId": "op-1"}
	docLen3 := map[string]any{"requestId": "op-1", "releaseKey": "rel-1", "startedAt": int64(100)}
	docLen3NullCompleted := map[string]any{"requestId": "op-1", "startedAt": int64(100), "completedAt": nil}
	docLen5 := map[string]any{
		"requestId":        "op-1",
		"releaseKey":       "rel-1",
		"startedAt":        int64(100),
		"completedAt":      int64(200),
		"verifiedAgentIds": []any{"agent-1"},
	}

	cases := []struct {
		name         string
		registry     ReleaseAuthority
		snap         map[string]any
		oc           string
		healthyBuild string
		wantErr      bool
	}{
		{
			name:         "same openclaw build allowed even after doctor completion without healthyBuild",
			registry:     registry,
			snap:         makeSnap(docLen5, images),
			oc:           oldOC,
			healthyBuild: "",
			wantErr:      false,
		},
		{
			name:         "cross openclaw build allowed onto healthyBuild when doctor len 1",
			registry:     registry,
			snap:         makeSnap(docLen1, images),
			oc:           healthyOC,
			healthyBuild: healthyOC,
			wantErr:      false,
		},
		{
			name:         "cross openclaw build allowed onto healthyBuild when doctor len 3 pre-completion",
			registry:     registry,
			snap:         makeSnap(docLen3, images),
			oc:           healthyOC,
			healthyBuild: healthyOC,
			wantErr:      false,
		},
		{
			name:         "cross openclaw build rejected when doctor completed len 5",
			registry:     registry,
			snap:         makeSnap(docLen5, images),
			oc:           healthyOC,
			healthyBuild: healthyOC,
			wantErr:      true,
		},
		{
			name:         "cross openclaw build rejected when doctor has explicit nil completedAt",
			registry:     registry,
			snap:         makeSnap(docLen3NullCompleted, images),
			oc:           healthyOC,
			healthyBuild: healthyOC,
			wantErr:      true,
		},
		{
			name:         "cross openclaw build rejected when doctor len 2",
			registry:     registry,
			snap:         makeSnap(map[string]any{"requestId": "op-1", "startedAt": int64(100)}, images),
			oc:           healthyOC,
			healthyBuild: healthyOC,
			wantErr:      true,
		},
		{
			name:         "cross openclaw build rejected when doctor missing",
			registry:     registry,
			snap:         makeSnap(nil, images),
			oc:           healthyOC,
			healthyBuild: healthyOC,
			wantErr:      true,
		},
		{
			name:         "cross openclaw build rejected when oc does not match healthyBuild",
			registry:     registry,
			snap:         makeSnap(docLen3, images),
			oc:           otherOC,
			healthyBuild: healthyOC,
			wantErr:      true,
		},
		{
			name:         "cross openclaw build rejected when healthyBuild empty",
			registry:     registry,
			snap:         makeSnap(docLen3, images),
			oc:           healthyOC,
			healthyBuild: "",
			wantErr:      true,
		},
		{
			name:         "cross openclaw build rejected when healthyBuild invalid sha",
			registry:     registry,
			snap:         makeSnap(docLen3, images),
			oc:           healthyOC,
			healthyBuild: "not-a-sha",
			wantErr:      true,
		},
		{
			name: "rejected when old release has invalid openclawSourceSha",
			registry: mapReleaseAuthority{
				oldSHA: {SourceSHA: oldSHA, OpenClawSourceSHA: "", Payload: payload},
			},
			snap:         makeSnap(docLen3, images),
			oc:           healthyOC,
			healthyBuild: healthyOC,
			wantErr:      true,
		},
		{
			name: "rejected when old release is nil",
			registry: mapReleaseAuthority{
				oldSHA: nil,
			},
			snap:         makeSnap(docLen3, images),
			oc:           oldOC,
			healthyBuild: healthyOC,
			wantErr:      true,
		},
		{
			name:         "rejected when predecessor images differ from resolved payload",
			registry:     registry,
			snap:         makeSnap(docLen3, map[string]any{"gateway": "us-central1-docker.pkg.dev/test/repo/octogee-gateway:bad@sha256:" + strings.Repeat("f", 64), "gateway-edge": edgeImg}),
			oc:           healthyOC,
			healthyBuild: healthyOC,
			wantErr:      true,
		},
		{
			name:         "rejected when target oc is not a valid sha",
			registry:     registry,
			snap:         makeSnap(docLen3, images),
			oc:           "bad",
			healthyBuild: "bad",
			wantErr:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifyPriorRelease(t.Context(), tc.registry, tc.snap, tc.oc, tc.healthyBuild)
			if tc.wantErr {
				if !errors.Is(err, sourcerecovery.ErrConflict) {
					t.Fatalf("expected ErrConflict, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
