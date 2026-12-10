// Package pgcolumn is the PostgreSQL adapter of [envelope.Column]: a
// column of sealed values that [envelope.RewrapColumn] moves under the
// current key after a KEK rotation.
//
//	column, err := pgcolumn.New(pool.Querier(ctx), pgcolumn.Spec{
//		Schema: "accounts", Table: "connections", Key: "id", Value: "sealed_token",
//	})
//	n, err := envelope.RewrapColumn(ctx, column, kek)
//
// It reads the column in the order of a unique key column (the primary
// key), a batch after the last key read, and replaces a value with
// UPDATE … WHERE key = $1 AND value = $2, so a value a writer changed
// since it was read is not matched. Every name is quoted as an
// identifier; none is ever spliced into SQL as text. Spec.Where, a
// condition that limits the column to some rows, is the program's own SQL.
//
// The key column is scanned into and passed back as a Go value, so its
// type must be one pgx reads and writes as itself: integers, text, uuid,
// timestamps. A composite key is not supported.
//
// Separate module so services that never rotate a key in PostgreSQL do
// not pull pgx through crypto.
package pgcolumn

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/bds421/rho-kit/crypto/v2/envelope"
	pgxbackend "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
)

// ErrInvalidSpec is returned by [New] for a missing table, key or value
// column, or a nil querier.
var ErrInvalidSpec = errors.New("pgcolumn: invalid spec")

// Spec names a column of sealed values.
type Spec struct {
	// Schema is the table's schema; empty means the search path decides.
	Schema string
	// Table is the table that holds the column.
	Table string
	// Key is a unique, non-null column of the table, usually the primary
	// key; batches are read in its order.
	Key string
	// Value is the bytea column of sealed values. NULL and empty values
	// are skipped.
	Value string
	// Where, if set, limits the column to the rows it holds true for, as a
	// condition in SQL: a column whose rows are sealed under different
	// KEKs is re-wrapped one part at a time. It is the program's own text,
	// which reads and replaces only those rows; never build it from input.
	Where string
}

// Column is a column of sealed values in PostgreSQL; it implements
// [envelope.Column].
type Column struct {
	db                 pgxbackend.Querier
	first, next, write string
}

var _ envelope.Column = (*Column)(nil)

// New is the column spec names, read and changed through db: a pool, a
// connection, a transaction, or [pgxbackend.Pool.Querier].
func New(db pgxbackend.Querier, spec Spec) (*Column, error) {
	if db == nil || spec.Table == "" || spec.Key == "" || spec.Value == "" {
		return nil, ErrInvalidSpec
	}
	table := pgx.Identifier{spec.Table}
	if spec.Schema != "" {
		table = pgx.Identifier{spec.Schema, spec.Table}
	}
	t, k, v := table.Sanitize(), pgx.Identifier{spec.Key}.Sanitize(), pgx.Identifier{spec.Value}.Sanitize()
	var where string // the program's own condition (Spec.Where)
	if spec.Where != "" {
		where = " AND (" + spec.Where + ")"
	}
	return &Column{
		db:    db,
		first: fmt.Sprintf("SELECT %[2]s, %[3]s FROM %[1]s WHERE octet_length(%[3]s) > 0%[4]s ORDER BY %[2]s LIMIT $1", t, k, v, where),
		next:  fmt.Sprintf("SELECT %[2]s, %[3]s FROM %[1]s WHERE %[2]s > $2 AND octet_length(%[3]s) > 0%[4]s ORDER BY %[2]s LIMIT $1", t, k, v, where),
		write: fmt.Sprintf("UPDATE %[1]s SET %[3]s = $3 WHERE %[2]s = $1 AND %[3]s = $2%[4]s", t, k, v, where),
	}, nil
}

// Read implements [envelope.Column].
func (c *Column) Read(ctx context.Context, after any, limit int) ([]envelope.ColumnValue, error) {
	var rows pgx.Rows
	var err error
	if after == nil {
		rows, err = c.db.Query(ctx, c.first, limit)
	} else {
		rows, err = c.db.Query(ctx, c.next, limit, after)
	}
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (envelope.ColumnValue, error) {
		var v envelope.ColumnValue
		err := row.Scan(&v.Key, &v.Value)
		return v, err
	})
}

// Replace implements [envelope.Column].
func (c *Column) Replace(ctx context.Context, key any, old, next []byte) (bool, error) {
	tag, err := c.db.Exec(ctx, c.write, key, old, next)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
