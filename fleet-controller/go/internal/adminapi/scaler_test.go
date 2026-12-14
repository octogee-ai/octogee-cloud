package adminapi

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"testing"
)

func TestScalerStateFencesAndReplacementPairs(t *testing.T) {
	pair := func(a, b string) any {
		return map[string]any{"sourceGatewayId": a, "targetGatewayId": b, "updatedAt": 1}
	}
	for _, c := range []struct {
		name  string
		seq   any
		pairs []any
		valid bool
	}{
		{"absent", nil, nil, true}, {"preserved", 2, []any{pair("a", "b")}, true}, {"bad sequence", -1, nil, false}, {"self", 0, []any{pair("a", "a")}, false}, {"duplicate", 1, []any{pair("a", "b"), pair("b", "c")}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, err := parseScalerWrite(map[string]any{"expectedSequence": c.seq, "replacements": c.pairs})
			if (err == nil) != c.valid {
				t.Fatalf("unexpected error %v", err)
			}
			if err != nil {
				return
			}
			if len(w.replacements) != len(c.pairs) || w.matches(nil) != (c.seq == nil) || w.matches(&platformstate.SharedPoolScalerState{ActionSequence: 2}) != (c.seq == 2) {
				t.Fatalf("missing sequence or pair %+v", w)
			}
		})
	}
}
