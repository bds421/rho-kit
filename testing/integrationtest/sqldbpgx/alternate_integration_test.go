//go:build integration

package sqldbpgx

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/app/postgres/v2"
	"github.com/bds421/rho-kit/app/v2"
	kitpgx "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
)

// startupTimeout bounds one module start, so a stuck connection fails the
// test instead of hanging it.
const startupTimeout = 30 * time.Second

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
	ctx, cancel := context.WithTimeout(t.Context(), startupTimeout)
	defer cancel()
	require.NoError(t, main.Init(ctx, mc))
	t.Cleanup(func() { _ = main.Stop(t.Context()) })
	err = relay.Init(ctx, mc)
	if err == nil {
		t.Cleanup(func() { _ = relay.Stop(t.Context()) })
	}
	return err
}

// TestAlternateOf_ChecksTheSession: an alternate pool starts when its
// sessions match the main pool's, and refuses another database, role,
// session role or search_path, naming the field that differs.
func TestAlternateOf_ChecksTheSession(t *testing.T) {
	dsn := startPostgres(t)
	require.NoError(t, startAlternate(t, dsn, dsn), "the same session")

	other := startPostgres(t)
	require.ErrorContains(t, startAlternate(t, dsn, other), "current_database", "another database")

	withParam := func(base, key, value string) string {
		u, err := url.Parse(base)
		require.NoError(t, err)
		q := u.Query()
		q.Set(key, value)
		// pgx reads a space in a parameter only as %20, not as +.
		u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
		return u.String()
	}
	err := startAlternate(t, dsn, withParam(dsn, "search_path", "pg_catalog"))
	require.ErrorContains(t, err, "search_path", "another search_path")
	assert.NotContains(t, err.Error(), "current_user", "only the field that differs")

	pool, err := kitpgx.Connect(t.Context(), kitpgx.Config{DSN: dsn, AllowPlaintextLoopbackForTests: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	mainRole := u.User.Username()
	_, err = pool.Pool().Exec(t.Context(), "CREATE ROLE relay_other LOGIN PASSWORD 'relay-other'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = pool.Pool().Exec(context.Background(), "DROP OWNED BY relay_other; DROP ROLE relay_other")
	})
	_, err = pool.Pool().Exec(t.Context(), "GRANT CONNECT ON DATABASE "+pgx.Identifier{u.Path[1:]}.Sanitize()+" TO relay_other")
	require.NoError(t, err)
	_, err = pool.Pool().Exec(t.Context(), "GRANT "+pgx.Identifier{mainRole}.Sanitize()+" TO relay_other")
	require.NoError(t, err)
	u.User = url.UserPassword("relay_other", "relay-other")
	err = startAlternate(t, dsn, u.String())
	require.ErrorContains(t, err, "current_user", "another role")
	assert.NotContains(t, err.Error(), "relay-other", "never the password")

	// relay_other logs in and takes the main role: the same current_user,
	// another session_user.
	err = startAlternate(t, dsn, withParam(u.String(), "options", "-c role="+mainRole))
	require.ErrorContains(t, err, "session_user", "another session role")
	assert.NotContains(t, err.Error(), "current_user")
}
