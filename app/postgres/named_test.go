package postgres

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/app/v2"
	pgxbackend "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
	"github.com/bds421/rho-kit/runtime/v2/lifecycle"
)

// lazyConfig points at a closed loopback port: the pool opens without a
// server and fails each acquire with a dial error until it is closed.
func lazyConfig() pgxbackend.Config {
	return pgxbackend.Config{
		DSN:                            "postgres://u:p@127.0.0.1:1/db?sslmode=disable",
		AllowPlaintextLoopbackForTests: true,
	}
}

func TestNamed_NameKeyCheckAndInstance(t *testing.T) {
	reg := prometheus.NewRegistry()
	primary := Module(lazyConfig(), WithRegisterer(reg)).(*pgxModule)
	relay := Named("relay", lazyConfig(), WithRegisterer(reg)).(*pgxModule)
	assert.Equal(t, "postgres-relay", relay.Name())

	mc := app.ModuleContext{Logger: slog.Default(), Runner: lifecycle.NewRunner(slog.Default())}
	require.NoError(t, primary.Init(t.Context(), mc))
	t.Cleanup(func() { _ = primary.Stop(context.Background()) })
	require.NoError(t, relay.Init(t.Context(), mc))
	t.Cleanup(func() { _ = relay.Stop(context.Background()) })

	infra := app.TestInfrastructure()
	primary.Populate(&infra)
	relay.Populate(&infra)
	require.NotNil(t, NamedPool(infra, "relay"))
	assert.NotSame(t, Pool(infra), NamedPool(infra, "relay"), "the named pool is a pool of its own")
	assert.Nil(t, NamedPool(infra, "other"))
	assert.Equal(t, "postgres-relay", relay.HealthChecks()[0].Name)
	assert.Equal(t, "postgres", primary.HealthChecks()[0].Name)

	families, err := reg.Gather()
	require.NoError(t, err)
	instances := make(map[string]bool)
	for _, mf := range families {
		if mf.GetName() != "pgx_pool_max_conns" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "pgx_instance" {
					instances[l.GetValue()] = true
				}
			}
		}
	}
	assert.Equal(t, map[string]bool{"primary": true, "relay": true}, instances, "one metrics instance per pool")
}

func TestNamed_Panics(t *testing.T) {
	for _, name := range []string{"", "Relay", "1relay", "re lay", "re/lay"} {
		assert.Panics(t, func() { _ = Named(name, lazyConfig()) }, name)
	}
	assert.Panics(t, func() { _ = Named("relay", pgxbackend.Config{}) })
	assert.Panics(t, func() { _ = Named("relay", lazyConfig(), nil) })
	assert.Panics(t, func() { _ = Named("relay", lazyConfig(), WithMigrations(fstest.MapFS{})) })
	assert.Panics(t, func() { _ = Named("relay", lazyConfig(), WithMigrationsAllowAhead()) })
	assert.Panics(t, func() { _ = Named("relay", lazyConfig(), WithInstance("primary")) }, "the main pool's metrics instance")
	assert.Panics(t, func() { _ = Named("primary", lazyConfig()) }, "the main pool's metrics instance by name")
	assert.Panics(t, func() { _ = Module(lazyConfig(), AlternateOf()) })
}

// runTimeout bounds each wait on the service in a test; it only fails a
// test that would otherwise hang.
const runTimeout = 10 * time.Second

// freePort returns a loopback port nothing listens on.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

// closedPool reports whether the pool refuses acquires for being closed;
// an open pool fails them with the dial error instead.
func closedPool(pool *pgxbackend.Pool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := pool.Pool().Acquire(ctx)
	if err == nil {
		conn.Release()
		return false
	}
	return strings.Contains(err.Error(), "closed pool")
}

// TestNamed_ClosesAfterBackgroundTasks: a background task that still uses
// the named pool while the service shuts down finds it open; the pool is
// closed once the service has stopped.
func TestNamed_ClosesAfterBackgroundTasks(t *testing.T) {
	var published atomic.Pointer[pgxbackend.Pool]
	openInTask := make(chan bool, 1)
	started := make(chan struct{})
	b := app.New("relay-test", "v0.0.1", app.BaseConfig{
		Internal: app.InternalConfig{Host: "127.0.0.1", Port: freePort(t)},
	}).
		WithoutPublicServer().
		With(Named("relay", lazyConfig(), WithRegisterer(prometheus.NewRegistry()))).
		Worker(func(infra app.Infrastructure) {
			pool := NamedPool(infra, "relay")
			published.Store(pool)
			infra.Background("relay", func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				openInTask <- !closedPool(pool)
				return nil
			})
		})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- b.RunContext(ctx) }()
	select {
	case <-started:
	case <-time.After(runTimeout):
		t.Fatal("the background task did not start")
	}
	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(runTimeout):
		t.Fatal("RunContext did not return after cancellation")
	}
	assert.True(t, <-openInTask, "the pool is open while the background task ends")
	assert.True(t, closedPool(published.Load()), "the pool closes after the service stopped")
}

// TestAlternateOf_NeedsTheMainModuleFirst: an alternate pool refuses to
// start without an initialised main pool to compare against.
func TestAlternateOf_NeedsTheMainModuleFirst(t *testing.T) {
	relay := Named("relay", lazyConfig(), AlternateOf(), WithRegisterer(prometheus.NewRegistry()))
	mc, err := app.TestModuleContext(relay)
	require.NoError(t, err)
	require.ErrorContains(t, relay.Init(t.Context(), mc), "main postgres Module registered before it")

	main := Module(lazyConfig(), WithRegisterer(prometheus.NewRegistry()))
	mc, err = app.TestModuleContext(main, relay)
	require.NoError(t, err)
	require.ErrorContains(t, relay.Init(t.Context(), mc), "main postgres Module registered before it", "registered but not initialised")
}
