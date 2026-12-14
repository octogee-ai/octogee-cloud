package kube

import "testing"

func TestGatewayChartReferences(t *testing.T) {
	if DefaultGatewayAuthSecretName("g") != "gateway-auth-token-g" || DefaultGatewayAuthTokenKey() != "token" {
		t.Fatal("chart cannot resolve gateway token")
	}
}
