"""Project submitted CuttleCouncil reviews onto GitHub's per-commit checks."""

import json
import os
import re
import subprocess
from urllib.parse import quote

NAME = "CuttleCouncil receipt"
ACTIONS = 15368


def github(path, method="GET", data=None):
    args = ["gh", "api", f"repos/{os.environ['GITHUB_REPOSITORY']}/{path}"]
    if method == "GET":
        args += ["--paginate", "--slurp"]
    else:
        args += ["--method", method, "--input", "-"]
    return json.loads(
        subprocess.check_output(
            args, input=json.dumps(data).encode() if data else None, timeout=90
        )
    )


def received(api, pr):
    sha = pr["head"]["sha"]
    author = (pr["user"] or {}).get("id")
    pages = api(f"pulls/{pr['number']}/reviews?per_page=100")
    return any(
        author
        and (review["user"] or {}).get("id") == author
        and review.get("author_association") in {"MEMBER", "OWNER", "COLLABORATOR"}
        and review["state"] == "COMMENTED"
        and review["commit_id"] == sha
        and f"<!-- pr-supervisor:v1:{sha} -->" in (review["body"] or "")
        for page in pages
        for review in page
    )


def reconcile(api, number):
    # A workflow title only selects work. Re-read the PRs and reviews from GitHub.
    groups = {}
    for page in api("pulls?base=main&state=open&per_page=100"):
        for pr in page:
            groups.setdefault(pr["head"]["sha"], []).append(pr)

    for sha, prs in groups.items():
        if number and not any(pr["number"] == number for pr in prs):
            continue
        if all(pr.get("draft") for pr in prs):
            continue
        # Checks are commit-scoped. A receipt on one PR cannot clear its sibling.
        key = f"cuttlecouncil:v1:{sha}"
        runs = api(
            f"commits/{sha}/check-runs?check_name={quote(NAME)}&filter=all&per_page=100"
        )
        check = max(
            (
                run
                for page in runs
                for run in page["check_runs"]
                if run["app"]["id"] == ACTIONS and run.get("external_id") == key
            ),
            key=lambda run: run["id"],
            default=None,
        )
        missing = [str(pr["number"]) for pr in prs if not received(api, pr)]
        result = {"status": "completed", "conclusion": "success"}
        title = "Receipt verified for this commit"
        summary = "Review complete. Check findings, CI and approvals separately."
        if missing:
            title = "Waiting for CuttleCouncil on this commit"
            summary = (
                "Missing receipt on #"
                + ", #".join(missing)
                + ". Check the local supervisor. Do not request a duplicate review."
            )
            if check and check["status"] == "completed":
                result["conclusion"] = "failure"
            else:
                result = {"status": "in_progress"}
        result["output"] = {"title": title, "summary": summary}
        print(sha, title, summary)
        if not check:
            api(
                "check-runs",
                "POST",
                dict(result, name=NAME, head_sha=sha, external_id=key),
            )
        elif any(check.get(k) != v for k, v in result.items() if k != "output") or (
            check["output"]["summary"] != summary
        ):
            api(f"check-runs/{check['id']}", "PATCH", result)


if __name__ == "__main__":
    hint = re.fullmatch(r"PR ([1-9][0-9]{0,9})", os.getenv("EVENT_TITLE", ""))
    reconcile(github, int(hint[1]) if hint else None)
