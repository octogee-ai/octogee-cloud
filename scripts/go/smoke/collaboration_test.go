package smoke

import (
	"strings"
	"testing"
)

func TestATeammateHasProjectAccessOnlyWhileInvited(t *testing.T) {
	t.Parallel()
	open := func(kind string, afterRemoval bool) func(*cluster) {
		return func(c *cluster) {
			c.open = func(resource string, revoked bool) bool {
				return strings.HasPrefix(resource, kind) && revoked == afterRemoval
			}
		}
	}
	alter := func(resource, reader string, onceMoved bool, change func(object)) func(*cluster) {
		return func(c *cluster) {
			c.alter = func(got, by string, moved bool, value any) {
				if got == resource && by == reader && moved == onceMoved {
					change(value.(object))
				}
			}
		}
	}
	permission := func(name string, granted bool) func(object) {
		return func(repository object) { repository["permissions"].(object)[name] = granted }
	}
	for name, broken := range map[string]struct {
		faults func(*cluster)
		want   string
	}{
		"listed before":            {open("home", false), "Private project appears in the teammate's Project Home before they were added"},
		"chat before":              {open("general", false), "Unauthorized teammate could read project chat"},
		"an outage, not a refusal": {func(c *cluster) { c.outage = true }, "returned HTTP 500"},
		"team chat before":         {open("public", false), "Unauthorized teammate could read team chat before the grant"},
		"code before":              {open("git", false), "Unauthorized teammate could read the project repository"},
		"invites themself":         {open("invite", false), "Unauthorized teammate could add themself to the project"},
		"listed after":             {open("home", true), "Revoked project still appears in the teammate’s Project Home"},
		"in the team after":        {open("team", true), "Teammate still belongs to the project’s Mattermost team"},
		"chat after":               {open("general", true), "Unauthorized teammate could read project chat after removal"},
		"team chat after":          {open("public", true), "Unauthorized teammate could"},
		"code after":               {open("git", true), "Unauthorized teammate could read the project repository after removal"},
		"public channel":           {alter("channel", "lin", false, func(channel object) { channel["type"] = "O" }), "The default project is not private on both hosts"},
		"public repository":        {alter("repository", "lin", false, func(repository object) { repository["private"] = false }), "The default project is not private on both hosts"},
		"administers the code":     {alter("repository", "ada", false, permission("admin", true)), "with non-admin write repository access before the move"},
		"cannot push":              {alter("repository", "ada", true, permission("push", false)), "with non-admin write repository access after the owner moved to an isolated gateway"},
		"other code":               {alter("file", "ada", true, func(file object) { file["content"] = "b3RoZXI=" }), "The teammate could not read commit 0123456789abcdef0123456789abcdef01234567"},
		"may invite others":        {alter("home", "ada", true, func(project object) { project["canAddMember"] = true }), "Unexpected teammate access in Project Home after the owner moved"},
		"another review":           {alter("review", "lin", true, func(post object) { post["message"] = "other" }), "The owner and teammate could not both read the same review after the owner moved"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.env["OCTOGEE_KIND_ISOLATED_TEAMMATE"] = "ada"
			broken.faults(c)
			c.smoke(isolatedSmoke).Refused(t, broken.want)
		})
	}
}

func TestTheOwnersWriteSurvivesOnlyAConcurrentPush(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		write  func(attempt int) (int, bool)
		writes int
		want   string // the refusal that ends the smoke
	}{
		"pushes during two writes": {func(attempt int) (int, bool) { return []int{403, 500, 0}[attempt-1], attempt < 3 }, 3, ""},
		"a refusal without a push": {func(int) (int, bool) { return 403, false }, 1, "returned HTTP 403: {\"message\":\"write 1 is rejected\"}"},
		"an outage without a push": {func(int) (int, bool) { return 500, false }, 1, "returned HTTP 500: {\"message\":\"write 1 is rejected\"}"},
		"another kind of refusal":  {func(int) (int, bool) { return 422, true }, 1, "returned HTTP 422: {\"message\":\"write 1 is rejected\"}"},
		"a push during each write": {func(int) (int, bool) { return 403, true }, 3, "returned HTTP 403: {\"message\":\"write 3 is rejected\"}"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.env["OCTOGEE_KIND_ISOLATED_TEAMMATE"] = "ada"
			c.write = tc.write
			if result := c.smoke(isolatedSmoke); tc.want == "" {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.want)
			}
			if c.writes != tc.writes {
				t.Errorf("wrote %d times, want %d", c.writes, tc.writes)
			}
		})
	}
}
