// Package github.com/bds421/rho-kit/auth/saml/v2 — SAML 2.0 service
// provider for applications that keep their own sessions. Separate module
// so services without SAML don't pull the XML signature surface.
//
// Built on github.com/russellhaering/gosaml2 + goxmldsig + beevik/etree:
// the signature checks come from the audited libraries; the kit adds the
// request store, browser binding, replay cache and the stricter checks.
module github.com/bds421/rho-kit/auth/saml/v2

go 1.27.4

require (
	github.com/bds421/rho-kit/data/v2 v2.64.0
	github.com/beevik/etree v1.8.1
	github.com/russellhaering/gosaml2 v0.12.0
	github.com/russellhaering/goxmldsig v1.6.1
	github.com/stretchr/testify v1.12.1
)

require (
	github.com/bds421/rho-kit/core/v2 v2.64.0 // indirect
	github.com/bds421/rho-kit/observability/v2 v2.64.0 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dgraph-io/ristretto/v2 v2.4.2 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/jonboulle/clockwork v0.5.0 // indirect
	github.com/mattermost/xml-roundtrip-validator v0.1.0 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/prometheus/client_golang v1.25.0 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)
