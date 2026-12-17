package prebootconfig

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

func TestPlatformModelRefsMatchSharedCatalog(t *testing.T) {
	raw, err := os.ReadFile("../../../../core/go/modelcatalog/catalog.json")
	if err != nil {
		t.Fatalf("read shared core catalog.json: %v", err)
	}
	var entries []struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("unmarshal core catalog.json: %v", err)
	}
	want := make([]string, len(entries))
	for i, entry := range entries {
		want[i] = entry.Ref
	}
	got := PlatformModelRefs()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PlatformModelRefs() diverged from core/go/modelcatalog/catalog.json: got %d refs, want %d refs", len(got), len(want))
	}

	anthropicIDs := map[string]bool{}
	for _, entry := range ModelCatalogForProvider("anthropic") {
		anthropicIDs[entry.ID] = true
	}
	for _, id := range []string{"anthropic/claude-opus-5-5", "anthropic/claude-sonnet-5-5", "anthropic/claude-haiku-5-5"} {
		if !anthropicIDs[id] {
			t.Errorf("missing direct Anthropic model %s in prebootconfig catalog", id)
		}
	}

	vertexIDs := map[string]bool{}
	for _, entry := range ModelCatalogForProvider("vertex") {
		vertexIDs[entry.ID] = true
	}
	for _, id := range []string{"vertex/claude-opus-5-5", "vertex/claude-sonnet-5-5", "vertex/claude-haiku-5-5"} {
		if vertexIDs[id] {
			t.Errorf("unexpected unverified Vertex model %s in prebootconfig catalog", id)
		}
	}
}
