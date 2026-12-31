package kube

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

type warmPodTestTransport func(context.Context, HTTPRequest) (*HTTPResponse, error)

func (f warmPodTestTransport) Request(ctx context.Context, req HTTPRequest) (*HTTPResponse, error) {
	return f(ctx, req)
}

func TestDeleteOwnedWarmPod(t *testing.T) {
	cases := []struct {
		name         string
		getStatus    int
		pod          map[string]any
		wantDelete   bool
		wantUID      string
		wantRV       string
		deleteStatus int
	}{
		{
			name:      "matching pod deleted with uid and resourceVersion preconditions",
			getStatus: http.StatusOK,
			pod: map[string]any{
				"metadata": map[string]any{
					"name":            "octogee-warm-abc",
					"namespace":       "gw-ns",
					"uid":             "uid-1",
					"resourceVersion": "rv-42",
					"labels":          map[string]any{"gateway-id": "gw-1"},
				},
			},
			wantDelete:   true,
			wantUID:      "uid-1",
			wantRV:       "rv-42",
			deleteStatus: http.StatusOK,
		},
		{
			name:      "uid mismatch skipped",
			getStatus: http.StatusOK,
			pod: map[string]any{
				"metadata": map[string]any{
					"name":            "octogee-warm-abc",
					"namespace":       "gw-ns",
					"uid":             "uid-other",
					"resourceVersion": "rv-42",
					"labels":          map[string]any{"gateway-id": "gw-1"},
				},
			},
			wantDelete: false,
		},
		{
			name:      "gateway-id label mismatch skipped",
			getStatus: http.StatusOK,
			pod: map[string]any{
				"metadata": map[string]any{
					"name":            "octogee-warm-abc",
					"namespace":       "gw-ns",
					"uid":             "uid-1",
					"resourceVersion": "rv-42",
					"labels":          map[string]any{"gateway-id": "gw-other"},
				},
			},
			wantDelete: false,
		},
		{
			name:       "not found returns nil",
			getStatus:  http.StatusNotFound,
			wantDelete: false,
		},
		{
			name:      "404 on delete treated as already gone",
			getStatus: http.StatusOK,
			pod: map[string]any{
				"metadata": map[string]any{
					"name":            "octogee-warm-abc",
					"namespace":       "gw-ns",
					"uid":             "uid-1",
					"resourceVersion": "rv-42",
					"labels":          map[string]any{"gateway-id": "gw-1"},
				},
			},
			wantDelete:   true,
			wantUID:      "uid-1",
			wantRV:       "rv-42",
			deleteStatus: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deleted := false
			var gotPre map[string]string
			client := NewClient("https://kube.test", warmPodTestTransport(func(_ context.Context, req HTTPRequest) (*HTTPResponse, error) {
				switch req.Method {
				case http.MethodGet:
					if tc.getStatus == http.StatusNotFound {
						return &HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"message":"not found"}`)}, nil
					}
					raw, _ := json.Marshal(tc.pod)
					return &HTTPResponse{Status: tc.getStatus, Body: raw}, nil
				case http.MethodDelete:
					deleted = true
					var opts struct {
						Preconditions map[string]string `json:"preconditions"`
					}
					_ = json.Unmarshal(req.Body, &opts)
					gotPre = opts.Preconditions
					return &HTTPResponse{Status: tc.deleteStatus, Body: []byte(`{}`)}, nil
				default:
					t.Fatalf("unexpected method %s", req.Method)
					return nil, nil
				}
			}))

			if err := client.DeleteOwnedWarmPod(t.Context(), "gw-ns", "octogee-warm-abc", "uid-1", "gw-1"); err != nil {
				t.Fatalf("DeleteOwnedWarmPod() err = %v", err)
			}
			if deleted != tc.wantDelete {
				t.Fatalf("deleted = %v, want %v", deleted, tc.wantDelete)
			}
			if tc.wantDelete {
				if gotPre["uid"] != tc.wantUID || gotPre["resourceVersion"] != tc.wantRV {
					t.Fatalf("preconditions = %+v, want uid=%q rv=%q", gotPre, tc.wantUID, tc.wantRV)
				}
			}
		})
	}
}
