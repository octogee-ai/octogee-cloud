package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestTextCutsMatchJavaScriptSliceWithoutSplittingACodePoint(t *testing.T) {
	for _, tc := range []struct {
		in         string
		head, tail []string
	}{
		{"hello", []string{"", "h", "he", "hel", "hell", "hello"}, []string{"", "o", "lo", "llo", "ello", "hello"}},
		{"ééééé", []string{"", "é", "éé", "ééé", "éééé", "ééééé"}, []string{"", "é", "éé", "ééé", "éééé", "ééééé"}},
		{"あいう", []string{"", "あ", "あい", "あいう"}, []string{"", "う", "いう", "あいう"}},
		{"a👍b", []string{"", "a", "a", "a👍", "a👍b"}, []string{"", "b", "b", "👍b", "a👍b"}},
		{"é👍あ", []string{"", "é", "é", "é👍", "é👍あ"}, []string{"", "あ", "あ", "👍あ", "é👍あ"}},
	} {
		for max := range tc.head {
			if got := truncateText(tc.in, max); got != tc.head[max] {
				t.Errorf("truncateText(%q, %d) = %q, want %q", tc.in, max, got, tc.head[max])
			}
			if got := lastText(tc.in, max); got != tc.tail[max] {
				t.Errorf("lastText(%q, %d) = %q, want %q", tc.in, max, got, tc.tail[max])
			}
		}
	}
}

func TestBrokerFailureCutsTheBodyAtTwoHundredCharactersOnACodePoint(t *testing.T) {
	resp := &http.Response{StatusCode: 502, Body: io.NopCloser(strings.NewReader("a" + strings.Repeat("é", 200)))}
	if got, want := BrokerFailure("broker", resp).Error(), "broker: HTTP 502 a"+strings.Repeat("é", 199); got != want {
		t.Fatalf("BrokerFailure has %d bytes, want %d", len(got), len(want))
	}
}
