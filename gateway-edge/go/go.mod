module github.com/octogee-ai/octogee-cloud/gateway-edge/go

go 1.27.5

require (
	github.com/octogee-ai/octogee-cloud/core/go v0.0.0
	github.com/octogee-ai/octogee-cloud/gateway-supervisor/go v0.0.0
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.13.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace github.com/octogee-ai/octogee-cloud/core/go => ../../core/go

replace github.com/octogee-ai/octogee-cloud/gateway-supervisor/go => ../../gateway-supervisor/go
