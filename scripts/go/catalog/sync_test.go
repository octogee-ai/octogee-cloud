package catalog

import (
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

func TestTheGoAndTypeScriptCatalogsOfferTheSameModels(t *testing.T) {
	const list = `Promise.all(process.argv.slice(1).map(m => import(m))).then(([catalog, agents]) => {
	const row = hidden => e => ({ ref: agents.modelRefForCatalogEntry(e), provider: e.provider, id: e.id, label: e.label, billing: "platform", contextTokens: e.contextTokens, reasoningEfforts: e.reasoningEfforts, defaultReasoningEffort: e.defaultReasoningEffort, hidden });
	console.log(JSON.stringify([...catalog.MODEL_CATALOG.map(row()), ...catalog.VERTEX_MODEL_CATALOG.map(row(true))]));
})`
	offered := scripttest.Script{Path: nodetest.Binary(t), Args: []string{"-e", list, scripttest.Path("shared/dist/types/model-catalog.js"), scripttest.Path("shared/dist/types/agent-models.js")}}.Run(t).Succeeded(t)
	rows := nodetest.Decode[[]map[string]any]
	want := rows(t, nodetest.Read(t, scripttest.Path("core/go/modelcatalog/catalog.json")))
	if got := rows(t, offered.Stdout); !reflect.DeepEqual(got, want) {
		t.Errorf("TypeScript offers %d models, Go %d, or one differs; build the shared package, then run pnpm run refresh:models --sync-only", len(got), len(want))
	}
}

// The platform API and the secret resolver each test that they accept exactly these providers.
func TestKeyProvidersOfferedAreTheOnesTheBrokersAccept(t *testing.T) {
	const list = `import(process.argv[1]).then(m => console.log([...m.MODEL_CREDENTIAL_STATIC_PROVIDER_IDS].sort().join(" ")))`
	offered := scripttest.Script{Path: nodetest.Binary(t), Args: []string{"-e", list, scripttest.Path("shared/dist/types/model-credentials.js")}}.Run(t).Succeeded(t)
	if want := "anthropic grok minimax openai openai-compatible openrouter"; strings.TrimSpace(offered.Stdout) != want {
		t.Errorf("the shared catalog offers %s, the brokers accept %s", offered.Stdout, want)
	}
}
