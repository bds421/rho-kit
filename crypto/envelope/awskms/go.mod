// Package awskms implements [crypto/envelope.KEK] against AWS KMS
// using GenerateDataKey / Encrypt / Decrypt. v2 added cloud KMS
// adapters because the kekstatic adapter (in-process key) doesn't
// satisfy ASVS V6.4.1 in production — keys must live in a managed
// KMS with audit + rotation.
//
// Heavy: pulls aws-sdk-go-v2 + KMS service. Stays in its own module
// so consumers using GCP KMS or Vault Transit don't pull AWS deps.
module github.com/bds421/rho-kit/crypto/envelope/awskms/v2

go 1.27.4

require (
	github.com/aws/aws-sdk-go-v2 v1.49.0
	github.com/aws/aws-sdk-go-v2/service/kms v1.63.3
	github.com/aws/smithy-go v1.28.11
	github.com/bds421/rho-kit/core/v2 v2.87.0
	github.com/bds421/rho-kit/crypto/v2 v2.87.0
	github.com/prometheus/client_golang v1.25.0
)

require (
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.15 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.15 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	github.com/tink-crypto/tink-go/v2 v2.9.0 // indirect
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)
