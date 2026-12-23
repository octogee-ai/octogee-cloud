import unittest

from receipt import reconcile

HEAD = "a1b2" * 10
OLD = "d4e5" * 10
PR = {"number": 7, "user": {"id": 81}, "head": {"sha": HEAD}}
REVIEW = {
    "user": {"id": 81},
    "author_association": "MEMBER",
    "commit_id": HEAD,
    "state": "COMMENTED",
    "body": f"CuttleCouncil · No actionable findings.\n\n<!-- pr-supervisor:v1:{HEAD} -->",
}


class GitHub:
    def __init__(self):
        self.pulls = [PR]
        self.reviews = {7: []}
        self.checks = []
        self.writes = []

    def __call__(self, path, method="GET", data=None):
        if method == "GET":
            if path.startswith("pulls?"):
                return [self.pulls]
            if path.startswith("pulls/") and "/reviews?" in path:
                return self.reviews[int(path.split("/")[1])]
            if path.startswith(f"commits/{HEAD}/check-runs?"):
                return [{"check_runs": self.checks}]
        elif (method, path) == ("POST", "check-runs"):
            self.checks.append({"id": 42, "app": {"id": 15368}, **data})
            self.writes.append(data)
            return
        elif (method, path) == ("PATCH", "check-runs/42"):
            self.checks[0].update(data)
            self.writes.append(data)
            return
        raise AssertionError((method, path))


class Receipts(unittest.TestCase):
    def test_wait_then_pass_then_revoke(self):
        api = GitHub()
        api.reviews[7] = [
            [
                dict(REVIEW, author_association="NONE"),
                dict(REVIEW, state="APPROVED"),
                dict(REVIEW, state="DISMISSED"),
                dict(REVIEW, user={"id": 99}),
                dict(REVIEW, commit_id=OLD),
                dict(REVIEW, body=REVIEW["body"].replace(HEAD, OLD)),
                dict(REVIEW, body=None),
            ]
        ]
        reconcile(api, 7)
        self.assertEqual(api.checks[0]["name"], "CuttleCouncil receipt")
        self.assertEqual(api.checks[0]["head_sha"], HEAD)
        self.assertEqual(api.checks[0]["status"], "in_progress")
        api.reviews[7] = [[dict(REVIEW, commit_id=OLD)] * 100, [REVIEW]]
        reconcile(api, 7)
        reconcile(api, None)
        self.assertEqual(len(api.writes), 2)
        self.assertEqual(api.checks[0]["conclusion"], "success")
        api.reviews[7] = [[dict(REVIEW, body="marker removed")]]
        reconcile(api, 7)
        self.assertEqual(api.checks[0]["conclusion"], "failure")

    def test_same_commit_needs_both_receipts(self):
        api = GitHub()
        api.pulls.append(dict(PR, number=8))
        api.reviews[7] = [[REVIEW]]
        api.reviews[8] = [[]]
        reconcile(api, 7)
        self.assertEqual(api.checks[0]["status"], "in_progress")
        api.reviews[8] = [
            [
                dict(
                    REVIEW,
                    body=REVIEW["body"].replace(
                        "No actionable findings.",
                        "Automated review with inline findings",
                    ),
                )
            ]
        ]
        reconcile(api, 8)
        self.assertEqual(api.checks[0]["conclusion"], "success")

    def test_no_success_on_missing_identity_or_closed_pr(self):
        api = GitHub()
        api.pulls = [dict(PR, user=None)]
        api.reviews[7] = [[dict(REVIEW, user=None)]]
        reconcile(api, 7)
        self.assertEqual(api.checks[0]["status"], "in_progress")
        api.pulls = []
        reconcile(api, 7)
        self.assertEqual(len(api.writes), 1)
