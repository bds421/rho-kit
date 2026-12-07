//go:build integration

package outboxpg

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	outboxpg "github.com/bds421/rho-kit/infra/outbox/postgres/v2"
	kitpgx "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
	"github.com/bds421/rho-kit/infra/v2/outbox"
)

// servicePublisher stands for a publisher that reaches a service built on
// the requests' pool: it queries through requests.Querier before it hands
// the entry on.
type servicePublisher struct {
	requests *kitpgx.Pool
	out      chan outbox.Entry
}

func (p servicePublisher) Publish(ctx context.Context, e outbox.Entry) error {
	if _, err := p.requests.Querier(ctx).Exec(ctx, "SELECT 1"); err != nil {
		return err
	}
	p.out <- e
	return nil
}

// TestRelay_OnANamedPool is the documented relay on a pool of its own: its
// store is built on the relay pool, and WithPool sends the queries of the
// service it publishes through from the requests' pool to the relay pool.
// The requests' pool hands out no connection while the relay works.
func TestRelay_OnANamedPool(t *testing.T) {
	dsn := startPostgres(t)
	_ = openAndMigrate(t, dsn)
	connect := func() *kitpgx.Pool {
		pool, err := kitpgx.Connect(t.Context(), kitpgx.Config{DSN: dsn, AllowPlaintextLoopbackForTests: true})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	requests, relayPool := connect(), connect()
	store := outboxpg.New(relayPool.Pool())
	entry := mustEntry()
	require.NoError(t, store.Insert(t.Context(), entry))

	requestsBefore := requests.Pool().Stat().AcquireCount()
	relayBefore := relayPool.Pool().Stat().AcquireCount()
	out := make(chan outbox.Entry, 1)
	relay := outbox.NewRelay(store, servicePublisher{requests: requests, out: out},
		slog.New(slog.DiscardHandler), outbox.WithPollInterval(time.Hour))
	ctx, cancel := context.WithCancel(kitpgx.WithPool(t.Context(), requests, relayPool))
	done := make(chan error, 1)
	go func() { done <- relay.Start(ctx) }()
	select {
	case got := <-out:
		require.Equal(t, entry.ID, got.ID)
	case <-time.After(10 * time.Second):
		t.Fatal("the relay did not publish")
	}
	cancel()
	require.NoError(t, <-done)

	assert.Equal(t, requestsBefore, requests.Pool().Stat().AcquireCount(), "the requests' pool handed out no connection")
	assert.Greater(t, relayPool.Pool().Stat().AcquireCount(), relayBefore+1, "the relay pool served the claim and the service's query")
}
