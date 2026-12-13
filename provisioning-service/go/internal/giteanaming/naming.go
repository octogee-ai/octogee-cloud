package giteanaming

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const (
	WorkspaceRepo           = "workspace"
	SystemConfigRepo        = "system_config"
	ProjectAgentRepo        = "project_coaches"
	GatewayKeyTitleConstant = "octogee-gateway"
)

func WorkspaceGiteaOrg(slug string) string {
	return slug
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

func GatewayKeyTitle(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return GatewayKeyTitleConstant + "-" + hex.EncodeToString(sum[:])[:16]
}

func IsManagedGatewayKeyTitle(title string) bool {
	return title == GatewayKeyTitleConstant || strings.HasPrefix(title, GatewayKeyTitleConstant+"-")
}

func PublicKeyIdentity(publicKey string) string {
	fields := strings.Fields(strings.TrimSpace(publicKey))
	if len(fields) >= 2 {
		return fields[0] + " " + fields[1]
	}
	if len(fields) == 1 {
		return fields[0]
	}
	return ""
}
