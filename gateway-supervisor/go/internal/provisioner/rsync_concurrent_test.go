package provisioner

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func TestRsyncAuthDigestAndNegotiation(t *testing.T) {
	// Computed with openssl: the key, then the challenge, in unpadded base64.
	for algo, want := range map[string]string{
		"sha512": "3fKpSRO0/NPMB8p1xOGVae3J7yPLOWa9qb0hVqy8+U5kePozMZqx9jR3Gm4HFM1EBdlm2eY2wzRuDBJ8nHfVuA",
		"sha256": "1ANUf7XYShd2Nx4rf/9kEsqk1jphg9/sxajfqT//THQ",
		"sha1":   "E7Um8SaDSV4OJNcmJGsBbG/Es+4",
		"md5":    "OC0mwVRatrKaBdWkrafwSQ",
		"md4":    "Kx6IoYPnEaSxt99n7ax89g",
	} {
		if got, ok := rsyncAuthDigest(algo, "secretkey", "testchallenge123456789"); !ok || got != want {
			t.Errorf("%s digest = (%q, %v), want %q", algo, got, ok, want)
		}
	}
	if _, ok := rsyncAuthDigest("bogus", "k", "c"); ok {
		t.Fatal("accepted unsupported digest")
	}

	proto, digests, ok := parseRsyncGreeting("@RSYNCD: 31.0 sha512 sha256 sha1 md5 md4\n")
	if !ok || proto != 31 || len(digests) != 5 || digests[1] != "sha256" {
		t.Fatalf("unexpected parsed greeting: %d %v %v", proto, digests, ok)
	}
	if algo := chooseRsyncAuthAlgo(31, []string{"sha256"}, 31, digests); algo != "sha256" {
		t.Fatalf("algo = %q, want sha256", algo)
	}
	if algo := chooseRsyncAuthAlgo(31, []string{"sha256"}, 31, nil); algo != "md5" {
		t.Fatalf("algo = %q, want md5", algo)
	}
	if algo := chooseRsyncAuthAlgo(31, []string{"sha256"}, 29, nil); algo != "md4" {
		t.Fatalf("algo = %q, want md4", algo)
	}
	if algo := chooseRsyncAuthAlgo(29, nil, 31, digests); algo != "md4" {
		t.Fatalf("algo = %q, want md4", algo)
	}
	if algo := chooseRsyncAuthAlgo(31, []string{"sha256"}, 31, []string{"md5"}); algo != "" {
		t.Fatalf("algo = %q, want empty on mismatch", algo)
	}
}

func TestTransferMuxConcurrentRoutingOnSinglePort(t *testing.T) {
	origProbe, origRecv := rsyncGreetingProbe, rsyncReceiverFn
	t.Cleanup(func() {
		rsyncGreetingProbe = origProbe
		rsyncReceiverFn = origRecv
	})
	rsyncGreetingProbe = func() (string, int, []string, error) {
		return "@RSYNCD: 31.0 sha256\n", 31, []string{"sha256"}, nil
	}

	var mu sync.Mutex
	received := make(map[string]string)
	rsyncReceiverFn = func(_ context.Context, conn *tls.Conn, clientBR *bufio.Reader, _ string, config string) error {
		if _, err := io.WriteString(conn, "@RSYNCD: OK\n"); err != nil {
			return err
		}
		line, err := clientBR.ReadString('\n')
		if err != nil {
			return err
		}
		mu.Lock()
		received[config] = strings.TrimSpace(line)
		mu.Unlock()
		return nil
	}

	reserve, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bind := reserve.Addr().(*net.TCPAddr).AddrPort()
	_ = reserve.Close()

	m := &MigrationHTTPState{}
	slugs := []string{"alice", "bob", "charlie", "dana"}
	listeners := make(map[string]*transferListener, len(slugs))
	configs := make(map[string]string, len(slugs))
	keys := make(map[string]string, len(slugs))

	var sharedCert string
	for i, slug := range slugs {
		tmp := t.TempDir()
		stage := filepath.Join(tmp, "stage")
		if err := os.Mkdir(stage, 0700); err != nil {
			t.Fatal(err)
		}
		k := fmt.Sprintf("key-%s-%d", slug, i+1)
		keys[slug] = k
		l, err := m.openTransferSession(tmp, stage, bind, netip.MustParseAddr("127.0.0.1"), transferCredentials{user: "migration", key: k})
		if err != nil {
			t.Fatalf("openTransferSession(%s): %v", slug, err)
		}
		listeners[slug] = l
		configs[slug] = l.config
		if i == 0 {
			sharedCert = l.cert
		} else {
			if l.addr != bind {
				t.Fatalf("%s bound %v, want %v", slug, l.addr, bind)
			}
			if l.cert != sharedCert {
				t.Fatalf("%s got mismatched mux cert", slug)
			}
		}
	}

	dialAndAuth := func(transferKey, payload string) error {
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM([]byte(sharedCert))
		conn, err := tls.Dial("tcp", bind.String(), &tls.Config{RootCAs: roots, ServerName: migrationServerName, MinVersion: tls.VersionTLS13})
		if err != nil {
			return err
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		greet, err := br.ReadString('\n')
		if err != nil || !strings.HasPrefix(greet, "@RSYNCD: 31.0 sha256") {
			return fmt.Errorf("unexpected greeting %q err=%v", greet, err)
		}
		if _, err := io.WriteString(conn, "@RSYNCD: 31.0 sha512 sha256 sha1 md5\nstate\n"); err != nil {
			return err
		}
		chalLine, err := br.ReadString('\n')
		if err != nil || !strings.HasPrefix(chalLine, "@RSYNCD: AUTHREQD ") {
			return fmt.Errorf("unexpected challenge %q err=%v", chalLine, err)
		}
		challenge := strings.TrimSpace(strings.TrimPrefix(chalLine, "@RSYNCD: AUTHREQD "))
		digest, ok := rsyncAuthDigest("sha256", transferKey, challenge)
		if !ok {
			return fmt.Errorf("digest failed")
		}
		if _, err := io.WriteString(conn, "migration "+digest+"\n"); err != nil {
			return err
		}
		reply, err := br.ReadString('\n')
		if err != nil {
			return err
		}
		if strings.TrimSpace(reply) != "@RSYNCD: OK" {
			return fmt.Errorf("auth rejected: %s", strings.TrimSpace(reply))
		}
		_, err = io.WriteString(conn, payload+"\n")
		return err
	}

	if err := dialAndAuth("wrong-key", "nope"); err == nil {
		t.Fatal("wrong key succeeded")
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(slugs))
	for _, slug := range slugs {
		wg.Add(1)
		go func(slug string) {
			defer wg.Done()
			if err := dialAndAuth(keys[slug], "payload-"+slug); err != nil {
				errs <- fmt.Errorf("%s: %w", slug, err)
				return
			}
			select {
			case <-listeners[slug].done:
				if listeners[slug].err != nil {
					errs <- fmt.Errorf("%s listener err: %w", slug, listeners[slug].err)
				}
			case <-time.After(5 * time.Second):
				errs <- fmt.Errorf("%s timed out waiting for listener", slug)
			}
		}(slug)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	for _, slug := range slugs {
		if got := received[configs[slug]]; got != "payload-"+slug {
			t.Fatalf("%s routed payload = %q, want %q", slug, got, "payload-"+slug)
		}
	}

	tmp := t.TempDir()
	stage := filepath.Join(tmp, "stage")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	next, err := m.openTransferSession(tmp, stage, bind, netip.MustParseAddr("127.0.0.1"), transferCredentials{user: "migration", key: "next-key"})
	if err != nil {
		t.Fatalf("reopen mux after drain: %v", err)
	}
	defer next.stop()
	if next.cert == sharedCert {
		t.Fatal("mux reused certificate after draining to zero sessions")
	}
	interruptTransfer(t, next)
	select {
	case <-next.done:
		if next.err == nil {
			t.Fatal("sole interrupted session reported nil error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sole interrupted session did not fail promptly")
	}
}

func TestConcurrentMultiSlugSharedImportsOverlapOnSinglePort(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux rsync 3 and openssl")
	}
	if _, err := os.Stat(rsyncBin); err != nil {
		t.Skip("requires rsync")
	}
	slugs := []string{"alice", "bob", "charlie", "dana"}
	uidBySlug := map[string]string{"alice": "u1", "bob": "u2", "charlie": "u3", "dana": "u4"}
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		slug, _ := body["slug"].(string)
		uid, _ := body["uid"].(string)
		if slug == "" && uid != "" {
			for s, u := range uidBySlug {
				if u == uid {
					slug = s
					break
				}
			}
		}
		if uid == "" && slug != "" {
			uid = uidBySlug[slug]
		}
		switch r.URL.Path {
		case "/internal/fleet/user-snapshot":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": map[string]any{
					"uid": uid, "slug": slug, "gatewayId": "src", "status": "complete",
					"persona": nil, "planInputs": map[string]any{}, "contextTemplateKey": "test",
				},
			})
		case "/internal/fleet/uid-for-slug":
			_ = json.NewEncoder(w).Encode(map[string]any{"uid": uid})
		case "/internal/fleet/assignment-roster":
			assignments := make([]map[string]any, 0, len(slugs))
			for _, s := range slugs {
				assignments = append(assignments, map[string]any{"uid": uidBySlug[s], "epoch": 1, "state": "quiescing"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"assignments": assignments})
		case "/internal/fleet/agent-anchors/read":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"anchors": []map[string]any{{"agentId": "octogee-" + slug + "-coach", "storeId": "11111111-aaaa-bbbb-cccc-dddddddddddd", "schema": "test"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer broker.Close()

	fixture := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(fixture, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	reserve, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(reserve.Addr().(*net.TCPAddr).Port)
	_ = reserve.Close()

	sha := strings.Repeat("b", 40)
	env := func(k string) string {
		switch k {
		case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
			return fixture
		case "FLEET_BROKER_URL", "OCTOGEE_API_URL":
			return broker.URL
		case "POD_UID":
			return "pod-shared-dst"
		case "MIGRATION_RSYNC_PORT":
			return port
		}
		return ""
	}

	pub, key := testEd25519Pair(t)
	src, dst := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dst, "openclaw.json"), []byte(`{"agents":{"entries":{"octogee-unmatched-route":{}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	sourceLife := &LifecycleService{Broker: NewProvisionerBroker("src", "r", env, broker.Client())}
	from := &MigrationHTTPState{
		GatewayID:        "src",
		OpenClawDir:      src,
		PublicKey:        pub,
		LookupEnv:        env,
		Runtime:          NewRuntimeTracker(),
		Lifecycle:        sourceLife,
		ReadImportPermit: func(context.Context, string) (string, error) { return "permitted", nil },
	}
	to := &MigrationHTTPState{
		GatewayID:        "dst",
		OpenClawDir:      dst,
		PublicKey:        pub,
		LookupEnv:        env,
		Runtime:          NewRuntimeTracker(),
		Lifecycle:        &LifecycleService{},
		ReadImportPermit: func(context.Context, string) (string, error) { return "permitted", nil },
	}
	defer to.closeAllReceiving()

	for _, slug := range slugs {
		for _, rel := range []string{
			filepath.Join("customers", slug, "note.txt"),
			filepath.Join("agents", "octogee-"+slug+"-coach", "openclaw-agent.sqlite"),
		} {
			p := filepath.Join(src, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
				t.Fatal(err)
			}
			content := "payload-" + slug
			if strings.HasSuffix(rel, ".sqlite") {
				content = "fixture"
			}
			if err := os.WriteFile(p, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}

	call := signedTransferCall(t, key)
	prepared := make(map[string]map[string]any, len(slugs))
	keys := make(map[string]string, len(slugs))

	var firstPort float64
	var firstCert string
	for i, slug := range slugs {
		transferKey := fmt.Sprintf("unique-key-%s-%d", slug, i+1)
		keys[slug] = transferKey
		res := call(to, "prepare-rsync-import", map[string]any{
			"migrationId":       "mig-" + slug,
			"slug":              slug,
			"mode":              "pre",
			"rpcPhase":          "prepare-rsync-import",
			"transferUser":      "migration",
			"transferKey":       transferKey,
			"sourcePodIp":       "127.0.0.1",
			"transferAttemptId": "att-1",
			"transferAttempt":   1,
		}, 200)
		prepared[slug] = res
		if i == 0 {
			firstPort = res["port"].(float64)
			firstCert = res["certificatePem"].(string)
		} else {
			if res["port"].(float64) != firstPort {
				t.Fatalf("slug %s bound port %v, want shared port %v", slug, res["port"], firstPort)
			}
			if res["certificatePem"].(string) != firstCert {
				t.Fatalf("slug %s got different mux cert while port active", slug)
			}
		}
	}

	if len(to.receiving) != len(slugs) {
		t.Fatalf("receiving count = %d, want %d", len(to.receiving), len(slugs))
	}

	call(to, "prepare-rsync-import", map[string]any{
		"migrationId":       "mig-alice-other",
		"slug":              "alice",
		"mode":              "pre",
		"rpcPhase":          "prepare-rsync-import",
		"transferUser":      "migration",
		"transferKey":       "other-key",
		"sourcePodIp":       "127.0.0.1",
		"transferAttemptId": "att-1",
		"transferAttempt":   1,
	}, 409)

	runEligibility := func(slug string) error {
		p, err := to.configPreflight(&SignedMigrationEnvelope{
			Slug:        slug,
			MigrationID: "mig-" + slug,
			Parsed: map[string]any{
				"gatewayId":               "dst",
				"uid":                     "u-" + slug,
				"targetOpenClawSourceSha": sha,
				"sharedEligibility":       map[string]any{"targetPodUid": "pod-shared-dst"},
			},
		})
		if err != nil {
			return err
		}
		p.installed = func(string) (string, error) { return sha, nil }
		_, err = p.run(t.Context())
		return err
	}
	if err := runEligibility("erin"); err != nil {
		t.Fatalf("unrelated slug preflight failed while 4 imports active: %v", err)
	}
	if err := runEligibility("alice"); err == nil {
		t.Fatal("active slug preflight succeeded while alice import active")
	}

	badPush := map[string]any{
		"migrationId":          "mig-alice",
		"slug":                 "alice",
		"mode":                 "pre",
		"rpcPhase":             "push-rsync-state",
		"transferUser":         "migration",
		"transferKey":          "wrong-key-rejected",
		"targetHost":           prepared["alice"]["host"],
		"targetPort":           prepared["alice"]["port"],
		"targetCertificatePem": prepared["alice"]["certificatePem"],
	}
	call(from, "push-rsync-state", badPush, 500)

	var wg sync.WaitGroup
	errs := make(chan error, len(slugs))
	for _, slug := range slugs {
		wg.Add(1)
		go func(slug string) {
			defer wg.Done()
			res := prepared[slug]
			pushBody := map[string]any{
				"migrationId":          "mig-" + slug,
				"slug":                 slug,
				"mode":                 "pre",
				"rpcPhase":             "push-rsync-state",
				"transferUser":         "migration",
				"transferKey":          keys[slug],
				"targetHost":           res["host"],
				"targetPort":           res["port"],
				"targetCertificatePem": res["certificatePem"],
			}
			rawPush, pathPush, sigPush := signedTransferRequest(t, key, from.GatewayID, "push-rsync-state", pushBody)
			reqPush := httptest.NewRequest("POST", pathPush, strings.NewReader(rawPush))
			reqPush.Header.Set(SignatureHeader, sigPush)
			recPush := httptest.NewRecorder()
			from.HandlePushRsyncState(recPush, reqPush, from.GatewayID)
			if recPush.Code != 200 {
				errs <- fmt.Errorf("%s push status=%d body=%s", slug, recPush.Code, recPush.Body.String())
				return
			}
			finBody := map[string]any{
				"migrationId":       "mig-" + slug,
				"slug":              slug,
				"mode":              "pre",
				"rpcPhase":          "finish-rsync-import",
				"transferAttemptId": "att-1",
			}
			rawFin, pathFin, sigFin := signedTransferRequest(t, key, to.GatewayID, "finish-rsync-import", finBody)
			reqFin := httptest.NewRequest("POST", pathFin, strings.NewReader(rawFin))
			reqFin.Header.Set(SignatureHeader, sigFin)
			recFin := httptest.NewRecorder()
			to.HandleFinishRsyncImport(recFin, reqFin, to.GatewayID)
			if recFin.Code != 200 {
				errs <- fmt.Errorf("%s finish status=%d body=%s", slug, recFin.Code, recFin.Body.String())
				return
			}
		}(slug)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if to.hasAnyReceiving() {
		t.Fatal("receiving sessions remained after all concurrent finishes")
	}
	for _, slug := range slugs {
		raw, err := os.ReadFile(filepath.Join(dst, "customers", slug, "note.txt"))
		if err != nil || string(raw) != "payload-"+slug {
			t.Fatalf("slug %s received %q err=%v", slug, string(raw), err)
		}
	}

	next := call(to, "prepare-rsync-import", map[string]any{
		"migrationId":       "mig-erin",
		"slug":              "erin",
		"mode":              "pre",
		"rpcPhase":          "prepare-rsync-import",
		"transferUser":      "migration",
		"transferKey":       "unique-key-erin",
		"sourcePodIp":       "127.0.0.1",
		"transferAttemptId": "att-1",
		"transferAttempt":   1,
	}, 200)
	if next["certificatePem"].(string) == firstCert {
		t.Fatal("mux reused TLS certificate after draining to zero sessions")
	}
}

func TestConfigPreflightSerializesBehindCutoverConfigLock(t *testing.T) {
	dir := t.TempDir()
	pod := "pod-shared-dst"
	sha := strings.Repeat("b", 40)
	rev := strings.Repeat("f", 40)
	cfgPath := filepath.Join(dir, "openclaw.json")
	if err := os.WriteFile(cfgPath, []byte(`{"agents":{"entries":{"octogee-unmatched-route":{}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	m := &MigrationHTTPState{
		GatewayID:   "shared-dst",
		OpenClawDir: dir,
		Lifecycle:   &LifecycleService{},
		Runtime:     NewRuntimeTracker(),
		LookupEnv: func(k string) string {
			if k == "POD_UID" {
				return pod
			}
			return ""
		},
	}

	if err := m.lockConfig(t.Context()); err != nil {
		t.Fatal(err)
	}

	p, err := m.configPreflight(&SignedMigrationEnvelope{
		Slug:        "bob",
		MigrationID: "mig-bob",
		Parsed: map[string]any{
			"gatewayId":                  "shared-dst",
			"uid":                        "u-bob",
			"expectedSystemConfigCommit": rev,
			"targetOpenClawSourceSha":    sha,
			"plannedShared": map[string]any{
				"targetPodUid":  pod,
				"targetRelease": map[string]any{"openclawSourceSha": sha},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.installed = func(string) (string, error) { return sha, nil }
	p.authority = func(context.Context, string, map[string]any) (fleetbroker.ConfigPreflightAuthority, error) {
		return fleetbroker.ConfigPreflightAuthority{
			ConfigRevision: rev,
			AgentIDs:       []string{"octogee-bob-coach"},
			Desired:        map[string]any{},
		}, nil
	}
	p.validate = func(context.Context, string, map[string]any, map[string]any, []string, bool, func(string) string) ([]sysconfig.ConfigProjectionOmission, error) {
		return []sysconfig.ConfigProjectionOmission{}, nil
	}

	done := make(chan error, 1)
	go func() {
		_, err := p.run(t.Context())
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("preflight completed while config lock was held: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	if err := os.WriteFile(cfgPath, []byte(`{"agents":{"entries":{"octogee-unmatched-route":{},"octogee-alice-coach":{}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	m.unlockConfig()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("preflight failed after cutover lock released: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("preflight timed out waiting for config lock")
	}
}

func TestSharedUntouchedTargetPerSlugProvisioning(t *testing.T) {
	m := &MigrationHTTPState{
		OpenClawDir:      t.TempDir(),
		Lifecycle:        &LifecycleService{},
		Runtime:          NewRuntimeTracker(),
		ReadImportPermit: func(context.Context, string) (string, error) { return "permitted", nil },
	}
	m.Runtime.BeginSlugProvisioning("alice")
	if m.Runtime.ActiveProvisioning() != 1 {
		t.Fatalf("ActiveProvisioning = %d, want 1", m.Runtime.ActiveProvisioning())
	}
	if m.untouchedTarget(t.Context(), "alice") {
		t.Fatal("alice allowed while alice is provisioning")
	}
	if !m.untouchedTarget(t.Context(), "bob") {
		t.Fatal("bob blocked by alice slug provisioning")
	}
	m.Runtime.BeginProvisioning()
	if m.untouchedTarget(t.Context(), "bob") {
		t.Fatal("bob allowed while global provisioning active")
	}
	m.Runtime.FinishProvisioning()
	if !m.untouchedTarget(t.Context(), "bob") {
		t.Fatal("bob still blocked after global provisioning ended")
	}
	m.Runtime.FinishSlugProvisioning("alice")
	if !m.untouchedTarget(t.Context(), "alice") || m.Runtime.ActiveProvisioning() != 0 {
		t.Fatal("alice still blocked after slug provisioning ended")
	}
}
