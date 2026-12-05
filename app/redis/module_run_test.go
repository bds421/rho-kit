package redis

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2/server"
	"github.com/prometheus/client_golang/prometheus"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/app/v2"
	kitredis "github.com/bds421/rho-kit/infra/redis/v2"
	"github.com/bds421/rho-kit/runtime/v2/lifecycle"
)

// noInfoServer is a Redis that answers PING and refuses INFO as a server
// does to an ACL user without it; asked receives each INFO.
func noInfoServer(t *testing.T) (addr string, asked <-chan struct{}) {
	t.Helper()
	srv, err := server.NewServer("127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(srv.Close)
	ch := make(chan struct{}, 16)
	require.NoError(t, srv.Register("PING", func(c *server.Peer, _ string, _ []string) { c.WriteInline("PONG") }))
	require.NoError(t, srv.Register("INFO", func(c *server.Peer, _ string, _ []string) {
		c.WriteError("NOPERM User work has no permissions to run the 'info' command")
		select {
		case ch <- struct{}{}:
		default:
		}
	}))
	return srv.Addr().String(), ch
}

// A role whose ACL refuses INFO keeps running: the memory collector stops
// asking but stays a running component, since a component that returns
// shuts the service down.
func TestModule_KeepsRunningWhenInfoIsRefused(t *testing.T) {
	addr, asked := noInfoServer(t)
	m := Module(&goredis.Options{Addr: addr}, WithConn(kitredis.WithMetricsRegisterer(prometheus.NewRegistry())))
	runner := lifecycle.NewRunner(slog.New(slog.DiscardHandler))
	require.NoError(t, m.Init(t.Context(), app.ModuleContext{ServiceName: "test", Logger: slog.New(slog.DiscardHandler), Runner: runner}))
	t.Cleanup(func() { _ = m.Stop(context.Background()) })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()

	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the memory collector never asked INFO")
	}
	select {
	case err := <-done:
		t.Fatalf("the service stopped after INFO was refused: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the runner did not stop on cancel")
	}
}
