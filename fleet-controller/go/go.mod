module github.com/octogee-ai/octogee-cloud/fleet-controller/go

go 1.27.5

require (
	github.com/aws/aws-sdk-go-v2 v1.49.1
	github.com/aws/aws-sdk-go-v2/credentials v1.21.11
	github.com/aws/aws-sdk-go-v2/service/s3 v1.118.1
	github.com/jackc/pgx/v5 v5.13.0
	github.com/octogee-ai/octogee-cloud/core/go v0.0.0
	golang.org/x/oauth2 v0.38.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	cloud.google.com/go/compute/metadata v0.3.0 // indirect
	github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream v1.7.30 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.16 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.16 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.16 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.28 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/checksum v1.11.17 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.16 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/s3shared v1.20.16 // indirect
	github.com/aws/smithy-go v1.29.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/kr/text v0.2.0 // indirect
	github.com/rogpeppe/go-internal v1.16.0 // indirect
	golang.org/x/crypto v0.61.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace github.com/octogee-ai/octogee-cloud/core/go => ../../core/go
