// Command refresh-model-catalog updates every copy of the model catalog from
// OpenRouter's public list and the direct models in this package.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const openRouterSource = "https://openrouter.ai/api/v1/models?supported_parameters=tools"

type untrackedModel struct {
	Provider string         `json:"provider"`
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Cost     map[string]any `json:"cost"`
}

type report struct {
	Source                string           `json:"source"`
	UpdatedAt             string           `json:"updatedAt"`
	OpenRouterCount       int              `json:"openrouterCount"`
	Written               []string         `json:"written"`
	UntrackedDirectModels []untrackedModel `json:"untrackedDirectModels"`
}

func fetch(ctx context.Context, source string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return nil, fmt.Errorf("OpenRouter models returned HTTP %d", response.StatusCode)
	}
	return io.ReadAll(response.Body)
}

func untrackedDirectModels(checkout string) ([]untrackedModel, error) {
	untracked := []untrackedModel{}
	if checkout == "" {
		return untracked, nil
	}
	known := directIDs()
	for _, provider := range []string{"anthropic", "openai", "google"} {
		raw, err := os.ReadFile(filepath.Join(checkout, "extensions", provider, "openclaw.plugin.json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var manifest any
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return nil, fmt.Errorf("%s manifest: %w", provider, err)
		}
		catalog := object(object(object(object(manifest)["modelCatalog"])["providers"])[provider])
		for _, value := range list(catalog["models"]) {
			model := object(value)
			id, name, cost := text(model["id"]), text(model["name"]), object(model["cost"])
			input, _ := cost["input"].(float64)
			output, _ := cost["output"].(float64)
			if id == "" || known[provider][id] || input <= 0 && output <= 0 {
				continue
			}
			if name == "" {
				name = id
			}
			untracked = append(untracked, untrackedModel{provider, id, name, cost})
		}
	}
	return untracked, nil
}

func refresh(ctx context.Context, args []string, source string, out io.Writer) error {
	flags := flag.NewFlagSet("refresh-model-catalog", flag.ContinueOnError)
	root := flags.String("root", "", "repository to update")
	syncOnly := flags.Bool("sync-only", false, "rewrite the other copies from the committed OpenRouter list")
	asJSON := flags.Bool("json", false, "print the result as JSON")
	today := flags.String("today", time.Now().UTC().Format(time.DateOnly), "date of the update")
	checkout := flags.String("openclaw-checkout", "", "OpenClaw checkout to search for direct models that are not listed here")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *root == "" || flags.NArg() > 1 || *syncOnly && flags.NArg() > 0 {
		return errors.New("usage: refresh-models.sh [--json] [--today=YYYY-MM-DD] [--openclaw-checkout=DIR] [--sync-only | RESPONSE_FILE]")
	}
	if _, err := time.Parse(time.DateOnly, *today); err != nil {
		return err
	}

	var entries []entry
	var payload []byte
	var err error
	updatedAt := *today
	switch {
	case *syncOnly:
		payload, err = os.ReadFile(filepath.Join(*root, openRouterTS))
		if err == nil {
			entries, updatedAt, err = readOpenRouterTS(string(payload))
		}
	case flags.NArg() == 1:
		payload, err = os.ReadFile(flags.Arg(0))
	default:
		payload, err = fetch(ctx, source)
	}
	if err == nil && !*syncOnly {
		entries, err = parseOpenRouter(payload, *today)
	}
	if err != nil {
		return err
	}
	untracked, err := untrackedDirectModels(*checkout)
	if err != nil {
		return err
	}

	outputs := []struct{ path, content string }{
		{openRouterTS, renderOpenRouterTS(entries, updatedAt)},
		{directTS, renderDirectTS()},
		{coreJSON, renderCore(entries)},
		{prebootGo, renderPreboot(entries)},
		{brokerGo, renderBroker(entries)},
	}
	if *syncOnly {
		outputs = outputs[1:]
	}
	result := report{source, updatedAt, len(entries), nil, untracked}
	for _, output := range outputs {
		if err := os.WriteFile(filepath.Join(*root, output.path), []byte(output.content), 0o644); err != nil {
			return err
		}
		result.Written = append(result.Written, output.path)
	}
	if *asJSON {
		_, err = fmt.Fprintln(out, compact(result))
		return err
	}
	fmt.Fprintf(out, "Updated %d tool-capable OpenRouter models (%s) in %s\n", result.OpenRouterCount, updatedAt, strings.Join(result.Written, ", "))
	if len(untracked) > 0 {
		fmt.Fprintln(out, "Bundled OpenClaw direct models not yet in scripts/go/cmd/refresh-model-catalog/direct.go:")
		for _, model := range untracked {
			fmt.Fprintf(out, "  - %s/%s (%s)\n", model.Provider, model.ID, model.Name)
		}
	}
	return nil
}

func main() {
	if err := refresh(context.Background(), os.Args[1:], openRouterSource, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		os.Exit(1)
	}
}
