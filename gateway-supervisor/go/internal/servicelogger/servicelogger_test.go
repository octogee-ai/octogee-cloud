package servicelogger

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestLoggerFormatsAndRedacts(t *testing.T) {
	var stdout, stderr bytes.Buffer
	l := NewWithWriters("test-svc", &stdout, &stderr)
	l.Info("hello api_key=supersecret12345")
	l.Warn("warning Authorization: Bearer abcdef1234567890")

	var infoObj map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &infoObj); err != nil {
		t.Fatalf("invalid stdout json: %v (%s)", err, stdout.String())
	}
	if infoObj["severity"] != "INFO" || infoObj["service"] != "test-svc" {
		t.Fatalf("unexpected infoObj: %+v", infoObj)
	}
	if infoObj["message"] != "hello api_key=[redacted]" {
		t.Fatalf("unexpected redacted message: %v", infoObj["message"])
	}

	var warnObj map[string]any
	if err := json.Unmarshal(stderr.Bytes(), &warnObj); err != nil {
		t.Fatalf("invalid stderr json: %v (%s)", err, stderr.String())
	}
	if warnObj["severity"] != "WARNING" {
		t.Fatalf("unexpected warnObj: %+v", warnObj)
	}
	if warnObj["message"] != "warning Authorization: Bearer [redacted]" {
		t.Fatalf("unexpected redacted warn message: %v", warnObj["message"])
	}
}
