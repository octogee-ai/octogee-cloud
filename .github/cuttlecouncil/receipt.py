"""Project submitted CuttleCouncil reviews onto GitHub's per-commit checks."""

from datetime import datetime, timedelta, timezone
import json
import os
import re
import subprocess
from urllib.parse import quote

NAME = "CuttleCouncil receipt"
ACTIONS = 15368
# The authenticated GitHub account used by this organization's local publisher.
# A collaborator must not be able to self-issue a receipt by copying the marker.
PUBLISHER = 779559


def github(path, method="GET", data=None):
    args = ["gh", "api", f"repos/{os.environ['GITHUB_REPOSITORY']}/{path}"]
    if path.startswith("actions/workflows/cuttlecouncil.yml/runs?"):
        return [json.loads(subprocess.check_output(args, timeout=90))]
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
        author == PUBLISHER
        and (review["user"] or {}).get("id") == author
        and review.get("author_association") in {"MEMBER", "OWNER", "COLLABORATOR"}
        and review["state"] == "COMMENTED"
        and review["commit_id"] == sha
        and (review["body"] or "").startswith(
            (
                "CuttleCouncil · ",
                "CuttleCouncil automated review · ",
                "Automated review · ",
            )
        )
        and review["body"]
        .replace("\r\n", "\n")
        .rstrip()
        .endswith(f"\n\n<!-- pr-supervisor:v1:{sha} -->")
        for page in pages
        for review in page
    )


API_ERRORS = (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError)


def candidates(title):
    # Concurrency keys ignore case. Equivalent titles must refresh the
    # same commits regardless of which signal survives coalescing.
    hint = re.fullmatch(r"recheck ([0-9a-f]{40})(?: ([0-9a-f]{40}))?", title.lower())
    return {sha for sha in hint.groups() if sha} if hint else set()


def reconcile(api, title=None):
    # Event titles select work, never supply proof. Periodic/manual runs also
    # replay recent events so missed departures can retire orphaned checks.
    groups = {}
    history_error = None
    if title is None:
        try:
            # A failed/late sweep must not advance the replay window. Use
            # the start of the last successful scheduled run, not wall time.
            last = api(
                "actions/workflows/cuttlecouncil.yml/runs?event=schedule&status=success&per_page=1"
            )[0]["workflow_runs"]
            since = (
                last[0]["created_at"]
                if last
                else (datetime.now(timezone.utc) - timedelta(hours=6)).strftime(
                    "%Y-%m-%dT%H:%M:%SZ"
                )
            )
            window = "created=%3E%3D" + quote(since) + "&"
            for page in api(
                f"actions/workflows/cuttlecouncil-events.yml/runs?{window}per_page=100"
            ):
                for run in page["workflow_runs"]:
                    for sha in candidates(run["display_title"]):
                        groups.setdefault(sha, [])
        except API_ERRORS as exc:
            history_error = exc
    else:
        groups = {sha: [] for sha in candidates(title)}
        if not groups:
            return
    try:
        for page in api("pulls?base=main&state=open&per_page=100"):
            for pr in page:
                sha = pr["head"]["sha"]
                if not pr.get("draft") and (title is None or sha in groups):
                    groups.setdefault(sha, []).append(pr)
    except API_ERRORS:
        for sha in groups:
            try:
                invalidate(
                    api, existing(api, sha), "Unable to verify current pull requests."
                )
            except API_ERRORS:
                print(f"Could not revoke {sha}")
        raise

    failures = []
    for sha, prs in sorted(groups.items(), key=lambda item: not item[1]):
        try:
            update_check(api, sha, prs)
        except API_ERRORS as exc:
            print(f"Could not reconcile {sha}: {type(exc).__name__}")
            failures.append(sha)
    if history_error:
        raise history_error
    if failures:
        raise RuntimeError("Receipt checks failed for " + ", ".join(failures))


def update_check(api, sha, prs):
    # GitHub checks belong to commits. An outsider copying a reviewed head
    # cannot issue a receipt or veto the operator's review of that commit.
    # Policy: the local service only publishes reviews on its operator's own
    # PRs. Outside contributions go through a maintainer-owned PR. A review
    # submitted on behalf of another author is not a supervisor receipt.
    owned = [pr for pr in prs if (pr["user"] or {}).get("id") == PUBLISHER]
    try:
        checks = existing(api, sha)
    except subprocess.CalledProcessError as exc:
        # A stale or fabricated event can point to an absent commit. Only
        # ignore GitHub's explicit missing-SHA response for a departed head.
        if not prs and f"No commit found for SHA: {sha}".encode() in (
            exc.output or b""
        ):
            return
        raise
    if not prs:
        invalidate(
            api,
            checks,
            "Archived because this commit has no ready PR on main.",
            "cancelled",
        )
        return
    try:
        missing = [
            str(pr["number"])
            for pr in (owned or prs)
            if not owned or not received(api, pr)
        ]
    except API_ERRORS:
        invalidate(
            api, checks, "GitHub reviews could not be verified. Reconcile again."
        )
        raise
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
        if any(check["status"] == "completed" for check in checks):
            result["conclusion"] = "failure"
        else:
            result = {"status": "in_progress"}
    result["output"] = {"title": title, "summary": summary}
    print(sha, title, summary)
    if not checks:
        api(
            "check-runs",
            "POST",
            dict(
                result, name=NAME, head_sha=sha, external_id=f"cuttlecouncil:v1:{sha}"
            ),
        )
    else:
        update_all(api, checks, result)


def existing(api, sha):
    key = f"cuttlecouncil:v1:{sha}"
    runs = api(
        f"commits/{sha}/check-runs?check_name={quote(NAME)}&filter=all&per_page=100"
    )
    return [
        run
        for page in runs
        for run in page["check_runs"]
        if run["app"]["id"] == ACTIONS and run.get("external_id") == key
    ]


def update_all(api, checks, result):
    failure = None
    for check in checks:
        if (
            all(check.get(k) == v for k, v in result.items() if k != "output")
            and check["output"]["summary"] == result["output"]["summary"]
        ):
            continue
        try:
            api(f"check-runs/{check['id']}", "PATCH", result)
        except API_ERRORS as exc:
            failure = exc
    if failure:
        raise failure


def invalidate(api, checks, reason, conclusion="failure"):
    active = [
        c
        for c in checks
        if (conclusion == "cancelled" and c["status"] != "completed")
        or c.get("conclusion") == "success"
    ]
    update_all(
        api,
        active,
        {
            "status": "completed",
            "conclusion": conclusion,
            "output": {"title": "Receipt no longer verified", "summary": reason},
        },
    )


if __name__ == "__main__":
    title = (
        os.getenv("EVENT_TITLE", "")
        if os.environ["GITHUB_EVENT_NAME"] == "workflow_run"
        else None
    )
    reconcile(github, title)
