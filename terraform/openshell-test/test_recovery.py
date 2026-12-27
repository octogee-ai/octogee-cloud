"""Exercise partial recovery without invoking gcloud."""

from pathlib import Path
import runpy
import unittest

isolated = runpy.run_path(str(Path(__file__).with_name("recovery.py")))["isolated"]


class Recovery(unittest.TestCase):
    def test_each_revocation_is_required(self):
        query = dict(worker="alpha", project="example-test", generations="[7,8]", zone="us-central1-a")
        email = "os-test-alpha@example-test.iam.gserviceaccount.com"
        common = dict(network="/projects/example-test/global/networks/default", targetServiceAccounts=[email])
        deny = [dict(common, direction=d, priority=1, denied=[{"IPProtocol": "all"}],
                     name="openshell-test-worker-deny-" + d.lower() + "-alpha",
                     **{key: ["0.0.0.0/0"]}) for d, key in (("INGRESS", "sourceRanges"), ("EGRESS", "destinationRanges"))]
        for stale in ("none", "equal", "higher", "partial", "outbound", "g8", "ingress", "egress",
                      "allow", "disk", "g6", "g7", "unrelated", "matching", "tagged-deny", "source-deny", "source-tag", "source-account"):
            tags = '["worker"]' if stale in ("matching", "tagged-deny") else "[]"

            def read(*args):
                if args[1] == "firewall-rules":
                    rules = [r for r in deny if r["direction"].lower() != stale]
                    if stale == "source-account":
                        rules[0] = rules[0] | {"sourceServiceAccounts": [email]}
                    if stale == "outbound":
                        rules[1] = rules[1] | {"sourceRanges": ["192.0.2.0/24"]}
                    if stale == "partial":
                        rules[0] = rules[0] | {"destinationRanges": ["192.0.2.0/24"]}
                    if stale in ("equal","higher"):
                        rules.append(dict(network=common["network"], priority=int(stale=="equal"), direction="INGRESS", allowed=[{"IPProtocol":"tcp"}]))
                    if stale in ("unrelated", "matching", "source-tag"):
                        key = "sourceTags" if stale == "source-tag" else "targetTags"
                        rules.append(dict(network=common["network"], priority=0, direction="INGRESS",
                                          allowed=[{"IPProtocol": "tcp"}], **{key: ["other", "worker"]}))
                    if stale in ("tagged-deny", "source-deny"):
                        key = "targetTags" if stale == "tagged-deny" else "sourceTags"
                        rules[0] = rules[0] | {key: ["worker"]}
                    if stale == "allow":
                        rules.append(dict(common, direction="EGRESS", allowed=[{"IPProtocol": "tcp"}]))
                    return rules
                if args[1] == "list":
                    return [dict(name="openshell-test-alpha-bootstrap-g" + n) for n in "67"]
                target = "disk" if args[1] == "disks" else args[-1].split("-")[-1]
                return dict(bindings=[dict(members=["serviceAccount:" + email])] if stale == target else [])
            self.assertEqual(isolated(query | {"tags": tags}, read), stale in ("none", "equal", "unrelated"), stale)


if __name__ == "__main__":
    unittest.main()
