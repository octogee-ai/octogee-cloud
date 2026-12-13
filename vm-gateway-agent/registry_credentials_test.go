package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const (
	testPrivateHost = "registry.example:5000"
	testPullSecret  = "projects/fixture/secrets/registry-pull/versions/3"
)

func decodeDockerAuthHeader(t *testing.T, hdr *string) map[string]string {
	t.Helper()
	if hdr == nil {
		return nil
	}
	raw, err := base64.URLEncoding.DecodeString(*hdr)
	if err != nil {
		t.Fatalf("decode base64url: %v", err)
	}
	var out map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

func TestParseRegistryCredentials(t *testing.T) {
	creds, err := ParseRegistryCredentials("# operator registries\n\n" + testPrivateHost + " secret-ref " + testPullSecret + "\nghcr.io anonymous\nus-central1-docker.pkg.dev google-identity\n")
	if err != nil {
		t.Fatal(err)
	}
	if p := RegistryProviderFor(creds, testPrivateHost); p.Provider != "secret-ref" || p.Secret != testPullSecret {
		t.Fatalf("got %+v", p)
	}
	if p := RegistryProviderFor(creds, "ghcr.io"); p.Provider != "anonymous" {
		t.Fatalf("got %+v", p)
	}
	if p := RegistryProviderFor(creds, "us-central1-docker.pkg.dev"); p.Provider != "google-identity" {
		t.Fatalf("got %+v", p)
	}

	empty, _ := ParseRegistryCredentials("")
	for _, host := range []string{"us-central1-docker.pkg.dev", "gcr.io", "eu.gcr.io"} {
		if p := RegistryProviderFor(empty, host); p.Provider != "google-identity" {
			t.Fatalf("host %s got %+v", host, p)
		}
	}
	for _, host := range []string{"ghcr.io", "docker.io", "evilgcr.io", "docker.pkg.dev.example"} {
		if p := RegistryProviderFor(empty, host); p.Provider != "anonymous" {
			t.Fatalf("host %s got %+v", host, p)
		}
	}

	bad := []struct{ cfg, msg string }{
		{testPrivateHost + " vault " + testPullSecret, "unknown provider 'vault' for " + testPrivateHost},
		{testPrivateHost + " secret-ref registry-pull", "malformed secret-ref for " + testPrivateHost},
		{testPrivateHost + " secret-ref", "malformed secret-ref for " + testPrivateHost},
		{testPrivateHost + " google-identity", "google-identity applies only to Google registries, not " + testPrivateHost},
		{testPrivateHost + " anonymous " + testPullSecret, "malformed entry for " + testPrivateHost},
		{testPrivateHost + " secret-ref " + testPullSecret + " extra", "malformed entry for " + testPrivateHost},
		{testPrivateHost + " anonymous\n" + testPrivateHost + " secret-ref " + testPullSecret, testPrivateHost + " is named twice"},
		{"https://" + testPrivateHost + " anonymous", "malformed registry host https://registry.example:5000"},
	}
	for _, tc := range bad {
		if _, err := ParseRegistryCredentials(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Fatalf("cfg %q expected %q, got %v", tc.cfg, tc.msg, err)
		}
	}
}

func TestCreateRegistryAuth(t *testing.T) {
	privImg := testPrivateHost + "/operator/gateway@sha256:" + strings.Repeat("a", 64)
	googleImg := "us-central1-docker.pkg.dev/octogee/octogee/gateway@sha256:" + strings.Repeat("b", 64)

	makeAuth := func(cfg string, secretFn func() *http.Response) (func(context.Context, string) (*string, error), *int, *[]*http.Request) {
		tokenCalls := 0
		var reqs []*http.Request
		creds, err := ParseRegistryCredentials(cfg)
		if err != nil {
			t.Fatal(err)
		}
		fn := CreateRegistryAuth(RegistryAuthDeps{
			Metadata: &fakeMetadata{accessTokenFn: func(context.Context) (string, error) {
				tokenCalls++
				return "vm-token", nil
			}},
			HTTPClient: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				reqs = append(reqs, req)
				return secretFn(), nil
			}),
			RegistryCredentials: creds,
		})
		return fn, &tokenCalls, &reqs
	}

	secretResp := func(cred string, status int) *http.Response {
		if status == 200 {
			return jsonResponse(200, map[string]any{
				"name": testPullSecret,
				"payload": map[string]any{
					"data": base64.StdEncoding.EncodeToString([]byte(cred)),
				},
			})
		}
		return jsonResponse(status, map[string]any{"error": map[string]any{"code": status}})
	}

	authFn, tokenCalls, reqs := makeAuth(testPrivateHost+" secret-ref "+testPullSecret, func() *http.Response {
		return secretResp("robot$pull:s3cret:with-colon\n", 200)
	})
	hdr, err := authFn(context.Background(), privImg)
	if err != nil {
		t.Fatal(err)
	}
	decoded := decodeDockerAuthHeader(t, hdr)
	if decoded["username"] != "robot$pull" || decoded["password"] != "s3cret:with-colon" || decoded["serveraddress"] != testPrivateHost {
		t.Fatalf("unexpected decoded: %v", decoded)
	}
	if len(*reqs) != 1 || (*reqs)[0].URL.String() != SecretManagerAPI+"/"+testPullSecret+":access" || (*reqs)[0].Header.Get("authorization") != "Bearer vm-token" {
		t.Fatalf("unexpected secret manager call")
	}

	hdrGoogle, err := authFn(context.Background(), googleImg)
	if err != nil {
		t.Fatal(err)
	}
	decodedG := decodeDockerAuthHeader(t, hdrGoogle)
	if decodedG["username"] != "oauth2accesstoken" || decodedG["password"] != "vm-token" || decodedG["serveraddress"] != "us-central1-docker.pkg.dev" {
		t.Fatalf("unexpected google auth: %v", decodedG)
	}
	if len(*reqs) != 1 || *tokenCalls != 1 {
		t.Fatalf("expected 1 secret manager call and 1 token call, got %d, %d", len(*reqs), *tokenCalls)
	}

	anonFn, anonTokens, anonReqs := makeAuth("", func() *http.Response { return secretResp("", 200) })
	if hdr, err := anonFn(context.Background(), "ghcr.io/operator/gateway@sha256:"+strings.Repeat("c", 64)); err != nil || hdr != nil || *anonTokens != 0 || len(*anonReqs) != 0 {
		t.Fatalf("expected nil anonymous pull without token fetch")
	}

	for _, host := range []string{"registry.example", "registry.example:5001", "other.example", "evil." + testPrivateHost} {
		fn, tc, rc := makeAuth(testPrivateHost+" secret-ref "+testPullSecret, func() *http.Response { return secretResp("a:b", 200) })
		if hdr, err := fn(context.Background(), host+"/operator/gateway:latest"); err != nil || hdr != nil || *tc != 0 || len(*rc) != 0 {
			t.Fatalf("neighbor host %s leaked credentials", host)
		}
	}

	for _, img := range []string{"nginx", "org/img:1", "docker.io/org/img", "index.docker.io/org/img", "registry-1.docker.io/org/img"} {
		for _, host := range []string{"docker.io", "index.docker.io", "registry-1.docker.io"} {
			fn, _, _ := makeAuth(host+" secret-ref "+testPullSecret, func() *http.Response { return secretResp("robot$pull:s3cret:with-colon\n", 200) })
			h, err := fn(context.Background(), img)
			if err != nil {
				t.Fatal(err)
			}
			dec := decodeDockerAuthHeader(t, h)
			if dec["serveraddress"] != "docker.io" {
				t.Fatalf("docker hub serveraddress = %q", dec["serveraddress"])
			}
		}
	}

	for _, cred := range []struct{ raw, u, p string }{
		{"robot:pass\r\n", "robot", "pass"},
		{"robot:pass\r", "robot", "pass"},
		{"robot:pass\n\r\n", "robot", "pass"},
		{"ro\tbot:pa\x01ss\x1f", "ro\tbot", "pa\x01ss\x1f"},
		{"robot:line\nbreak\x7f\"\\é", "robot", "line\nbreak\x7f\"\\é"},
	} {
		fn, _, _ := makeAuth(testPrivateHost+" secret-ref "+testPullSecret, func() *http.Response { return secretResp(cred.raw, 200) })
		h, err := fn(context.Background(), privImg)
		if err != nil {
			t.Fatal(err)
		}
		dec := decodeDockerAuthHeader(t, h)
		if dec["username"] != cred.u || dec["password"] != cred.p {
			t.Fatalf("got %q:%q, want %q:%q", dec["username"], dec["password"], cred.u, cred.p)
		}
	}

	fn404, _, _ := makeAuth(testPrivateHost+" secret-ref "+testPullSecret, func() *http.Response { return secretResp("", 404) })
	if _, err := fn404(context.Background(), privImg); err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Fatalf("expected 404 message, got %v", err)
	}

	fn403, _, _ := makeAuth(testPrivateHost+" secret-ref "+testPullSecret, func() *http.Response { return secretResp("", 403) })
	if _, err := fn403(context.Background(), privImg); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("expected 403 message, got %v", err)
	}

	for _, bad := range []string{"token-only", ":hunter2", "robot:"} {
		fnBad, _, _ := makeAuth(testPrivateHost+" secret-ref "+testPullSecret, func() *http.Response { return secretResp(bad, 200) })
		_, err := fnBad(context.Background(), privImg)
		if err == nil || err.Error() != "secret "+testPullSecret+" for "+testPrivateHost+" must hold username:password" {
			t.Fatalf("bad secret %q got %v", bad, err)
		}
	}
}
