package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/bds421/rho-kit/observability/v2/auditlog"
)

// AppendHook runs inside the transaction that appends event, after its
// insert and before the commit, so what it writes in tx (an outbox row
// that tells readers of the new entry) commits or rolls back with the
// entry. The transaction holds the chain lock, so the hook should be
// short. An error aborts the append: the Store's own transaction rolls
// back, and a joined one (see [WithTx]) gets the error, which the caller
// must treat as a failed statement.
type AppendHook func(ctx context.Context, tx pgx.Tx, event auditlog.Event) error

// WithAppendHook runs hook for every event the Store appends, in the
// append's own transaction or the caller's joined one, rotation markers
// included. Panics on a nil hook.
func WithAppendHook(hook AppendHook) Option {
	if hook == nil {
		panic("auditlog/postgres: WithAppendHook hook must not be nil")
	}
	return func(s *Store) { s.onAppend = hook }
}
