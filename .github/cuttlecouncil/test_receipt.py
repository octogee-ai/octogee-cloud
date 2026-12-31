import subprocess
import unittest

from receipt import reconcile

HEAD = "a1b2" * 10
OLD = "d4e5" * 10
PR = {"number": 7, "user": {"id": 779559}, "head": {"sha": HEAD}}
MERGED = dict(
    PR, state="closed", base={"ref": "main"}, merged_at="2026-12-01T12:00:00Z"
)
REVIEW = {
    "user": {"id": 779559},
    "author_association": "MEMBER",
    "commit_id": HEAD,
    "state": "COMMENTED",
    "body": f"CuttleCouncil · No actionable findings.\n\n<!-- pr-supervisor:v1:{HEAD} -->",
}


class GitHub:
    def __init__(self):
        self.pulls = [PR]
        self.reviews = {7: []}
        self.associated = []
        self.events = []
        self.checks = []
        self.writes = []

    def __call__(self, path, method="GET", data=None):
        if method == "GET":
            if path.startswith(f"commits/{HEAD}/pulls?"):
                return self.associated
            if path.startswith("actions/workflows/cuttlecouncil-events.yml/runs?"):
                return [{"workflow_runs": self.events}]
            if path.startswith("actions/workflows/"):
                return [{"workflow_runs": []}]
            if path.startswith("pulls?"):
                return [self.pulls]
            if path.startswith("pulls/") and "/reviews?" in path:
                return self.reviews[int(path.split("/")[1])]
            if path.startswith(f"commits/{HEAD}/check-runs?"):
                return [{"check_runs": self.checks}]
        elif (method, path) == ("POST", "check-runs"):
            self.checks.append({"id": 42, "app": {"id": 15368}, **data})
            self.writes.append(data)
            return self.checks[-1]
        elif method == "PATCH":
            check = next(c for c in self.checks if path == f"check-runs/{c['id']}")
            check.update(data)
            self.writes.append(data)
            return check
        raise AssertionError((method, path))


class Receipts(unittest.TestCase):
    def test_wait_then_pass_then_revoke(self):
        api = GitHub()
        api.reviews[7] = [
            [
                dict(REVIEW, author_association="NONE"),
                dict(REVIEW, body=f"<!-- pr-supervisor:v1:{HEAD} -->"),
                dict(REVIEW, state="APPROVED"),
                dict(REVIEW, state="DISMISSED"),
                dict(REVIEW, user={"id": 99}),
                dict(REVIEW, commit_id=OLD),
                dict(REVIEW, body=REVIEW["body"].replace(HEAD, OLD)),
                dict(REVIEW, body=None),
            ]
        ]
        reconcile(api)
        self.assertEqual(api.checks[0]["name"], "CuttleCouncil receipt")
        self.assertEqual(api.checks[0]["head_sha"], HEAD)
        self.assertEqual(api.checks[0]["status"], "in_progress")
        api.reviews[7] = [[dict(REVIEW, commit_id=OLD)] * 100, [REVIEW]]
        reconcile(api)
        reconcile(api)
        self.assertEqual(len(api.writes), 2)
        self.assertEqual(api.checks[0]["conclusion"], "success")
        api.reviews[7] = [[dict(REVIEW, body="marker removed")]]
        reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "failure")

    def test_pre_rename_receipt_from_the_same_publisher(self):
        api = GitHub()
        api.reviews[7] = [
            [
                dict(
                    REVIEW,
                    body=f"Automated review · codex · {HEAD[:12]}\n\n<!-- pr-supervisor:v1:{HEAD} -->",
                )
            ]
        ]
        reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "success")

    def test_same_commit_needs_both_receipts(self):
        api = GitHub()
        api.pulls.append(dict(PR, number=8))
        api.reviews[7] = [[REVIEW]]
        api.reviews[8] = [[]]
        reconcile(api)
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
        reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "success")

    def test_no_success_on_missing_identity_or_closed_pr(self):
        api = GitHub()
        api.pulls = [dict(PR, user=None)]
        api.reviews[7] = [[dict(REVIEW, user=None)]]
        reconcile(api)
        self.assertEqual(api.checks[0]["status"], "in_progress")
        api.pulls = []
        reconcile(api)
        self.assertEqual(len(api.writes), 1)

    def test_collaborator_copying_the_entire_review_is_not_the_publisher(self):
        api = GitHub()
        api.pulls = [dict(PR, user={"id": 99})]
        api.reviews[7] = [
            [dict(REVIEW, user={"id": 99}, author_association="COLLABORATOR")]
        ]
        reconcile(api)
        self.assertEqual(api.checks[0]["status"], "in_progress")

    def test_refresh_all_siblings_after_close_or_move(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        api.pulls.extend(
            [
                dict(PR, number=8),
                dict(PR, number=9, draft=True),
                dict(PR, number=10, user={"id": 99}),
            ]
        )
        api.reviews.update({8: [[]], 9: [[]], 10: [[]]})
        reconcile(api)
        self.assertEqual(api.checks[0]["status"], "in_progress")
        api.pulls.pop(1)
        reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "success")

    def test_failed_first_lookup_does_not_hide_a_later_revocation(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.pulls.insert(0, dict(PR, number=6, head={"sha": OLD}))
        api.reviews[7] = [[]]

        def outage(path, *args):
            if path.startswith(f"commits/{OLD}/"):
                raise OSError("GitHub unavailable")
            return api(path, *args)

        with self.assertRaises(RuntimeError):
            reconcile(outage)
        self.assertEqual(api.checks[0]["conclusion"], "failure")

    def test_unreadable_reviews_revoke_previous_success(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        del api.reviews[7]
        with self.assertRaises(RuntimeError):
            reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "failure")
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "success")

    def test_merge_preserves_success_on_close_and_sweep_but_reuse_needs_review(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.pulls = []
        api.associated = [[dict(MERGED, head={"sha": OLD})], [MERGED]]
        reconcile(api, "Recheck " + HEAD)
        api.events = [{"display_title": f"Recheck {HEAD} {HEAD}"}]
        reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "success")
        self.assertEqual(len(api.writes), 1)

        api.pulls = [dict(PR, number=8)]
        api.reviews[8] = [[]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "failure")
        api.reviews[8] = [[REVIEW]]
        reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "success")
        # Closing #8 without merging must not fall back to #7's merge.
        api.pulls = []
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_event_replay_revokes_a_merged_receipt_after_dismissal(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.pulls = []
        api.associated = [[MERGED]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "success")

        api.reviews[7] = [[dict(REVIEW, state="DISMISSED")]]
        api.events = [{"display_title": "Recheck " + HEAD}]
        reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_unbound_legacy_success_cannot_prove_a_missing_sibling_merged(self):
        api = GitHub()
        api.pulls.append(dict(PR, number=8))
        api.reviews[7] = api.reviews[8] = [[REVIEW]]
        reconcile(api)
        api.checks[0]["output"]["summary"] = (
            "Review complete. Check findings, CI and approvals separately."
        )
        api.pulls = []
        api.associated = [[MERGED]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_sweep_retires_a_reused_draft_without_event_history(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.pulls = []
        api.associated = [[MERGED]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(len(api.writes), 1)
        api.pulls = [dict(PR, number=8, draft=True)]
        reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_merge_evidence_is_specific_to_the_head_main_and_live_receipt(self):
        for change in [
            dict(merged_at=None), dict(base={"ref": "release"}),
            dict(head={"sha": OLD}), dict(user={"id": 123}), dict(state="open"),
            dict(number=8), {},
        ]:
            with self.subTest(change=change):
                api = GitHub()
                api.reviews[7] = api.reviews[8] = [[REVIEW]]
                reconcile(api)
                api.pulls = []
                api.associated = [[dict(MERGED, **change)]]
                if not change:
                    api.reviews[7] = [[dict(REVIEW, state="DISMISSED")]]
                reconcile(api, "Recheck " + HEAD)
                self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_all_reviewed_siblings_must_have_merged_and_drafts_retire_success(self):
        api = GitHub()
        api.pulls.append(dict(PR, number=8))
        api.reviews[7] = api.reviews[8] = [[REVIEW]]
        reconcile(api)
        api.pulls = []
        api.associated = [[dict(MERGED, number=8), MERGED]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(len(api.writes), 1)
        api.pulls = [dict(PR, number=9, draft=True)]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_reuse_seen_only_in_the_later_commit_lookup_retires_success(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.pulls = []
        api.associated = [[MERGED], [dict(MERGED, number=8, state="open", merged_at=None)]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_both_merged_siblings_need_live_receipts(self):
        api = GitHub()
        api.pulls.append(dict(PR, number=8))
        api.reviews[7] = api.reviews[8] = [[REVIEW]]
        reconcile(api)
        api.pulls = []
        api.associated = [[MERGED, dict(MERGED, number=8)]]
        api.reviews[8] = [[dict(REVIEW, state="DISMISSED")]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_partial_merge_cannot_preserve_a_shared_success(self):
        api = GitHub()
        api.pulls.append(dict(PR, number=8))
        api.reviews[7] = api.reviews[8] = [[REVIEW]]
        reconcile(api)
        api.pulls = []
        api.associated = [[MERGED]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_merge_cannot_promote_or_resurrect_a_receipt(self):
        api = GitHub()
        reconcile(api)
        api.reviews[7] = [[REVIEW]]
        api.pulls = []
        api.associated = [[MERGED]]
        reconcile(api, "Recheck " + HEAD)
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")
        self.assertEqual(len(api.writes), 2)

    def test_reuse_during_review_lookup_retires_the_shared_success(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.pulls = []
        api.associated = [[MERGED]]

        def concurrent_open(path, *args):
            if path.startswith("pulls/7/reviews?"):
                api.pulls = [dict(PR, number=8)]
            return api(path, *args)

        reconcile(concurrent_open, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_transient_merge_lookup_failure_does_not_rewrite_success(self):
        for endpoint in ("pulls?", f"commits/{HEAD}/pulls?", "pulls/7/reviews?"):
            with self.subTest(endpoint=endpoint):
                api = GitHub()
                api.reviews[7] = [[REVIEW]]
                reconcile(api)
                api.pulls = []
                api.associated = [[MERGED]]
                unavailable = True

                def flaky(path, *args):
                    nonlocal unavailable
                    if unavailable and path.startswith(endpoint):
                        unavailable = False
                        raise OSError("temporary outage")
                    return api(path, *args)

                reconcile(flaky, "Recheck " + HEAD)
                self.assertEqual(api.checks[0]["conclusion"], "success")
                self.assertEqual(len(api.writes), 1)

    def test_recovery_rechecks_reviews_if_final_membership_lookup_fails(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.pulls = []
        api.associated = [[MERGED]]
        reviewed = False

        def dismissal(path, *args):
            nonlocal reviewed
            if path.startswith("pulls/7/reviews?"):
                reviewed = True
            if reviewed and path.startswith("pulls?") and api.reviews[7] == [[REVIEW]]:
                api.reviews[7] = [[dict(REVIEW, state="DISMISSED")]]
                raise OSError("temporary outage")
            return api(path, *args)

        reconcile(dismissal, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_merge_lookup_outage_does_not_leave_a_stale_success(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.pulls = []

        def outage(path, *args):
            if path.startswith(f"commits/{HEAD}/pulls?"):
                raise OSError("unavailable")
            return api(path, *args)

        with self.assertRaises(RuntimeError):
            reconcile(outage, "Recheck " + HEAD)
        self.assertNotEqual(api.checks[0]["conclusion"], "success")

    def test_departure_invalidates_receipt_before_reuse(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.pulls = []
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")
        api.pulls = [dict(PR, number=8)]
        api.reviews[8] = [[]]
        reconcile(api)
        self.assertEqual(api.checks[0]["conclusion"], "failure")
        api.reviews[8] = [[REVIEW]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "success")

    def test_an_untrusted_hint_cannot_create_or_confirm_a_check(self):
        api = GitHub()
        api.pulls = []
        reconcile(api, "Recheck " + HEAD)
        reconcile(api, "Recheck ../../actions")
        self.assertFalse(api.writes)

    def test_event_ignores_unrelated_heads_and_untrusted_authors(self):
        api = GitHub()
        api.pulls.extend(
            [dict(PR, number=n, head={"sha": f"{n:040x}"}) for n in range(100, 350)]
        )
        api.reviews[7] = [[REVIEW]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "success")
        api.pulls = [dict(PR, user={"id": 99})]
        api.reviews.clear()
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "failure")

    def test_close_pending_then_reopen_and_recover_a_missed_departure(self):
        api = GitHub()
        reconcile(api)
        api.pulls = []
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["status"], "completed")
        self.assertIn(api.checks[0]["conclusion"], ["failure", "cancelled"])
        api.pulls = [PR]
        api.reviews[7] = [[REVIEW]]
        reconcile(api, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "success")
        api.pulls = []

        def history(path, *args):
            if path.startswith("actions/workflows/cuttlecouncil-events"):
                return [
                    {
                        "workflow_runs": [
                            {"display_title": "Recheck " + HEAD + " " + HEAD}
                        ]
                    }
                ]
            return api(path, *args)

        reconcile(history)
        self.assertIn(api.checks[0]["conclusion"], ["failure", "cancelled"])

    def test_known_success_is_blocked_during_a_membership_outage(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)

        def outage(path, *args):
            if path.startswith("pulls?"):
                raise OSError("unavailable")
            return api(path, *args)

        with self.assertRaises(OSError):
            reconcile(outage, "Recheck " + HEAD)
        self.assertEqual(api.checks[0]["conclusion"], "failure")

    def test_older_missed_closure_replays_from_last_successful_sweep(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.pulls = []

        def history(path, *args):
            if path.startswith("actions/workflows/cuttlecouncil.yml/runs"):
                return [{"workflow_runs": [{"created_at": "2026-11-08T01:00:00Z"}]}]
            if path.startswith("actions/workflows/cuttlecouncil-events.yml/runs"):
                runs = (
                    [{"display_title": "Recheck " + HEAD}]
                    if "2026-11-08" in path
                    else []
                )
                return [{"workflow_runs": runs}]
            return api(path, *args)

        reconcile(history)
        self.assertEqual(api.checks[0]["conclusion"], "cancelled")

    def test_revocation_covers_every_published_copy(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        reconcile(api)
        api.checks.append(dict(api.checks[0], id=43))
        api.reviews[7] = [[]]
        reconcile(api)
        self.assertEqual([c["conclusion"] for c in api.checks], ["failure", "failure"])

    def test_windows_line_endings(self):
        api = GitHub()
        api.reviews[7] = [[dict(REVIEW, body=REVIEW["body"].replace("\n", "\r\n"))]]
        reconcile(api)
        self.assertEqual(api.checks[0].get("conclusion"), "success")

    def test_missing_departure_hint_does_not_poison_history(self):
        api = GitHub()
        api.pulls = []

        def unavailable(path, *args):
            if path.startswith("commits/"):
                raise subprocess.CalledProcessError(
                    1,
                    "gh",
                    output=f'[{{"message":"No commit found for SHA: {HEAD}","status":"422"}}]'.encode(),
                )
            return api(path, *args)

        reconcile(unavailable, "Recheck " + HEAD)
        self.assertFalse(api.writes)
        api.pulls = [PR]
        with self.assertRaises(RuntimeError):
            reconcile(unavailable, "Recheck " + HEAD)

    def test_outage_during_first_wait_keeps_the_check_pending(self):
        for prefix in ("pulls?", "pulls/7/reviews"):
            with self.subTest(prefix=prefix):
                api = GitHub()
                reconcile(api)

                def unavailable(path, *args):
                    if path.startswith(prefix):
                        raise OSError("GitHub unavailable")
                    return api(path, *args)

                with self.assertRaises((RuntimeError, OSError)):
                    reconcile(unavailable, "Recheck " + HEAD)
                reconcile(api)
                self.assertEqual(api.checks[0]["status"], "in_progress")
                self.assertEqual(len(api.writes), 1)

    def test_first_sweep_limits_history_and_still_discovers_all_ready_heads(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]

        def bounded(path, *args):
            if (
                path.startswith("actions/workflows/cuttlecouncil-events")
                and "created=" not in path
            ):
                raise RuntimeError("unbounded history")
            return api(path, *args)

        reconcile(bounded)
        self.assertEqual(api.checks[0]["conclusion"], "success")

    def test_coalesced_case_variant_rechecks_live_state(self):
        api = GitHub()
        api.reviews[7] = [[REVIEW]]
        title = f"Recheck {HEAD} {HEAD}"
        reconcile(api, title)
        self.assertEqual(api.checks[0]["conclusion"], "success")
        api.reviews[7] = [[dict(REVIEW, state="DISMISSED")]]
        # Actions may replace a pending title with a case variant.
        reconcile(api, title.upper())
        self.assertEqual(api.checks[0]["conclusion"], "failure")
