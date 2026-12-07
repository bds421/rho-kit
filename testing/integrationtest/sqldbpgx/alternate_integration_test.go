//go:build integration

package sqldbpgx

import (
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/app/postgres/v2"
	"github.com/bds421/rho-kit/app/v2"
	kitpgx "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
)

// startAlternate inits the main postgres Module on mainDSN and a pool named
// relay, declared AlternateOf it, on relayDSN, and returns the relay's Init
// error.
func startAlternate(t *testing.T, mainDSN, relayDSN string) error {
	t.Helper()
	cfg := func(dsn string) kitpgx.Config {
		return kitpgx.Config{DSN: dsn, AllowPlaintextLoopbackForTests: true}
	}
	main := postgres.Module(cfg(mainDSN), postgres.WithRegisterer(prometheus.NewRegistry()))
	relay := postgres.Named("relay", cfg(relayDSN), postgres.AlternateOf(), postgres.WithRegisterer(prometheus.NewRegistry()))
	mc, err := app.TestModuleContext(main, relay)
	require.NoError(t, err)
	require.NoError(t, main.Init(t.Context(), mc))
	t.Cleanup(func() { _ = main.Stop(t.Context()) })
	err = relay.Init(t.Context(), mc)
	if err == nil {
		t.Cleanup(func() { _ = relay.Stop(t.Context()) })
	}
	return err
}

// TestAlternateOf_ChecksDatabaseAndRole: an alternate pool starts on the
// main pool's database and role, and refuses another database or role.
func TestAlternateOf_ChecksDatabaseAndRole(t *testing.T) {
	dsn := startPostgres(t)
	require.NoError(t, startAlternate(t, dsn, dsn), "same database, same role")

	other := startPostgres(t)
	require.ErrorContains(t, startAlternate(t, dsn, other), "another database or role", "another database")

	pool, err := kitpgx.Connect(t.Context(), kitpgx.Config{DSN: dsn, AllowPlaintextLoopbackForTests: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	_, err = pool.Pool().Exec(t.Context(), "CREATE ROLE relay_other LOGIN PASSWORD 'relay-other'")
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Pool().Exec(t.Context(), "DROP OWNED BY relay_other; DROP ROLE relay_other") })
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	_, err = pool.Pool().Exec(t.Context(), "GRANT CONNECT ON DATABASE "+pgx.Identifier{u.Path[1:]}.Sanitize()+" TO relay_other")
	require.NoError(t, err)
	u.User = url.UserPassword("relay_other", "relay-other")
	require.ErrorContains(t, startAlternate(t, dsn, u.String()), "another database or role", "another role")
}
