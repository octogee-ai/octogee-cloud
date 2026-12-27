package jstext

import (
	"strings"
	"testing"
)

func TestLengthCountsUTF16CodeUnits(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{"", 0},
		{"hello", 5},
		{"ééééé", 5},
		{"あいう", 3},
		{"👍a👍", 5},
		{"a👍b", 4},
		{"é👍あ", 4},
		{strings.Repeat("あ", 700), 700},
		{strings.Repeat("é", 200), 200},
		{"\xff", 1},
	} {
		if got := Length(tc.in); got != tc.want {
			t.Errorf("Length(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestTruncateMatchesJavaScriptSliceWithoutSplittingACodePoint(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"hello", []string{"", "h", "he", "hel", "hell", "hello"}},
		{"ééééé", []string{"", "é", "éé", "ééé", "éééé", "ééééé"}},
		{"あいう", []string{"", "あ", "あい", "あいう"}},
		{"👍a👍", []string{"", "", "👍", "👍a", "👍a", "👍a👍"}},
		{"a👍b", []string{"", "a", "a", "a👍", "a👍b"}},
		{"é👍あ", []string{"", "é", "é", "é👍", "é👍あ"}},
	} {
		for max, want := range tc.want {
			if got := Truncate(tc.in, max); got != want {
				t.Errorf("Truncate(%q, %d) = %q, want %q", tc.in, max, got, want)
			}
		}
		if got := Truncate(tc.in, len(tc.want)+10); got != tc.in {
			t.Errorf("Truncate(%q) past its length = %q", tc.in, got)
		}
	}
}
