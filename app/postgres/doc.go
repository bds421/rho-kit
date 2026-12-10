// Package postgres wires a pgx-native Postgres pool into the Builder via the
// v2.0.0 lazy-adapter Module API. Importing this package is the explicit
// declaration that the service needs Postgres; services that only speak HTTP
// can omit it and avoid pulling pgx into their binary.
//
// Usage:
//
//	import (
//	    "github.com/bds421/rho-kit/app/v2"
//	    "github.com/bds421/rho-kit/app/postgres/v2"
//	    pgxbackend "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
//	)
//
//	app.New("svc", "v1", base).
//	    With(postgres.Module(pgxbackend.Config{DSN: cfg.DSN})).
//	    Router(func(infra app.Infrastructure) http.Handler {
//	        pool := postgres.Pool(infra)
//	        // …query the pool…
//	    }).
//	    Run()
//
// Migrations are configured via [WithMigrations]; they run inside the module's
// Init using goose so the schema is up to date before the service serves
// traffic. Failure to apply migrations aborts startup. [WithMigrationSet]
// registers further sets, each tracked in its own goose version table, so
// independently owned modules can share one database.
// [WithMigrationsAllowAhead] lets an older release start against a database
// a newer release migrated.
//
// [Named] opens a second pool, for example for background work, published
// under [NamedResourceKey]. Build the work's own stores on it; with
// [AlternateOf], pgxbackend.WithPool also sends the queries of services
// built on the main pool to it.
//
// The pool's health check is critical: a failed ping answers readiness
// with 503, so a service that lost its database leaves the load balancer.
// [WithNonCriticalHealth] only degrades the answer, for a service that keeps
// serving without its database.
//
// Failure semantics: Module panics if cfg.DSN is empty; the pgx package's
// Connect rejects non-loopback DSNs that disable TLS so misconfigured
// sslmode values fail closed.
package postgres
