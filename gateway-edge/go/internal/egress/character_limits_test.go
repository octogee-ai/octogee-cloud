package egress

import (
	"strings"
	"testing"
)

func TestRefusalMessageIsCutAtTwoHundredCharactersOnACodePoint(t *testing.T) {
	for _, tc := range []struct {
		name, message, want string
	}{
		{"150 accented characters", strings.Repeat("é", 150), strings.Repeat("é", 150)},
		{"201 characters after an ASCII letter", "a" + strings.Repeat("é", 200), "a" + strings.Repeat("é", 199)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := EncodeFrame(Frame{Type: FrameRefused, ID: 1, Reason: 5, Message: tc.message})
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := DecodeFrame(raw)
			if err != nil || decoded.Message != tc.want {
				t.Fatalf("refusal message of %d bytes err=%v, want %d bytes", len(decoded.Message), err, len(tc.want))
			}
		})
	}
}
