package hosts

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"

	"golang.org/x/crypto/ssh"
)

const (
	WorkspaceRepo    = "workspace"
	SystemConfigRepo = "system_config"
	ProjectAgentRepo = "project_coaches"
	GatewayKeyTitle  = "octogee-gateway"
)

func WorkspaceGiteaOrg(slug string) string {
	return slug
}

func WorkspaceRepoName() string {
	return WorkspaceRepo
}

func SystemConfigRepoName() string {
	return SystemConfigRepo
}

func ProjectRepoName(projectSlug string) string {
	return projectSlug
}

func GiteaUsername(slug string) string {
	return "ws-" + slug
}

func GiteaGatewayUsername(slug string) string {
	return "gw-" + slug
}

func GatewayKeyOwnerID(gatewayID, podName string) string {
	return gatewayID + "/" + podName
}

func BuildGatewayKeyTitle(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return GatewayKeyTitle + "-" + hex.EncodeToString(sum[:])[:16]
}

func IsManagedGatewayKeyTitle(title string) bool {
	return title == GatewayKeyTitle || strings.HasPrefix(title, GatewayKeyTitle+"-")
}

func PublicKeyIdentity(publicKey string) (string, error) {
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(publicKey)))
	if err != nil {
		return "", fmt.Errorf("parse SSH authorized key: %w", err)
	}
	return pub.Type() + " " + base64.StdEncoding.EncodeToString(pub.Marshal()), nil
}

func PublicKeyFingerprint(publicKey string) (string, error) {
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(publicKey)))
	if err != nil {
		return "", fmt.Errorf("parse SSH authorized key: %w", err)
	}
	return ssh.FingerprintSHA256(pub), nil
}
