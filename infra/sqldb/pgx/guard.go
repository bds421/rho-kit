package pgx

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNestedAcquire is the error a pool with [Config.RefuseNestedAcquire]
// returns when code takes a connection while its ctx carries an open
// transaction on another connection of the same pool. Every such holder
// waits for one more connection, so enough concurrent callers wedge the
// pool. The returned error wraps it and names the caller.
var ErrNestedAcquire = errors.New("pgx: connection taken from the pool while ctx carries an open transaction of the same pool; use Pool.Querier(ctx) or Pool.InTx")

// nestedAcquireGuard refuses an acquire whose ctx carries an open
// transaction on one of the pool's own connections.
type nestedAcquireGuard struct {
	conns sync.Map // *pgx.Conn of this pool -> struct{}
}

// install wires the guard into pcfg's hooks, keeping hooks already set.
func (g *nestedAcquireGuard) install(pcfg *pgxpool.Config) {
	afterConnect := pcfg.AfterConnect
	pcfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if afterConnect != nil {
			if err := afterConnect(ctx, conn); err != nil {
				return err
			}
		}
		g.conns.Store(conn, struct{}{})
		return nil
	}
	beforeClose := pcfg.BeforeClose
	pcfg.BeforeClose = func(conn *pgx.Conn) {
		g.conns.Delete(conn)
		if beforeClose != nil {
			beforeClose(conn)
		}
	}
	prepare := pcfg.PrepareConn
	pcfg.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
		if err := g.check(ctx, conn); err != nil {
			// true: the connection is healthy and goes back to the pool.
			return true, err
		}
		if prepare != nil {
			return prepare(ctx, conn)
		}
		return true, nil
	}
}

// check returns an error naming the caller when ctx carries an open
// transaction on another connection of this pool. acquiring is the
// connection being handed out: when it is the transaction's own, that
// transaction has ended and released it.
func (g *nestedAcquireGuard) check(ctx context.Context, acquiring *pgx.Conn) error {
	s, ok := stateFrom(ctx)
	if !ok || s.active() != nil {
		return nil
	}
	held := s.tx.Conn()
	if held == nil || held == acquiring {
		return nil
	}
	if _, ours := g.conns.Load(held); !ours {
		return nil
	}
	return fmt.Errorf("%w (at %s)", ErrNestedAcquire, nestedAcquireCaller())
}

// guardSkippedPrefixes are the frames between the caller and the guard.
var guardSkippedPrefixes = []string{
	"github.com/jackc/pgx/",
	"github.com/jackc/puddle/",
	"github.com/bds421/rho-kit/infra/sqldb/pgx/v2.(*Pool)",
	"github.com/bds421/rho-kit/infra/sqldb/pgx/v2.(*nestedAcquireGuard)",
	"github.com/bds421/rho-kit/infra/sqldb/pgx/v2.nestedAcquireCaller",
	"github.com/bds421/rho-kit/infra/sqldb/pgx/v2.run",
	"runtime.",
}

// nestedAcquireCaller names the first frame outside pgx, puddle and this
// package: the code that took the second connection. It runs only when
// the guard refuses an acquire.
func nestedAcquireCaller() string {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if !skippedFrame(f.Function) {
			return fmt.Sprintf("%s %s:%d", f.Function, f.File, f.Line)
		}
		if !more {
			return "unknown caller"
		}
	}
}

func skippedFrame(function string) bool {
	for _, prefix := range guardSkippedPrefixes {
		if strings.HasPrefix(function, prefix) {
			return true
		}
	}
	return false
}
