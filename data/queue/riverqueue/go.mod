// Package riverqueue is the v2 default for durable Postgres-backed
// jobs. It wraps github.com/riverqueue/river — a Go-native job queue
// that uses your existing Postgres for storage, no extra
// infrastructure.
//
// When to use this vs. the Redis queue: River for durability ("must
// not lose this job"), Redis for lightweight in-flight coordination
// ("dedupe a webhook for 30 seconds"). v2 demoted Redis queue from
// the durable-job default; new services should choose River unless
// they have a specific lightweight reason to pick the alternative.
//
// Heavy: pulls riverqueue/river + pgx + driver. Stays in its own
// module so consumers that don't need durable jobs don't pull the
// SDK transitively.
module github.com/bds421/rho-kit/data/queue/riverqueue/v2

go 1.27.5

require (
	github.com/bds421/rho-kit/core/v2 v2.94.0
	github.com/bds421/rho-kit/data/v2 v2.94.0
	github.com/bds421/rho-kit/observability/v2 v2.94.0
	github.com/jackc/pgx/v5 v5.13.0
	github.com/prometheus/client_golang v1.25.0
	github.com/riverqueue/river v0.51.2
	github.com/riverqueue/river/riverdriver v0.51.2
	github.com/riverqueue/river/riverdriver/riverdatabasesql v0.51.2
	github.com/riverqueue/river/riverdriver/riverpgxv5 v0.51.2
	github.com/riverqueue/river/rivertype v0.51.2
	github.com/stretchr/testify v1.12.1
)

require (
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.4 // indirect
	github.com/kylelemons/godebug v1.1.0 // indirect
	github.com/lib/pq v1.12.3 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	github.com/riverqueue/river/rivershared v0.51.2 // indirect
	github.com/tidwall/gjson v1.20.5 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.3.0 // indirect
	github.com/tidwall/sjson v1.2.11 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)
