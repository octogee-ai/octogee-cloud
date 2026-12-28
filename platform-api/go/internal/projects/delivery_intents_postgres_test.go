package projects

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresDeliveryIntents(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("set OCTOGEE_TEST_POSTGRES_DSN")
	}
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "delivery-intents-test")
	must(err)
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("delivery_intents_test_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema})
	must(err)
	store := NewPostgresDeliveryIntentsStore(pool, schema)

	open := func(at int64) *DeliveryIntent {
		t.Helper()
		intent, err := store.OpenIntent(ctx, "acme", "site", "handoff", at)
		must(err)
		return intent
	}
	want := func(got *DeliveryIntent, attempted bool, cursor *string) {
		t.Helper()
		expected := &DeliveryIntent{WorkspaceSlug: "acme", ProjectSlug: "site", Kind: "handoff", StartedAt: 1000, PostAttempted: attempted, RecoveryBefore: cursor}
		if !reflect.DeepEqual(got, expected) {
			t.Fatalf("intent = %+v, want %+v", got, expected)
		}
	}
	if missing, err := store.ReadIntent(ctx, "acme", "site", "handoff"); err != nil || missing != nil {
		t.Fatalf("intent before opening = %+v, %v", missing, err)
	}
	first := open(1000)
	want(first, false, nil)
	must(store.MarkPostAttempted(ctx, "acme", "site", "handoff"))
	want(open(2000), true, nil)

	cursor := "post-1"
	must(store.SetRecoveryCursor(ctx, *first, cursor))
	want(open(2000), true, &cursor)
	replaced := *first
	replaced.StartedAt = 999
	must(store.SetRecoveryCursor(ctx, replaced, "post-2"))
	want(open(2000), true, &cursor)
	must(store.MarkPostAttempted(ctx, "acme", "site", "handoff"))
	want(open(2000), true, nil)

	if missing, err := store.ReadHandoff(ctx, "acme", "site"); err != nil || missing != nil {
		t.Fatalf("handoff before writing = %+v, %v", missing, err)
	}
	handoff := func(generation int, message string) ProjectHandoff {
		return ProjectHandoff{WorkspaceSlug: "acme", ProjectSlug: "site", Generation: generation, Message: message, Identity: map[string]any{"name": "Chip"}}
	}
	for _, step := range []struct {
		name        string
		write, want ProjectHandoff
	}{
		{"first", handoff(2, "second brief"), handoff(2, "second brief")},
		{"late write of an older handoff", handoff(1, "first brief"), handoff(2, "second brief")},
		{"retry of the same handoff", handoff(2, "second brief, retried"), handoff(2, "second brief, retried")},
		{"newer", handoff(3, "third brief"), handoff(3, "third brief")},
	} {
		must(store.WriteHandoff(ctx, step.write))
		got, err := store.ReadHandoff(ctx, "acme", "site")
		must(err)
		if !reflect.DeepEqual(got, &step.want) {
			t.Fatalf("%s: handoff = %+v, want %+v", step.name, got, step.want)
		}
	}
}
