package pgx

import (
	"context"
	"sync/atomic"
	"testing"

	jpgx "github.com/jackc/pgx/v5"
)

// countingTracer counts the connections it saw the pool open.
type countingTracer struct {
	connects atomic.Int32
}

func (*countingTracer) TraceQueryStart(ctx context.Context, _ *jpgx.Conn, _ jpgx.TraceQueryStartData) context.Context {
	return ctx
}

func (*countingTracer) TraceQueryEnd(context.Context, *jpgx.Conn, jpgx.TraceQueryEndData) {}

func (t *countingTracer) TraceConnectStart(ctx context.Context, _ jpgx.TraceConnectStartData) context.Context {
	t.connects.Add(1)
	return ctx
}

func (*countingTracer) TraceConnectEnd(context.Context, jpgx.TraceConnectEndData) {}

func TestConnect_TracerTracesThePoolsConnections(t *testing.T) {
	tracer := &countingTracer{}
	pool, err := Connect(context.Background(), Config{
		DSN:                            "postgres://u:p@127.0.0.1:1/db?sslmode=disable",
		AllowPlaintextLoopbackForTests: true,
		Tracer:                         tracer,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	// Nothing listens on port 1, so the ping fails after the tracer saw
	// the pool open a connection.
	pingErr := pool.Ping(context.Background())
	if pingErr == nil || tracer.connects.Load() == 0 {
		t.Fatalf("ping = %v, traced connects = %d; want a failed ping the tracer saw", pingErr, tracer.connects.Load())
	}
	if got := pool.Pool().Config().ConnConfig.Tracer; got != tracer {
		t.Fatalf("pool tracer = %v, want the configured tracer", got)
	}
}
