package projects

import (
	"context"
	"encoding/base64"
	"errors"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
)

type ProjectSeed struct {
	Description   string
	Visibility    string
	Docs, Starter []ProjectStarterFile
	Retry         bool
	ExpectedID    *int64
}

var errProjectRepo = errors.New("project repository unavailable or changed")

func (p *PlatformStateProjectsStore) EnsureProjectRepo(ctx context.Context, wid, pid string, seed ProjectSeed) (int64, bool, error) {
	if p.GitHost == nil {
		return 0, false, errProjectRepo
	}
	ref := hosts.GitRepoRef{Owner: hosts.WorkspaceGiteaOrg(wid), Repo: hosts.ProjectRepoName(pid)}
	private := seed.Visibility != "public"
	data, status, err := p.GitHost.ProjectRequest(ctx, ref, "", "GET", "", nil)
	if err != nil {
		return 0, false, err
	}
	var id int64
	created := false
	switch status {
	case 404:
		if seed.ExpectedID != nil {
			return 0, false, errProjectRepo
		}
		id, err = p.GitHost.CreateProjectRepo(ctx, wid, pid, seed.Description, private)
		if err != nil {
			return 0, false, err
		}
		created = true
	case 200:
		row, _ := data.(map[string]any)
		id = workingRepositoryID(row["id"])
		if !seed.Retry || id == 0 || row["full_name"] != ref.Owner+"/"+ref.Repo || row["private"] != private || row["default_branch"] != "main" || seed.ExpectedID != nil && *seed.ExpectedID != id {
			return 0, false, errProjectRepo
		}
	default:
		return 0, false, errProjectRepo
	}
	for _, group := range []struct {
		files   []ProjectStarterFile
		starter bool
		message string
	}{
		{seed.Docs, false, "auto: seed project playbook"},
		{seed.Starter, true, "auto: seed project starter"},
	} {
		if err := seedAbsentFiles(ctx, p.GitHost, ref, group.files, group.starter, group.message); err != nil {
			return id, created, err
		}
	}
	return id, created, nil
}

// A partially present starter is user-owned. Never mix a fresh lockfile into
// an existing application. Playbook files can be restored independently.
func seedAbsentFiles(ctx context.Context, git *hosts.GiteaGitHost, ref hosts.GitRepoRef, files []ProjectStarterFile, allAbsent bool, message string) error {
	var pending []map[string]string
	for _, f := range files {
		_, status, err := git.ProjectRequest(ctx, ref, "", "GET", "/contents/"+f.Path, nil)
		if err != nil {
			return err
		}
		if status == 200 {
			if allAbsent {
				return nil
			}
			continue
		}
		if status != 404 {
			return errProjectRepo
		}
		content := f.Content
		if f.Encoding != "base64" {
			content = base64.StdEncoding.EncodeToString([]byte(content))
		}
		pending = append(pending, map[string]string{"operation": "create", "path": f.Path, "content": content})
	}
	if len(pending) == 0 {
		return nil
	}
	_, status, err := git.ProjectRequest(ctx, ref, "", "POST", "/contents", map[string]any{"message": message, "branch": "main", "files": pending})
	if err != nil {
		return err
	}
	if status/100 != 2 {
		return errProjectRepo
	}
	return nil
}
