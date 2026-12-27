package projects

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
)

type SeedCatalog struct {
	Docs     map[string]map[string][]ProjectStarterFile `json:"docs"`
	Starters map[string][]ProjectStarterFile            `json:"starters"`
}

func validateSeedCatalog(c *SeedCatalog) error {
	if c == nil || len(c.Docs["default"]) == 0 || len(c.Starters["vite-static"]) == 0 {
		return errors.New("missing project seed templates")
	}
	for _, kinds := range c.Docs {
		for recipe := range validRecipeSet {
			docs := kinds[recipe]
			if len(docs) < 7 || docs[0].Path != "README.md" {
				return errors.New("incomplete project playbook")
			}
			if err := ValidateProjectStarterFiles(append(append([]ProjectStarterFile(nil), docs...), c.Starters[recipe]...)); err != nil {
				return err
			}
		}
	}
	return nil
}

func LoadSeedCatalog(path string) (*SeedCatalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c SeedCatalog
	if err = json.Unmarshal(data, &c); err != nil {
		return nil, err
	}
	if err := validateSeedCatalog(&c); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *SeedCatalog) render(wid, slug, name, tagline, kind, recipe, date string) (docs, starter []ProjectStarterFile) {
	if c == nil {
		c = BuiltInSeedCatalog()
	}
	if c.Docs[kind] == nil {
		kind = "default"
	}
	tagline = strings.TrimSpace(tagline)
	if tagline == "" {
		tagline = "Describe your project in one sentence."
	}
	replace := strings.NewReplacer("{{name}}", name, "{{tagline}}", tagline, "{{workspace}}", wid, "{{slug}}", slug, "{{date}}", date)
	render := func(files []ProjectStarterFile) []ProjectStarterFile {
		out := make([]ProjectStarterFile, len(files))
		for i, f := range files {
			if f.Encoding != "base64" {
				f.Content = replace.Replace(f.Content)
			}
			out[i] = f
		}
		return out
	}
	return render(c.Docs[kind][recipe]), render(c.Starters[recipe])
}
