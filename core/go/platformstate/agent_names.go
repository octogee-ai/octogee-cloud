package platformstate

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

const projectAgentInfix, agentSuffix = "-proj-", "-coach"

// OwnAgentNames returns the chat names that only uid can own, as the
// owner of the workspace slug.
// "a-proj-b-proj-c-coach" is project "b-proj-c" of "a", but also project "c" of
// "a-proj-b". A name that another account could own is left out, so that a
// caller never deletes the chat account of someone else. Look up the chat
// account before the call: one that appears later can have a new owner.
func (s *Store) OwnAgentNames(ctx context.Context, uid, slug string, names []string) ([]string, error) {
	if !ValidUsername(slug) {
		return nil, nil
	}
	possible := map[string][]string{}
	var others []string
	for _, name := range names {
		if !strings.HasPrefix(name, slug+projectAgentInfix) {
			continue
		}
		possible[name] = nil
		for i := range name {
			if owner := name[:i]; owner != slug && (strings.HasPrefix(name[i:], projectAgentInfix) || name[i:] == agentSuffix) {
				possible[name] = append(possible[name], owner)
				others = append(others, owner)
			}
		}
	}
	var taken []string
	if err := s.Pool().QueryRow(ctx, Qualify(`SELECT ARRAY(
 SELECT slug FROM $schema.users WHERE slug=ANY($1::text[]) OR slug=$2 AND uid<>$3
 UNION SELECT slug FROM $schema.workspaces WHERE slug=ANY($1::text[]) OR slug=$2 AND owner_uid<>$3
 UNION SELECT workspace_slug||$4||project_slug||$5 FROM $schema.workspace_projects WHERE workspace_slug=$2 AND owner_uid<>$3)`, pgx.Identifier{s.Schema()}.Sanitize()), others, slug, uid, projectAgentInfix, agentSuffix).Scan(&taken); err != nil {
		return nil, err
	}
	if slices.Contains(taken, slug) {
		return nil, nil
	}
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		owners, ok := possible[name]
		return !ok || slices.Contains(taken, name) || slices.ContainsFunc(owners, func(owner string) bool { return slices.Contains(taken, owner) })
	}), nil
}
