package toolchainhydrator

import (
	"strings"
	"testing"
)

func TestDiagnosticOutputIsCutAtTheLimitOnACodePoint(t *testing.T) {
	got := diagnosticOutput("a" + strings.Repeat("é", maxDiagnosticChars))
	if want := "a" + strings.Repeat("é", maxDiagnosticChars-1) + "…"; got != want {
		t.Fatalf("diagnosticOutput has %d bytes, want %d", len(got), len(want))
	}
}
