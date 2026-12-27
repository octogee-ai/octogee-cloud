package vmroutes

import (
	"strings"
	"testing"
)

func TestDesktopNoteLimitCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, note string
		valid      bool
	}{
		{"500 CJK characters", strings.Repeat("あ", 500), true},
		{"501 CJK characters", strings.Repeat("あ", 501), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note, ok := ParseNoteRequest(map[string]any{"note": tc.note})
			if ok != tc.valid || ok && note != tc.note {
				t.Fatalf("ParseNoteRequest ok=%v, want %v", ok, tc.valid)
			}
		})
	}
}
