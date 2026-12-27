package webauthn

import (
	"strings"
	"testing"
)

func TestFailureResponseIsCutAsTypeScriptWithoutSplittingACharacter(t *testing.T) {
	res := NewFailureResponse("a"+strings.Repeat("é", 70), "a"+strings.Repeat("あ", 600))
	if res.Error == nil || res.Error.Name != "a"+strings.Repeat("é", 63) || res.Error.Message != "a"+strings.Repeat("あ", 499) {
		t.Fatalf("NewFailureResponse = %+v", res.Error)
	}
}

func TestFailureValidationCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure Failure
		valid   bool
	}{
		{"64 accented characters in the name", Failure{Name: strings.Repeat("é", 64), Message: "m"}, true},
		{"500 CJK characters in the message", Failure{Name: "NotAllowedError", Message: strings.Repeat("あ", 500)}, true},
		{"501 CJK characters in the message", Failure{Name: "NotAllowedError", Message: strings.Repeat("あ", 501)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsValidFailure(&tc.failure); got != tc.valid {
				t.Fatalf("IsValidFailure = %v, want %v", got, tc.valid)
			}
		})
	}
}
