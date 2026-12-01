package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/observability/v2/auditlog"
)

// joinedTx is a READ COMMITTED transaction on an empty chain that records
// its statements; the methods a joined append does not use stay nil.
type joinedTx struct {
	pgx.Tx
	statements []string
}

func (tx *joinedTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.statements = append(tx.statements, sql)
	return pgconn.CommandTag{}, nil
}

func (tx *joinedTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	tx.statements = append(tx.statements, sql)
	return settingsRow(strings.Contains(sql, "current_setting"))
}

type settingsRow bool

func (r settingsRow) Scan(dest ...any) error {
	if !r {
		return pgx.ErrNoRows // an empty chain has no head
	}
	*dest[0].(*string), *dest[1].(*string) = "read committed", "0"
	return nil
}

func appendOne(t *testing.T, tx *joinedTx, hook AppendHook) error {
	t.Helper()
	s := New(new(pgxpool.Pool), WithAppendHook(hook))
	return s.AppendChained(WithTx(t.Context(), tx), func(auditlog.Event) (auditlog.Event, error) {
		return auditlog.Event{ID: "e1", Timestamp: time.Now(), Actor: "a", Action: "thing.done", Resource: "r", Status: auditlog.StatusSuccess, HMAC: []byte{1}}, nil
	})
}

func TestWithAppendHook_RunsInTheAppendsTransactionAfterTheInsert(t *testing.T) {
	tx := &joinedTx{}
	var got auditlog.Event
	err := appendOne(t, tx, func(_ context.Context, in pgx.Tx, e auditlog.Event) error {
		assert.Same(t, tx, in)
		require.NotEmpty(t, tx.statements)
		assert.Contains(t, tx.statements[len(tx.statements)-1], "INSERT INTO audit_log_events")
		got = e
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "e1", got.ID)
}

func TestWithAppendHook_ErrorFailsTheAppend(t *testing.T) {
	errHook := errors.New("outbox write failed")
	err := appendOne(t, &joinedTx{}, func(context.Context, pgx.Tx, auditlog.Event) error { return errHook })
	assert.ErrorIs(t, err, errHook)
}

func TestWithAppendHook_PanicsOnNil(t *testing.T) {
	assert.Panics(t, func() { WithAppendHook(nil) })
}
