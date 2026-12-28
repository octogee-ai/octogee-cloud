package catalog

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

func TestCommittedModelCatalogsMatchTheSharedCatalog(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	copyFile := func(name string) {
		t.Helper()
		raw, err := os.ReadFile(scripttest.Path(name))
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.CopyFS(filepath.Join(root, "shared/dist"), os.DirFS(scripttest.Path("shared/dist"))); err != nil {
		t.Fatalf("build the shared package first: %v", err)
	}
	copyFile("shared/package.json")
	copyFile("shared/refresh-model-catalog.mjs")
	copyFile("shared/types/openrouter-model-catalog.generated.ts")
	generated := []string{
		"core/go/modelcatalog/catalog.json",
		"gateway-supervisor/go/internal/prebootconfig/openrouter_catalog_data.go",
		"llm-broker/go/internal/broker/openrouter_catalog.go",
	}
	for _, name := range generated {
		target := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	scripttest.Script{Path: node, Args: []string{filepath.Join(root, "shared/refresh-model-catalog.mjs"), "--sync-only"}, Dir: root}.Run(t).Succeeded(t)

	for _, name := range generated {
		want, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(scripttest.Path(name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("%s does not match the shared model catalog; run node shared/refresh-model-catalog.mjs --sync-only", name)
		}
	}
}

// The platform API and the secret resolver each test that they accept exactly these providers.
func TestKeyProvidersOfferedAreTheOnesTheBrokersAccept(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	const list = `import(process.argv[1]).then(m => console.log([...m.MODEL_CREDENTIAL_STATIC_PROVIDER_IDS].sort().join(" ")))`
	offered := scripttest.Script{Path: node, Args: []string{"-e", list, scripttest.Path("shared/dist/types/model-credentials.js")}}.Run(t).Succeeded(t)
	if want := "anthropic grok minimax openai openai-compatible openrouter"; strings.TrimSpace(offered.Stdout) != want {
		t.Errorf("the shared catalog offers %s, the brokers accept %s", offered.Stdout, want)
	}
}
