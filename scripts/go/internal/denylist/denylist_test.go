package denylist

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func refused(file, text string) map[string]bool {
	rules := map[string]bool{}
	for _, hit := range Check(file, []byte(text)) {
		rules[hit.Rule] = true
	}
	return rules
}

func TestRules(t *testing.T) {
	for rule, lines := range map[string]struct{ refused, accepted string }{
		"price": {`
Personal plans are $20, $100 or $200 a month.
it costs $5 per seat
cancel before it ends and you pay $0).
about ~$6–24/mo on a VPS
a $150k salary and $2.5B ARR
a $20bn market
raised $5million
an annual price of $1,000
const label = "$49";
usage: 12 tokens ($0.1235)
billed at 20/mo
${label}: $${(amount / 100).toFixed(2)}/mo
one $/mo figure
against the $1 weekly house allowance
const label = "$5/month";
const label = '$9 PER seat';
Only $5!
Price: $5
about us$5 per seat
costs US\$20 a year
An annual credit of \$100.
costs \$5.
a 20 usd credit
EUR 15
20€
¥500
Twenty-five cents is 25 cents
this charges you for $1 on your computer`, `
local plan_file="$1"
cp $1 $2
case "$1 $2" in
case $1 in
WHERE rolname = $1 AND rolcanlogin
WHERE name = $1 FOR UPDATE
WHERE a IS $1
exec "$0" "$@"
awk '{print $2}' list.txt
awk -F, '{ total += $3 } END { print total }'
html.replace(/<head([^>]*)>/, "<head$1><base>")
name.replace(/(\w+)-(\w+)/, '$1-$2')
echo "\$1 stays literal"
sed "s/^/\$1 /" file
usage: $0 <file>
path="$1/$2"
set at=$1
VAR$1
50–100k sends/mo and 421 h/mo
USDC
USD balance
the euro zone
you get it for $5.`},
		personalEmail: {`
mail chris@gmail.com
a.b+tag@company.io
email: ${uid}@octogee.local
use '@resend.dev' simulator addresses
contact ops@alerts.target.com
page oncall@billing.service.io
write to user@example.com.evil.io
write to user@example.test.evil.io
admin@test.company.com
x@octogee.com.evil.io
x@notsquarepointconsulting.com
x@1000.service.evil.io
sa@example.iam.gserviceaccount.com.evil.io
	chris@gmail.com`, `
user@example.test
owner@example.com, a@example.net, b@example.org
bot@service.example
nobody@octogee.invalid
dev@app.localhost
    @unittest.skipUnless(sys.platform == 'linux', 'linux only')
support@octogee.com
owner: someone@squarepointconsulting.com
${data.google_project.this.number}-compute@developer.gserviceaccount.com
After=user-runtime-dir@1000.service user@1000.service
deployer@octogee.iam.gserviceaccount.com`},
		"TEST environment identity": {`
project: octogee-test
project: octogee-test2
namespace=OCTOGEE-TEST-west
https://api-test.octogee.com.evil.io
--context=gke_octogee_us-central1_octogee-gateway
CTX_gke_acme-123_europe-west4_prod
kubectl --context gke_us-west1_octogee get pods`, `
agentId: "octogee-tester10-coach"
resource "google_pubsub_topic" "gke_notifications" {
KUBE_CONTEXT="gke_${PROJECT_ID}_${REGION}_${CLUSTER_NAME}"`},
		"service account": {`
deployer@octogee.iam.gserviceaccount.com
name@example-prod.iam.gserviceaccount.com
serviceAccounts/octogee-gw%40octogee.iam.gserviceaccount.com
123456789012-compute@developer.gserviceaccount.com
123456789012@cloudbuild.gserviceaccount.com
service-123456789012@gcp-sa-pubsub.iam.gserviceaccount.com
service-123456789012@container-engine-robot.iam.gserviceaccount.com
ci@serverless-robot-prod2.iam.gserviceaccount.com
acme-prod@appspot.gserviceaccount.com
robot@acme-prod.svc.gserviceaccount.com`, `
github-actions@${PROJECT_ID}.iam.gserviceaccount.com
octogee-gateway@__FIREBASE_PROJECT__.iam.gserviceaccount.com
PROJECT_NUMBER-compute@developer.gserviceaccount.com
${n}@cloudbuild.gserviceaccount.com
service-${n}@gcp-sa-pubsub.iam.gserviceaccount.com
service-${n}@serverless-robot-prod.iam.gserviceaccount.com
deployer@example.iam.gserviceaccount.com
example@appspot.gserviceaccount.com
${project}@appspot.gserviceaccount.com
if (!email.endsWith(".iam.gserviceaccount.com")) throw error;`},
		"margin": {`
65% gross margin at 12 h/day
| **Margin** | **10%** |
Gross margin: 65%
the target margins: 40% on Personal
Gross margin > 60%
margin = 40%
gross/margin targets`, `
html, body { margin: 0; min-height: 100%; }
  margin: 12px 0 0;
    anchors.margins: Style.spacing.md
      margins {
  <margins><top>0</top></margins>
gum style --border rounded --margin "0 0 1 0" "Dock"
  margin-top: 4px;
<View style={{margin: 4}}>
"margin": 4,
margin="0 0 1 0"`},
		"partner or portfolio name": {"\nthe Studio\nStudio AI\nOpenAI Studio\nask Dan\nSeven Peaks\nHOBIN", "\nGoogle AI Studio\nstudio lights\nDanube"},
		"GCP project number":        {"\nprojects/94934561284/locations", "\nprojects/123456789012/locations"},
		"admin host":                {"\nhttps://Admin.octogee.com", "\nadmin.example"},
		"monitoring host":           {"\nhttps://monitoring.octogee.com", "\nmonitoring.example"},
		"Stripe":                    {"\npaid through stripe", "\npinstripes"},
		"markup":                    {"\na 10% markup", "\nmarkupsafe"},
		"trial":                     {"\na 14-day trial", "\nindustrial"},
	} {
		for _, line := range strings.Split(lines.refused, "\n")[1:] {
			if !refused("docs/page.md", line)[rule] {
				t.Errorf("%s accepts %q", rule, line)
			}
		}
		for _, line := range strings.Split(lines.accepted, "\n")[1:] {
			if refused("docs/page.md", line)[rule] {
				t.Errorf("%s refuses %q", rule, line)
			}
		}
	}
}

func TestReportsEachRuleOnceForALine(t *testing.T) {
	got := Check("docs/page.md", []byte("fine\nDan pays $20/mo, or $2.5k, to Studio\n\na trial\n"))
	want := []Hit{
		{"docs/page.md", 2, "partner or portfolio name", "Dan"},
		{"docs/page.md", 2, "price", "$20"},
		{"docs/page.md", 4, "trial", "trial"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestExemptions(t *testing.T) {
	const identities = "octogee-test 94934561284 x@acme.iam.gserviceaccount.com admin.octogee.com Seven Peaks"
	for file, want := range map[string]struct{ identities, email, wording bool }{
		"docs/page.md":                             {true, true, true},
		"fleet-controller/go/main_test.go":         {true, true, true},
		"platform-api/src/test-helpers/account.ts": {true, true, true},
		"charts/octogee/templates/tests/pod.yaml":  {true, true, true},
		"desktop/image/attest_boot.py":             {true, true, true},
		vendored[0]:                                {true, true, false},
		vendored[0] + ".ts":                        {true, true, true},
		thirdParty[0]:                              {true, false, true},
		"gateway/openclaw-tarball/ours.ts":         {true, true, true},
		"core/src/fleet-signature.spec.ts":         {},
		"gateway/openclaw-tarball/npm.test.mjs":    {},
		"platform-api/src/test-setup/origins.ts":   {},
		"core/src/fixtures/fleet-keys.ts":          {},
		"desktop/image/test_firewall.py":           {},
		"tests/vitest.config.ts":                   {},
	} {
		if got := len(refused(file, identities)) == 5; got != want.identities {
			t.Errorf("%s: identities refused %v, want %v", file, got, want.identities)
		}
		if got := refused(file, "mail beau@acme.com")[personalEmail]; got != want.email {
			t.Errorf("%s: address refused %v, want %v", file, got, want.email)
		}
		if got := len(refused(file, "stripe markup trial")) == 3; got != want.wording {
			t.Errorf("%s: wording refused %v, want %v", file, got, want.wording)
		}
	}
}

func TestScan(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"README.md":                 "clean",
		"docs/chart.svg":            "<svg>\n<text>costs $5</text></svg>",
		"docs/screenshot.png":       "\x89PNG\x00costs $5",
		"node_modules/dep/index.js": "octogee-test",
		".git/config":               "mail chris@gmail.com",
		policyFiles[0]:              "octogee-test 94934561284",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../octogee-test/config", filepath.Join(root, "docs/config")); err != nil {
		t.Fatal(err)
	}
	files, hits, err := Scan(root)
	if err != nil || files != 4 || !slices.Equal(hits, []Hit{{"docs/chart.svg", 2, "price", "$5"}, {"docs/config", 1, "TEST environment identity", "octogee-test"}}) {
		t.Fatalf("%d files, hits %v, error %v", files, hits, err)
	}
	if got, want := Refusal(hits), "publish refused by the deny list (2 hits):\n  docs/chart.svg:2 price: \"$5\"\n  docs/config:1 TEST environment identity: \"octogee-test\""; got != want {
		t.Errorf("refusal %q, want %q", got, want)
	}
	link := filepath.Join(t.TempDir(), "tree")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if files, linked, err := Scan(link); err != nil || files != 4 || !slices.Equal(linked, hits) {
		t.Errorf("through a link: %d files, hits %v, error %v", files, linked, err)
	}
	images := t.TempDir()
	if err := os.WriteFile(filepath.Join(images, "a.png"), []byte("\x89PNG\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, empty := range []string{filepath.Join(root, "missing"), t.TempDir(), images} {
		if _, _, err := Scan(empty); err == nil {
			t.Errorf("%s passed", empty)
		}
	}
}
