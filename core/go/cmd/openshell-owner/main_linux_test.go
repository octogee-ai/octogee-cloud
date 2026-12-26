package main

import (
	"strings"
	"testing"
)

func TestRecoveryOnlyAcceptsPinnedCollectionConfig(t *testing.T) {
	const rendered = `{"BootID":"55df2942-6d58-4adc-870b-d893b07821fb","Enabled":true,"JournalDir":"/state/journal","MeterUID":65532,"Socket":"/run/observer/events.sock","WorkerID":"west"}`
	cfg, err := decode([]byte(rendered))
	if err != nil || cfg.WorkerID != "west" {
		t.Fatal(err)
	}
	for _, bad := range []string{
		rendered + rendered,
		strings.Replace(rendered, "true", "false", 1),
		strings.Replace(rendered, "65532", "59243", 1),
		strings.Replace(rendered, "/state/journal", "/state/evidence", 1),
		strings.Replace(rendered, "/run/observer/", "/tmp/", 1),
		strings.Replace(rendered, `"Enabled":true`, `"Enabled":false,"Enabled":true`, 1),
		strings.Replace(rendered, `"Enabled":true`, `"execute":true,"Enabled":true`, 1),
	} {
		if _, err := decode([]byte(bad)); err == nil {
			t.Error("unexpected owner configuration accepted")
		}
	}
}
