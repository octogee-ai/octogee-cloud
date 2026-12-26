package heartbeat

import (
	"strings"
	"testing"
)

func TestCoachProofPresence(t *testing.T) {
	mount := strings.Repeat("a", 64)
	marker := `,"coachMount":"` + mount + `"`
	for _, tc := range []struct {
		name, fields, wantMount string
		legacy                  bool
		wantAt                  int64
	}{
		{"legacy", "", "", true, 0},
		{"null marker", `,"coachMount":null`, "", false, 0},
		{"numeric marker", `,"coachMount":42`, "", false, 0},
		{"empty marker", `,"coachMount":""`, "", false, 0},
		{"object marker", `,"coachMount":{}`, "", false, 0},
		{"invalid marker", `,"coachMount":"` + strings.Repeat("z", 64) + `","coachConfirmedAt":123`, "", false, 0},
		{"missing marker", `,"coachConfirmedAt":123`, "", false, 0},
		{"null timestamp", `,"coachConfirmedAt":null`, "", false, 0},
		{"cheap poll", marker, mount, false, 0},
		{"fraction", marker + `,"coachConfirmedAt":123.5`, mount, false, 0},
		{"unsafe integer", marker + `,"coachConfirmedAt":9007199254740993`, mount, false, 0},
		{"confirmed", marker + `,"coachConfirmedAt":123`, mount, false, 123},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := ParseFleetStateResponse([]byte(`{"status":"ready","customers":["alice"]` + tc.fields + `}`))
			if state == nil || state.Status != "ready" || len(state.Users) != 1 || state.Users[0] != "alice" {
				t.Fatal("lost process health or mount roster")
			}
			if state.CoachMount != tc.wantMount {
				t.Fatalf("unexpected mount %q", state.CoachMount)
			}
			if tc.legacy {
				if state.CoachConfirmedAt != nil {
					t.Fatal("legacy supervisor reported a receipt")
				}
				return
			}
			if state.CoachConfirmedAt == nil {
				t.Fatal("participating supervisor treated as legacy")
			}
			if *state.CoachConfirmedAt != tc.wantAt {
				t.Fatalf("got %d, want %d", *state.CoachConfirmedAt, tc.wantAt)
			}
		})
	}
}
