package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"strings"
)

const (
	gatewayIDMaxLength     = 32
	accountIDMaxLength     = 128
	gatewayIDAlphabet      = "abcdefghijklmnopqrstuvwxyz0123456789-"
	accountIDAlphabet      = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"
	controlUICommand       = "control-ui"
	controlUICommandPath   = "/internal/mattermost/commands/control-ui"
	signingKeyErrorMessage = "AGENT_CONTROL_ROUTER_KEY must be an Ed25519 private key"
)

func isGatewayIDEndpoint(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func isValidGatewayID(id string) bool {
	if len(id) == 0 || len(id) > gatewayIDMaxLength {
		return false
	}
	if !isGatewayIDEndpoint(id[0]) || !isGatewayIDEndpoint(id[len(id)-1]) {
		return false
	}
	for i := 1; i < len(id)-1; i++ {
		if !isGatewayIDEndpoint(id[i]) && id[i] != '-' {
			return false
		}
	}
	return true
}

func sanitizeGatewayID(id string) (string, bool) {
	if !isValidGatewayID(id) {
		return "", false
	}
	buf := make([]byte, len(id))
	for i := 0; i < len(id); i++ {
		idx := strings.IndexByte(gatewayIDAlphabet, id[i])
		if idx < 0 {
			return "", false
		}
		buf[i] = gatewayIDAlphabet[idx]
	}
	return string(buf), true
}

func isValidAccountID(id string) bool {
	if len(id) == 0 || len(id) > accountIDMaxLength {
		return false
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		isLower := b >= 'a' && b <= 'z'
		isUpper := b >= 'A' && b <= 'Z'
		isDigit := b >= '0' && b <= '9'
		if !isLower && !isUpper && !isDigit && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func sanitizeAccountID(id string) (string, bool) {
	if !isValidAccountID(id) {
		return "", false
	}
	buf := make([]byte, len(id))
	for i := 0; i < len(id); i++ {
		idx := strings.IndexByte(accountIDAlphabet, id[i])
		if idx < 0 {
			return "", false
		}
		buf[i] = accountIDAlphabet[idx]
	}
	return string(buf), true
}

func parseSigningKey(pemKey string) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemKey))
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New(signingKeyErrorMessage)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New(signingKeyErrorMessage)
	}
	edKey, ok := parsed.(ed25519.PrivateKey)
	if !ok || len(edKey) != ed25519.PrivateKeySize {
		return nil, errors.New(signingKeyErrorMessage)
	}
	return edKey, nil
}

func bodySHA256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func agentControlProofPayload(body []byte, gatewayID, timestamp string) []byte {
	return []byte("v1\n" + gatewayID + "\n" + timestamp + "\n" + bodySHA256Hex(body))
}

func mattermostCommandProofPayload(body []byte, command, timestamp string) []byte {
	return []byte("v1-mattermost-command\n" + command + "\n" + timestamp + "\n" + bodySHA256Hex(body))
}

func signAgentControlRouterRequest(body []byte, gatewayID, timestamp string, key ed25519.PrivateKey) string {
	return hex.EncodeToString(ed25519.Sign(key, agentControlProofPayload(body, gatewayID, timestamp)))
}

func signMattermostCommandRequest(body []byte, command, timestamp string, key ed25519.PrivateKey) string {
	return hex.EncodeToString(ed25519.Sign(key, mattermostCommandProofPayload(body, command, timestamp)))
}
