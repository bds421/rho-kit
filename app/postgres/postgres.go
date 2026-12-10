package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bds421/rho-kit/app/v2"
	"github.com/bds421/rho-kit/core/v2/redact"
	pgxbackend "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
	"github.com/bds421/rho-kit/infra/v2/sqldb/migrate"
	"github.com/bds421/rho-kit/observability/v2/health"
)

// SQLDBProvider exposes a stdlib [*sql.DB] backed by the module's pgx
// pool. [github.com/bds421/rho-kit/app/leader/v2].PGAdvisoryFromPostgres
// looks this up at Init time; register postgres before leader.
type SQLDBProvider interface {
	SQLDB() *sql.DB
}

// SQLDBReadyProvider is an optional capability on a postgres module that
// reports whether [SQLDBProvider.SQLDB] is safe to call. Peer modules
// registered before postgres use this to surface an actionable ordering
// error instead of a panic from SQLDB.
type SQLDBReadyProvider interface {
	SQLDBReady() bool
}

// ResourceKey is the Infrastructure.Resource key under which the Module
// publishes its initialized [*pgxbackend.Pool]. Use [Pool] to retrieve the
// typed handle.
const ResourceKey = "github.com/bds421/rho-kit/app/postgres"

// Option configures the Postgres [Module] before Builder.Run executes it.
type Option func(*moduleConfig)

type moduleConfig struct {
	cfg        pgxbackend.Config
	migrations []migrationSet
	allowAhead bool
	registerer prometheus.Registerer
	instance   string
	alternate  bool
	// nonCritical keeps the service ready while the database is down.
	nonCritical bool
}

// migrationSet is one goose migration tree tracked in its own version table.
// An empty table means the migrate package default ("goose_db_version").
type migrationSet struct {
	table string
	dir   fs.FS
}

// WithMigrations attaches a goose-managed migration tree tracked in the
// default goose version table ("goose_db_version"). Migrations run inside
// [Module.Init] before the pool is published; a failure aborts startup so the
// service never serves traffic against a stale schema. Calling it again
// replaces the previous tree.
func WithMigrations(dir fs.FS) Option {
	if dir == nil {
		panic("postgres: WithMigrations requires a non-nil fs.FS")
	}
	return func(c *moduleConfig) {
		c.setMigrations(migrationSet{dir: dir})
	}
}

// WithMigrationSet attaches an additional goose-managed migration tree whose
// progress is recorded in its own version table, so independently owned
// modules can keep separate migration histories in one database. Sets run
// inside [Module.Init] in registration order (together with the
// [WithMigrations] tree, in option order); the first failure aborts startup.
//
// table must be an unquoted, optionally schema-qualified PostgreSQL
// identifier (see [migrate.Config.TableName]); it is validated when the
// migrations run. Panics on an empty table, a nil dir, or, at [Module], a
// table registered twice (including "goose_db_version" alongside
// [WithMigrations]).
func WithMigrationSet(table string, dir fs.FS) Option {
	if table == "" {
		panic("postgres: WithMigrationSet requires a non-empty table name")
	}
	if dir == nil {
		panic("postgres: WithMigrationSet requires a non-nil fs.FS")
	}
	return func(c *moduleConfig) {
		c.migrations = append(c.migrations, migrationSet{table: table, dir: dir})
	}
}

// WithMigrationsAllowAhead sets [migrate.Config.AllowAhead] for every
// migration set of the module: a database whose version table records a
// version above the newest file of a set starts instead of aborting
// startup with [migrate.ErrAhead]. Use it for rolling deploys and
// rollbacks under expand/contract, where an older release must start
// against a schema a newer release migrated; a database migrated by a
// chain since squashed into a baseline then goes unnoticed.
func WithMigrationsAllowAhead() Option {
	return func(c *moduleConfig) {
		c.allowAhead = true
	}
}

// setMigrations replaces the default-table set in place, or appends it.
func (c *moduleConfig) setMigrations(set migrationSet) {
	for i := range c.migrations {
		if c.migrations[i].table == "" {
			c.migrations[i] = set
			return
		}
	}
	c.migrations = append(c.migrations, set)
}

// migrateConfig is the migrate configuration [Module.Init] runs set with.
func (c *moduleConfig) migrateConfig(set migrationSet) migrate.Config {
	return migrate.Config{Dir: set.dir, TableName: set.table, AllowAhead: c.allowAhead}
}

// validateMigrationSets panics when two sets share a version table.
func (c *moduleConfig) validateMigrationSets() {
	seen := make(map[string]bool, len(c.migrations))
	for _, set := range c.migrations {
		table := set.table
		if table == "" {
			table = migrate.DefaultTableName
		}
		if seen[table] {
			panic(fmt.Sprintf("postgres: migration table %q registered more than once", table))
		}
		seen[table] = true
	}
}

// WithRegisterer overrides the Prometheus registerer used for pgxpool stat
// collectors. Default is [prometheus.DefaultRegisterer]. Multi-pool services
// can supply distinct registries to keep metric names disjoint.
func WithRegisterer(r prometheus.Registerer) Option {
	return func(c *moduleConfig) {
		c.registerer = r
	}
}

// WithInstance overrides the pool's `instance` label on Prometheus metrics.
// Default is "primary". Use a unique value when a service runs multiple
// independent pools (e.g., one per shard).
func WithInstance(name string) Option {
	if name == "" {
		panic("postgres: WithInstance requires a non-empty name")
	}
	return func(c *moduleConfig) {
		c.instance = name
	}
}

// WithNonCriticalHealth reports the pool's health check as non-critical: a
// failed ping degrades the readiness answer (200) instead of failing it
// (503). By default the check is critical, so a service that lost its
// database leaves the load balancer instead of failing every request; use
// this only for a service that keeps serving without its database.
func WithNonCriticalHealth() Option {
	return func(c *moduleConfig) {
		c.nonCritical = true
	}
}

// AlternateOf declares a [Named] pool an alternate of the main [Module]'s
// pool: the same server, database, roles and session defaults, so
// pgxbackend.WithPool may send the main pool's queries to it. At startup
// the named pool compares its session with the main pool's
// (current_database(), current_user, session_user, search_path,
// default_transaction_read_only, default_transaction_isolation,
// pg_postmaster_start_time() and pg_is_in_recovery()) and refuses to start
// on any difference, naming the fields that differ; register [Module]
// before it. A startup check cannot prevent a later ALTER ROLE, or a SET
// ROLE by application code on a pooled connection. [Module] panics on it.
func AlternateOf() Option {
	return func(c *moduleConfig) {
		c.alternate = true
	}
}

// Module returns an [app.Module] that opens and supervises a pgx-native
// Postgres pool. Pass to [app.Builder.With].
//
// Panics if cfg.DSN is empty. In non-dev, sslmode must be require/verify-ca/
// verify-full (enforced inside [pgxbackend.Connect]).
func Module(cfg pgxbackend.Config, opts ...Option) app.Module {
	if cfg.DSN == "" {
		panic("postgres: Module requires a non-empty DSN")
	}
	mc := moduleConfig{
		cfg:      cfg,
		instance: primaryInstance,
	}
	for _, opt := range opts {
		if opt == nil {
			panic("postgres: Module option must not be nil")
		}
		opt(&mc)
	}
	if mc.alternate {
		panic("postgres: AlternateOf applies to Named, not Module")
	}
	mc.validateMigrationSets()
	return &pgxModule{cfg: mc, name: ModuleName, key: ResourceKey, check: "postgres"}
}

// primaryInstance is the main pool's metrics instance.
const primaryInstance = "primary"

// namePattern is what a named pool's name may look like: it becomes part of
// the module name, the resource key, the health check and the metrics
// instance.
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// Named returns an [app.Module] that opens a second, named pool next to
// [Module], for example one that background work uses so that it keeps
// connections the requests cannot take. The module is "postgres-<name>",
// publishes its pool under [NamedResourceKey] (read it with [NamedPool]),
// reports the health check "postgres-<name>" and labels its metrics with
// instance name unless [WithInstance] says otherwise. Like every module it
// stops after the background tasks, so work that uses the pool finishes
// first.
//
// Build the background work's own stores on the named pool. To run
// services built on the main pool on it as well, declare it [AlternateOf]
// the main pool and give the work a ctx from
// pgxbackend.WithPool(ctx, main, named): the named pool then refuses to
// start unless it reaches the same database as the same role as the main
// pool.
//
// Migrations belong to the main pool's [Module]. Named panics on a
// migration option, on the metrics instance "primary", on a name that is
// not lowercase letters, digits and dashes starting with a letter, and on
// an empty DSN.
func Named(name string, cfg pgxbackend.Config, opts ...Option) app.Module {
	if !namePattern.MatchString(name) {
		panic(fmt.Sprintf("postgres: Named requires a name of lowercase letters, digits and dashes, got %q", name))
	}
	if cfg.DSN == "" {
		panic("postgres: Named requires a non-empty DSN")
	}
	mc := moduleConfig{cfg: cfg, instance: name}
	for _, opt := range opts {
		if opt == nil {
			panic("postgres: Named option must not be nil")
		}
		opt(&mc)
	}
	if len(mc.migrations) > 0 || mc.allowAhead {
		panic("postgres: Named takes no migrations; register them on Module")
	}
	if mc.instance == primaryInstance {
		panic("postgres: Named needs a metrics instance other than the main pool's \"" + primaryInstance + "\"")
	}
	return &pgxModule{cfg: mc, name: ModuleName + "-" + name, key: NamedResourceKey(name), check: "postgres-" + name}
}

// NamedResourceKey is the Infrastructure.Resource key under which [Named]
// publishes the pool called name.
func NamedResourceKey(name string) string {
	return ResourceKey + "/" + name
}

// NamedPool returns the pool [Named] published as name, or nil when no
// such module was registered.
func NamedPool(infra app.Infrastructure, name string) *pgxbackend.Pool {
	return poolAt(infra, NamedResourceKey(name))
}

// pgxModule wires a pgx-native Postgres pool into the Builder.
type pgxModule struct {
	app.BaseModule

	cfg   moduleConfig
	name  string // module name
	key   string // resource key
	check string // health check name
	pool  *pgxbackend.Pool
	sqlDB *sql.DB
	log   *slog.Logger
}

// ModuleName is the registered Module.Name() value.
const ModuleName = "postgres"

func (m *pgxModule) Name() string { return m.name }

// SQLDB returns the stdlib database handle over the module pool. The
// handle is created once during Init and must not be closed by callers —
// it shares the pool's lifetime.
func (m *pgxModule) SQLDB() *sql.DB {
	if m.sqlDB == nil {
		panic("postgres: SQLDB called before Init completed")
	}
	return m.sqlDB
}

// SQLDBReady reports whether [pgxModule.SQLDB] is safe to call.
func (m *pgxModule) SQLDBReady() bool {
	return m != nil && m.sqlDB != nil
}

func (m *pgxModule) Init(ctx context.Context, mc app.ModuleContext) error {
	m.log = mc.Logger
	pool, err := pgxbackend.Connect(ctx, m.cfg.cfg)
	if err != nil {
		return fmt.Errorf("postgres module: %w", err)
	}
	if m.cfg.alternate {
		if err := checkAlternate(ctx, mc, pool); err != nil {
			_ = pool.Close()
			return fmt.Errorf("postgres module %s: %w", m.name, err)
		}
	}
	m.pool = pool
	m.sqlDB = stdlib.OpenDBFromPool(pool.Pool())
	mc.Logger.Info("postgres pool configured", "module", m.name)

	// Wire the pgxpool stat collector to Prometheus. The collector reads
	// pool.Stat() at scrape time, so there is no background goroutine to
	// manage. Failure to register is non-fatal: pool capacity dashboards
	// degrade, but the service itself runs.
	var statsOpts []pgxbackend.MetricsOption
	if m.cfg.registerer != nil {
		statsOpts = append(statsOpts, pgxbackend.WithRegisterer(m.cfg.registerer))
	}
	if _, err := pgxbackend.NewPoolStatsCollector(pool.Pool(), m.cfg.instance, statsOpts...); err != nil {
		mc.Logger.Warn("postgres pool stats collector not registered",
			redact.Error(err),
		)
	}

	if len(m.cfg.migrations) > 0 {
		if err := m.runMigrations(ctx); err != nil {
			if m.sqlDB != nil {
				_ = m.sqlDB.Close()
				m.sqlDB = nil
			}
			_ = pool.Close()
			m.pool = nil
			return err
		}
	}
	return nil
}

// checkAlternate refuses a pool whose sessions differ from the main
// pool's in anything that changes what a query does: pgxbackend.WithPool
// would run the main pool's queries elsewhere, with other rights or other
// defaults. The error names the fields that differ, never their values.
func checkAlternate(ctx context.Context, mc app.ModuleContext, pool *pgxbackend.Pool) error {
	main, _ := mc.LookupModule(ModuleName).(*pgxModule)
	if main == nil || main.pool == nil {
		return errors.New("AlternateOf needs the main postgres Module registered before it")
	}
	want, err := whoAmI(ctx, main.pool)
	if err != nil {
		return fmt.Errorf("main pool: %w", err)
	}
	got, err := whoAmI(ctx, pool)
	if err != nil {
		return err
	}
	var differ []string
	for i, f := range sessionFields {
		if got[i] != want[i] {
			differ = append(differ, f.name)
		}
	}
	if len(differ) > 0 {
		return fmt.Errorf("AlternateOf: the pool differs from the main pool in %s", strings.Join(differ, ", "))
	}
	return nil
}

// sessionFields are what an alternate pool's sessions must share with the
// main pool's: the server, the database, the roles and the defaults that
// change a query's result or rights.
var sessionFields = []struct{ name, expr string }{
	{"current_database", "current_database()"},
	{"current_user", "current_user"},
	{"session_user", "session_user"},
	{"search_path", "current_setting('search_path')"},
	{"default_transaction_read_only", "current_setting('default_transaction_read_only')"},
	{"default_transaction_isolation", "current_setting('default_transaction_isolation')"},
	{"pg_postmaster_start_time", "pg_postmaster_start_time()::text"},
	{"pg_is_in_recovery", "pg_is_in_recovery()::text"},
}

// whoAmIQuery reads sessionFields in one round trip.
var whoAmIQuery = func() string {
	exprs := make([]string, len(sessionFields))
	for i, f := range sessionFields {
		exprs[i] = f.expr
	}
	return "SELECT " + strings.Join(exprs, ", ")
}()

// whoAmI reads sessionFields on one of the pool's connections.
func whoAmI(ctx context.Context, pool *pgxbackend.Pool) ([]string, error) {
	who := make([]string, len(sessionFields))
	dest := make([]any, len(who))
	for i := range who {
		dest[i] = &who[i]
	}
	if err := pool.Pool().QueryRow(ctx, whoAmIQuery).Scan(dest...); err != nil {
		return nil, redact.WrapError("check the pool's session", err)
	}
	return who, nil
}

func (m *pgxModule) runMigrations(ctx context.Context) error {
	for _, set := range m.cfg.migrations {
		applied, err := migrate.Up(ctx, m.sqlDB, m.cfg.migrateConfig(set))
		if err != nil {
			if set.table == "" {
				return fmt.Errorf("postgres module: migrations failed: %w", err)
			}
			return fmt.Errorf("postgres module: migrations for table %q failed: %w", set.table, err)
		}
		if applied > 0 {
			if set.table == "" {
				m.log.Info("database migrations applied", "count", applied)
			} else {
				m.log.Info("database migrations applied", "count", applied, "table", set.table)
			}
		}
	}
	return nil
}

func (m *pgxModule) HealthChecks() []health.DependencyCheck {
	if m.pool == nil {
		return nil
	}
	// Capture the pool in a local so the check closure never re-reads the
	// mutable m.pool field. Stop nils m.pool during shutdown, and a lingering
	// or timed-out check goroutine can outlive Stop; reading m.pool here would
	// race that write. Pool.Close is safe to call while a captured Ping runs.
	pool := m.pool
	return []health.DependencyCheck{
		{
			Name:     m.check,
			Critical: !m.cfg.nonCritical,
			Check: func(ctx context.Context) string {
				if err := pool.Ping(ctx); err != nil {
					return health.StatusUnhealthy
				}
				return health.StatusHealthy
			},
		},
	}
}

func (m *pgxModule) Populate(infra *app.Infrastructure) {
	if m.pool == nil {
		return
	}
	infra.SetResource(m.key, m.pool)
}

func (m *pgxModule) Stop(ctx context.Context) error {
	if m == nil || m.pool == nil {
		return nil
	}
	pool := m.pool
	m.pool = nil
	if m.sqlDB != nil {
		// Close the derived *sql.DB first so its connectionOpener goroutine
		// exits; OpenDBFromPool sets MaxIdleConns(0) but Close is still
		// required to release the stdlib bookkeeping.
		_ = m.sqlDB.Close()
		m.sqlDB = nil
	}
	// pool.Close blocks until acquired connections return. Bound it by
	// the shutdown context so a stuck borrower cannot hang process exit.
	done := make(chan struct{})
	go func() {
		_ = pool.Close()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Pool returns the Postgres pool published by the [Module] under
// [ResourceKey], or nil if no postgres adapter was registered with the
// Builder. Use this inside [app.RouterFunc] to access the pool:
//
//	app.New("svc", "v1", base).
//	    With(postgres.Module(cfg)).
//	    Router(func(infra app.Infrastructure) http.Handler {
//	        pool := postgres.Pool(infra)
//	        // pool is *pgxbackend.Pool
//	    })
func Pool(infra app.Infrastructure) *pgxbackend.Pool {
	return poolAt(infra, ResourceKey)
}

func poolAt(infra app.Infrastructure, key string) *pgxbackend.Pool {
	v, ok := infra.Resource(key)
	if !ok {
		return nil
	}
	pool, _ := v.(*pgxbackend.Pool)
	return pool
}
