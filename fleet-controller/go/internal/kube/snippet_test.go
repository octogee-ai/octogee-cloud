package kube

import (
	"strings"
	"testing"
)

func TestAPIErrorCutsTheBodyAtThreeHundredCharactersOnACodePoint(t *testing.T) {
	for _, tc := range []struct {
		name, body, snippet string
	}{
		{"200 accented characters", strings.Repeat("é", 200), strings.Repeat("é", 200)},
		{"301 characters after an ASCII letter", "a" + strings.Repeat("é", 300), "a" + strings.Repeat("é", 299)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (&APIError{Path: "/api/v1/pods", StatusCode: 500, Body: tc.body}).Error()
			if want := "Kubernetes API /api/v1/pods failed (HTTP 500): " + tc.snippet; got != want {
				t.Fatalf("Error() has %d bytes, want %d", len(got), len(want))
			}
		})
	}
}
