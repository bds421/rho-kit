package postgres

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/app/v2"
	pgxbackend "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
	"github.com/bds421/rho-kit/observability/v2/health"
	"github.com/bds421/rho-kit/runtime/v2/lifecycle"
)

// readiness initialises m against a port nothing listens on and answers
// one readiness request with its health checks.
func readiness(t *testing.T, m app.Module) int {
	t.Helper()
	mc := app.ModuleContext{Logger: slog.Default(), Runner: lifecycle.NewRunner(slog.Default())}
	require.NoError(t, m.Init(context.Background(), mc))
	t.Cleanup(func() { _ = m.Stop(context.Background()) })

	checker := &health.Checker{Version: "test", Checks: m.HealthChecks()}
	rec := httptest.NewRecorder()
	health.Readiness(checker).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))
	return rec.Code
}

// unreachable is a pool configuration whose ping fails at once.
var unreachable = pgxbackend.Config{
	DSN:                            "postgres://u:p@127.0.0.1:1/db?sslmode=disable",
	AllowPlaintextLoopbackForTests: true,
}

func TestHealthCheck_FailedPingIsNotReady(t *testing.T) {
	assert.Equal(t, http.StatusServiceUnavailable, readiness(t, Module(unreachable)))
}

func TestHealthCheck_NamedFailedPingIsNotReady(t *testing.T) {
	assert.Equal(t, http.StatusServiceUnavailable, readiness(t, Named("relay", unreachable)))
}

func TestHealthCheck_NonCriticalFailedPingStaysReady(t *testing.T) {
	assert.Equal(t, http.StatusOK, readiness(t, Module(unreachable, WithNonCriticalHealth())))
}
