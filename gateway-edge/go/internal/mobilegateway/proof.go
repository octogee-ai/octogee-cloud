package mobilegateway

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

var (
	deviceIDRe        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	publicKeyRe       = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	signatureRe       = regexp.MustCompile(`^[A-Za-z0-9_-]{86}$`)
	iosPlatformRe     = regexp.MustCompile(`(?i)^(?:ios|ipados)(?:\s|$)`)
	iosFamilyRe       = regexp.MustCompile(`(?i)^(?:iphone|ipad|ios)$`)
	androidPlatformRe = regexp.MustCompile(`(?i)^android(?:\s|$)`)
	androidFamilyRe   = regexp.MustCompile(`(?i)^android$`)
)

const signatureSkew = 120 * time.Second

type ConnectProof struct {
	DeviceID       string
	PublicKey      string
	Role           string
	Scopes         []string
	BootstrapToken string
	Token          string
}

func record(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok && m != nil
}

func text(v any, max int) bool {
	s, ok := v.(string)
	return ok && s != "" && len(utf16.Encode([]rune(s))) <= max && !strings.ContainsAny(s, "\r\n|")
}

func scopesOf(v any) ([]string, bool) {
	list, ok := v.([]any)
	if !ok || len(list) > 32 {
		return nil, false
	}
	seen := map[string]bool{}
	scopes := make([]string, 0, len(list))
	for _, s := range list {
		if !text(s, 80) || seen[s.(string)] {
			return nil, false
		}
		seen[s.(string)] = true
		scopes = append(scopes, s.(string))
	}
	return scopes, true
}

func validClient(c map[string]any, role string, scopes []string) bool {
	for _, k := range []string{"id", "mode", "platform", "deviceFamily"} {
		if !text(c[k], 256) {
			return false
		}
	}
	id, mode, platform, family := c["id"].(string), c["mode"].(string), c["platform"].(string), c["deviceFamily"].(string)
	phone := (id == "openclaw-ios" && iosPlatformRe.MatchString(platform) && iosFamilyRe.MatchString(family)) ||
		(id == "openclaw-android" && androidPlatformRe.MatchString(platform) && androidFamilyRe.MatchString(family))
	if !phone && !(role == "operator" && id == "openclaw-control-ui") {
		return false
	}
	if role == "node" {
		return mode == "node" && len(scopes) == 0
	}
	return role == "operator" && mode == "ui"
}

func VerifyConnect(frame map[string]any, nonce string, now time.Time) (*ConnectProof, error) {
	invalid := errors.New("invalid-mobile-connect")
	p, pok := record(frame["params"])
	if !pok {
		return nil, invalid
	}
	c, cok := record(p["client"])
	d, dok := record(p["device"])
	if !cok || !dok {
		return nil, invalid
	}
	minP, minOK := integer(p["minProtocol"])
	maxP, maxOK := integer(p["maxProtocol"])
	scopes, scopesOK := scopesOf(p["scopes"])
	if frame["type"] != "req" || frame["method"] != "connect" || !text(frame["id"], 256) || nonce == "" ||
		!minOK || !maxOK || minP > openclawrpc.OpenClawProtocolVersion || maxP < openclawrpc.OpenClawProtocolVersion || !scopesOK {
		return nil, invalid
	}
	role, _ := p["role"].(string)
	signedAt, signedOK := integer(d["signedAt"])
	id, _ := d["id"].(string)
	publicKey, _ := d["publicKey"].(string)
	signature, _ := d["signature"].(string)
	if !validClient(c, role, scopes) || !deviceIDRe.MatchString(id) || !publicKeyRe.MatchString(publicKey) || !signatureRe.MatchString(signature) ||
		d["nonce"] != nonce || !signedOK || math.Abs(float64(now.UnixMilli()-signedAt)) > float64(signatureSkew.Milliseconds()) {
		return nil, errors.New("invalid-mobile-client")
	}
	proof := &ConnectProof{DeviceID: id, PublicKey: publicKey, Role: role, Scopes: scopes}
	signatureToken := ""
	if a, ok := record(p["auth"]); ok {
		for _, k := range []string{"token", "deviceToken", "bootstrapToken"} {
			if v, present := a[k]; present && !text(v, 4096) {
				return nil, errors.New("invalid-mobile-credential")
			}
		}
		for _, k := range []string{"token", "deviceToken", "bootstrapToken"} {
			if v, ok := a[k].(string); ok && signatureToken == "" {
				signatureToken = v
			}
		}
		proof.BootstrapToken, _ = a["bootstrapToken"].(string)
		if proof.Token, _ = a["deviceToken"].(string); proof.Token == "" {
			proof.Token, _ = a["token"].(string)
		}
	}
	key, err := base64.RawURLEncoding.Strict().DecodeString(publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize || Digest(string(key)) != id {
		return nil, errors.New("invalid-mobile-key")
	}
	sig, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return nil, errors.New("invalid-mobile-signature")
	}
	current := openclawrpc.BuildDeviceAuthPayloadV3(openclawrpc.DeviceAuthPayloadV3Params{
		DeviceID: id, ClientID: c["id"].(string), ClientMode: c["mode"].(string), Role: role, Scopes: scopes,
		SignedAtMs: signedAt, Token: signatureToken, Nonce: nonce, Platform: c["platform"].(string), DeviceFamily: c["deviceFamily"].(string),
	})
	compatibility := strings.Join([]string{"v2", id, c["id"].(string), c["mode"].(string), role, strings.Join(scopes, ","), strconv.FormatInt(signedAt, 10), signatureToken, nonce}, "|")
	if !ed25519.Verify(key, []byte(current), sig) && !ed25519.Verify(key, []byte(compatibility), sig) {
		return nil, errors.New("invalid-mobile-signature")
	}
	return proof, nil
}
