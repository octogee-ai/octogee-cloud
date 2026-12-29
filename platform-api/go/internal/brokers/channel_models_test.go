package brokers

import (
	"strings"
	"testing"
)

func TestOnlyACompleteModelOperationBecomesAChatCommand(t *testing.T) {
	const agent = "octogee-alice-coach"
	for _, tc := range []struct {
		body record
		want string
	}{
		{record{"operation": "getSessionModel", "agentId": agent}, "/status"},
		{record{"operation": "listModels", "agentId": agent}, "/models"},
		{record{"operation": "listModelsByProvider", "agentId": agent, "provider": "claude-cli"}, "/models claude-cli"},
		{record{"operation": "setSessionModel", "agentId": agent, "modelRef": "platform-openrouter/z-ai/glm-5.2"}, "/model platform-openrouter/z-ai/glm-5.2"},
		{record{"operation": "resetSessionModel", "agentId": agent}, "/model default"},
		{nil, ""},
		{record{"operation": "listModels"}, ""},
		{record{"operation": "listModels", "agentId": "alice\n/stop"}, ""},
		{record{"operation": "listModels", "agentId": agent, "extra": true}, ""},
		{record{"operation": "getSessionModel", "agentId": agent, "provider": "openai"}, ""},
		{record{"operation": "listModelsByProvider", "agentId": agent, "provider": "openai; /stop"}, ""},
		{record{"operation": "listModelsByProvider", "agentId": agent, "provider": "openai\n"}, ""},
		{record{"operation": "setSessionModel", "agentId": agent, "modelRef": "openai/gpt-5\n/stop"}, ""},
		{record{"operation": "setSessionModel", "agentId": agent, "modelRef": "openai/gpt-5?x"}, ""},
		{record{"operation": "setSessionModel", "agentId": agent, "modelRef": "openai/gpt-5/extra/segment"}, ""},
		{record{"operation": "setSessionModel", "agentId": agent, "modelRef": "openai/" + strings.Repeat("x", 122)}, ""},
	} {
		if got := modelCommand(tc.body); got != tc.want {
			t.Errorf("%v became %q, want %q", tc.body, got, tc.want)
		}
	}
}
