package middleware

import "testing"

func TestHeldBuilderGitAccessCoversOnlyTheRestoreAndItsOwnPrerequisites(t *testing.T) {
	for action, allowed := range map[string]bool{
		"GET /internal/gitea/user-pubkeys":               true,
		"GET /internal/gitea/repo-exists":                true,
		"POST /internal/gitea/ensure-user":               true,
		"POST /internal/gitea/ensure-project-coach-repo": true,
		"POST /internal/gitea/http-token":                true,
		"POST /internal/gitea/ensure-system-config-repo": false,
		"POST /internal/gitea/archive-repo":              false,
		"POST /internal/gitea/user-pubkeys":              false,
	} {
		if HeldGitActionAllowed(action) != allowed {
			t.Errorf("%s: allowed=%v, want %v", action, !allowed, allowed)
		}
	}
}
