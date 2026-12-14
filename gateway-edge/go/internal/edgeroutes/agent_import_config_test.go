package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestImportConfigReadback(t *testing.T) {
	const coach = "octogee-case-coach"
	for _, tc := range []struct {
		name       string
		purpose    configPurpose
		want, code string
		writes     int
	}{
		{"entries", importWorkspacePolicy, "applied", "", 1},
		{"list", importPreference, "applied", "", 1},
		{"lost acknowledgement", importWorkspacePolicy, "applied", "", 1},
		{"mandatory rejected", importWorkspacePolicy, "", "workspace_runtime_policy_failed", 1},
		{"optional rejected", importPreference, "safe_baseline", "", 1},
		{"sibling changed", importPreference, "", "config_changed", 1},
		{"health rollback", importPreference, "safe_baseline", "", 2},
		{"journal failure", importWorkspacePolicy, "", "checkpoint_failed", 0},
		{"restore rejected", restoreImport, "", "config_readback_failed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := importObject{"model": importObject{"primary": "old", "keep": true}, "notes": "stay"}
			sibling := importObject{"name": "second"}
			list := tc.name == "list"
			if list {
				agent["id"] = coach
				sibling["id"] = "other"
			}
			writes := 0
			saved := false
			w := importConfigWriter{dir: t.TempDir(), coach: coach, invoke: func(ctx context.Context, method string, args importObject) (json.RawMessage, error) {
				switch method {
				case "config.get":
					roster := importObject{"entries": importObject{coach: agent, "other": sibling}}
					if list {
						roster = importObject{"list": []any{agent, sibling}}
					}
					return json.Marshal(importObject{"hash": "base", "config": importObject{"agents": roster}})
				case "config.patch":
					if !saved && tc.purpose != restoreImport {
						t.Fatal("patch before checkpoint")
					}
					if args["baseHash"] != "base" {
						t.Fatal("missing baseHash")
					}
					writes++
					var body struct {
						Agents struct {
							Entries map[string]importObject
							List    []importObject
						}
					}
					if err := json.Unmarshal([]byte(args["raw"].(string)), &body); err != nil {
						t.Fatal(err)
					}
					delta := body.Agents.Entries[coach]
					if list {
						if len(body.Agents.List) != 1 || body.Agents.List[0]["id"] != coach {
							t.Fatal("invalid list patch")
						}
						delta = body.Agents.List[0]
					} else if delta == nil || delta["id"] != nil {
						t.Fatal("invalid keyed patch")
					}
					switch tc.name {
					case "optional rejected", "mandatory rejected", "restore rejected":
						return nil, errors.New("rejected")
					case "sibling changed":
						sibling["name"] = "unexpected"
					}
					agent, _ = importMergePatch(agent, delta)
					if tc.name == "lost acknowledgement" {
						return nil, errors.New("closed")
					}
				case "health":
					if tc.name == "health rollback" && writes == 1 {
						return nil, errors.New("unhealthy")
					}
				default:
					t.Fatalf("unexpected method %s", method)
				}
				return nil, nil
			}}
			patch := importObject{"model": importObject{"primary": "new", "add": true}, "extra": true}
			got, err := w.patch(t.Context(), patch, tc.purpose, func(reverse importObject) error {
				if tc.name == "journal failure" {
					return transferError("checkpoint_failed", "journal unavailable")
				}
				want := importObject{"model": importObject{"primary": "old", "add": nil}, "extra": nil}
				if !reflect.DeepEqual(reverse, want) {
					t.Fatalf("reverse patch %#v", reverse)
				}
				saved = true
				return nil
			})
			var transfer *AgentImportError
			if got != tc.want || writes != tc.writes || (tc.code == "" && err != nil) || (tc.code != "" && (!errors.As(err, &transfer) || transfer.Code != tc.code)) {
				t.Fatalf("got %s, %v, %d writes", got, err, writes)
			}
			if got == "safe_baseline" && !reflect.DeepEqual(agent, importObject{"model": importObject{"primary": "old", "keep": true}, "notes": "stay"}) {
				t.Fatalf("not restored %#v", agent)
			}
		})
	}
}
