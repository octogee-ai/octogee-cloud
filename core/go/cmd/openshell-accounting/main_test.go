package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRejectUnsafeRequests(t *testing.T) {
	for _, input := range []string{"{}", `{"environment":"prod","op":"install"}`, `{"environment":"test","op":"prune","keepDays":0}`, `{"environment":"test","op":"install","billing":true}`, `{"environment":"test","op":"install"} {}`} {
		if _, err := decode(strings.NewReader(input)); err == nil {
			t.Fatal("unsafe input", input)
		}
	}
	if _, err := decode(bytes.NewReader(make([]byte, 4194305))); err == nil {
		t.Fatal("unbounded request")
	}
	if _, err := decode(strings.NewReader(`{"environment":"test","op":"install"}`)); err != nil {
		t.Fatal(err)
	}
}
