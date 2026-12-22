# CuttleCouncil PR reviews

- Never post `@codex review` or trigger another paid hosted review, even if a receipt is missing or delayed.
- After each push, get the current PR head and author with `gh pr view NUMBER --json headRefOid,author`. Check submitted reviews with `gh api --paginate 'repos/{owner}/{repo}/pulls/NUMBER/reviews'`. Replace `NUMBER` with the PR number.
- Count only a `COMMENTED` review by the PR author whose `commit_id` matches the current full head SHA and whose body contains `<!-- pr-supervisor:v1:SHA -->` with that same SHA. Ignore earlier commits. Both “No actionable findings” and inline findings mean review finished. Address findings and check CI and approvals separately.
- If the receipt is missing, run `cuttlecouncil result octogee-cloud NUMBER` on the supervisor host and verify `head` still matches. `pending-post` means delivery is pending. Wait for the next poll or report the status if blocked. Never request a duplicate review.
