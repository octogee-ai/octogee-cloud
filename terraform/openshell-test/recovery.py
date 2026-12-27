"""Read-only preflight for the managed grants of a quarantined TEST worker."""

import json
import subprocess
import sys


def isolated(request, read):
    project, worker = request["project"], request["worker"]
    tags = json.loads(request["tags"])
    if not isinstance(tags, list) or not all(isinstance(tag, str) and tag for tag in tags):
        return False
    account = f"os-test-{worker}@{project}.iam.gserviceaccount.com"
    principal = "serviceAccount:" + account
    prefix = f"openshell-test-{worker}"
    network = f"/projects/{project}/global/networks/default"
    required = {"INGRESS", "EGRESS"}
    for rule in read("compute", "firewall-rules", "list"):
        if not rule["network"].endswith(network) or rule.get("disabled"):
            continue
        targets = rule.get("targetServiceAccounts", [])
        if targets and account not in targets:
            continue
        # A target tag selects VMs, unlike a source tag which only
        # narrows possible peers and cannot exclude this worker.
        target_tags = rule.get("targetTags", [])
        if not isinstance(target_tags, list) or not all(isinstance(tag, str) and tag for tag in target_tags):
            return False
        if target_tags and not targets and not any(tag in tags for tag in target_tags):
            continue
        direction = rule["direction"]
        if rule.get("allowed") and (account in targets or int(rule["priority"]) < 1):
            return False
        ranges = "sourceRanges" if direction == "INGRESS" else "destinationRanges"
        if (targets == [account] and not target_tags and not rule.get("sourceTags") and not rule.get("sourceServiceAccounts")
                and int(rule["priority"]) == 1
                and rule.get(ranges) == ["0.0.0.0/0"]
                and all(rule.get(key, ["0.0.0.0/0"]) == ["0.0.0.0/0"]
                        for key in ("sourceRanges", "destinationRanges"))
                and rule["name"] == "openshell-test-worker-deny-" + direction.lower() + "-" + worker
                and any(d["IPProtocol"] == "all" for d in rule.get("denied", []))):
            required.discard(direction)
    if required:
        return False

    def revoked(policy):
        return all(principal not in binding["members"] for binding in policy.get("bindings", []))

    if not revoked(read("compute", "disks", "get-iam-policy", prefix + "-state", "--zone=" + request["zone"])):
        return False
    # A failed rotation may have left access to an earlier generation.
    base = prefix + "-bootstrap-g"
    secrets = {row["name"].split("/")[-1] for row in read("secrets", "list")}
    # List is eventually consistent. The append-only generation ledger
    # is authoritative even if a recently granted secret is not listed.
    required = {base + str(n) for n in json.loads(request["generations"])}
    return bool(required) and all(
        revoked(read("secrets", "get-iam-policy", name))
        for name in sorted(required | {s for s in secrets if s.startswith(base)})
    )


if __name__ == "__main__":
    request = json.load(sys.stdin)
    if request["project"] == "example-test":
        sys.exit("Fixture requires a mocked external provider")

    def read(*args):
        return json.loads(subprocess.check_output(
            ["gcloud", *args, "--project=" + request["project"], "--format=json", "--quiet"],
            timeout=45, stdin=subprocess.DEVNULL,
        ))

    print(json.dumps({"isolated": "true" if isolated(request, read) else "false"}))
