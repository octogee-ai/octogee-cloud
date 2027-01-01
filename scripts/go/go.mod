module github.com/octogee-ai/octogee-cloud/scripts/go

go 1.27.5

tool github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest/relay

require (
	github.com/BurntSushi/toml v1.6.0
	github.com/coder/websocket v1.8.15
	github.com/octogee-ai/octogee-cloud/gateway-supervisor/go v0.0.0
	gopkg.in/yaml.v3 v3.0.1
)

replace github.com/octogee-ai/octogee-cloud/gateway-supervisor/go => ../../gateway-supervisor/go
