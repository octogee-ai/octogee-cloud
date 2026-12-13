package modelcatalog

import (
	_ "embed"
	"encoding/json"
)

//go:embed catalog.json
var catalog []byte

type Summary struct {
	Ref      string `json:"ref"`
	Label    string `json:"label"`
	Provider string `json:"provider"`
}

var Entries []map[string]any
var Labels = map[string]string{}
var Visible, Operations []Summary
var providers = map[string]string{}

func init() {
	if err := json.Unmarshal(catalog, &Entries); err != nil {
		panic(err)
	}
	for _, entry := range Entries {
		item := Summary{Ref: entry["ref"].(string), Label: entry["label"].(string), Provider: entry["provider"].(string)}
		if item.Ref == "" || item.Label == "" || item.Provider == "" || Labels[item.Ref] != "" {
			panic("invalid model catalog entry")
		}
		Labels[item.Ref] = item.Label
		providers[item.Ref] = item.Provider
		if entry["hidden"] != true {
			Visible = append(Visible, item)
			if item.Provider == "openrouter" {
				Operations = append(Operations, item)
			}
		}
	}
}

func Valid(ref string) bool    { return Labels[ref] != "" }
func ValidOps(ref string) bool { return providers[ref] == "openrouter" }
