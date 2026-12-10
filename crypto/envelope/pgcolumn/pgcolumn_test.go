package pgcolumn_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bds421/rho-kit/crypto/envelope/pgcolumn/v2"
	"github.com/bds421/rho-kit/crypto/v2/envelope"
	"github.com/bds421/rho-kit/crypto/v2/envelope/kekstatic"
)

// table is a querier over one table in memory, keyed by int64 in order.
// It answers by the number of arguments: a first batch, a batch after a
// key, a replace; and keeps the statements it ran.
type table struct {
	keys   []int64
	values map[int64][]byte
	sql    []string
}

func (f *table) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.sql = append(f.sql, sql)
	limit := args[0].(int)
	var out [][2]any
	for _, k := range f.keys {
		if len(args) == 2 && k <= args[1].(int64) {
			continue
		}
		if len(f.values[k]) > 0 && len(out) < limit {
			out = append(out, [2]any{k, f.values[k]})
		}
	}
	return &rows{rows: out, at: -1}, nil
}

func (f *table) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.sql = append(f.sql, sql)
	k := args[0].(int64)
	if !bytes.Equal(f.values[k], args[1].([]byte)) {
		return pgconn.NewCommandTag("UPDATE 0"), nil
	}
	f.values[k] = args[2].([]byte)
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (f *table) QueryRow(context.Context, string, ...any) pgx.Row { panic("not used") }

// rows is pgx.Rows over values in memory.
type rows struct {
	pgx.Rows
	rows [][2]any
	at   int
}

func (r *rows) Next() bool                    { r.at++; return r.at < len(r.rows) }
func (r *rows) Err() error                    { return nil }
func (r *rows) Close()                        {}
func (r *rows) CommandTag() pgconn.CommandTag { return pgconn.NewCommandTag("SELECT") }
func (r *rows) Scan(dest ...any) error {
	*dest[0].(*any) = r.rows[r.at][0]
	*dest[1].(*[]byte) = r.rows[r.at][1].([]byte)
	return nil
}

func kek(t *testing.T, id string, b byte) *kekstatic.KEK {
	t.Helper()
	k, err := kekstatic.NewKEK(id, bytes.Repeat([]byte{b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Names are quoted as identifiers: a quote in a name stays part of the
// name and ends no identifier.
func TestNewQuotesEveryName(t *testing.T) {
	db := &table{values: map[int64][]byte{}}
	column, err := pgcolumn.New(db, pgcolumn.Spec{Schema: `odd"schema`, Table: "t; DROP TABLE x", Key: "id", Value: "sealed"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := column.Read(t.Context(), nil, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := column.Read(t.Context(), int64(3), 10); err != nil {
		t.Fatal(err)
	}
	if _, err := column.Replace(t.Context(), int64(3), []byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`SELECT "id", "sealed" FROM "odd""schema"."t; DROP TABLE x" WHERE octet_length("sealed") > 0 ORDER BY "id" LIMIT $1`,
		`SELECT "id", "sealed" FROM "odd""schema"."t; DROP TABLE x" WHERE "id" > $2 AND octet_length("sealed") > 0 ORDER BY "id" LIMIT $1`,
		`UPDATE "odd""schema"."t; DROP TABLE x" SET "sealed" = $3 WHERE "id" = $1 AND "sealed" = $2`,
	}
	if !slices.Equal(db.sql, want) {
		t.Errorf("statements:\n%q\nwant\n%q", db.sql, want)
	}
}

func TestNewRefusesAnIncompleteSpec(t *testing.T) {
	db := &table{}
	for _, spec := range []pgcolumn.Spec{
		{Key: "id", Value: "v"},
		{Table: "t", Value: "v"},
		{Table: "t", Key: "id"},
	} {
		if _, err := pgcolumn.New(db, spec); !errors.Is(err, pgcolumn.ErrInvalidSpec) {
			t.Errorf("%+v: %v", spec, err)
		}
	}
	if _, err := pgcolumn.New(nil, pgcolumn.Spec{Table: "t", Key: "id", Value: "v"}); !errors.Is(err, pgcolumn.ErrInvalidSpec) {
		t.Errorf("nil querier: %v", err)
	}
}

// Through the adapter, RewrapColumn reads in batches after the last key
// and re-wraps every value once.
func TestRewrapColumnThroughTheAdapter(t *testing.T) {
	old := kek(t, "k-old", 1)
	db := &table{values: map[int64][]byte{}}
	for k := range int64(5) {
		v, err := envelope.NewBox(old, "p").Seal(t.Context(), []byte{byte(k)})
		if err != nil {
			t.Fatal(err)
		}
		db.keys, db.values[k] = append(db.keys, k), v
	}
	rotated := kek(t, "k-new", 2)
	if err := rotated.AddKey("k-old", bytes.Repeat([]byte{1}, 32)); err != nil {
		t.Fatal(err)
	}
	column, err := pgcolumn.New(db, pgcolumn.Spec{Table: "t", Key: "id", Value: "v"})
	if err != nil {
		t.Fatal(err)
	}
	n, err := envelope.RewrapColumn(t.Context(), column, rotated, envelope.WithRewrapBatch(2))
	if err != nil || n != (envelope.RewrapCount{Rewrapped: 5}) {
		t.Fatalf("run: %+v, %v", n, err)
	}
	for k, v := range db.values {
		if id, _ := envelope.KeyID(v); id != "k-new" {
			t.Errorf("value %d under %q", k, id)
		}
	}
}

// A column limited by Where reads and replaces only the rows it holds for.
func TestWhereLimitsEveryStatement(t *testing.T) {
	db := &table{values: map[int64][]byte{}}
	column, err := pgcolumn.New(db, pgcolumn.Spec{Table: "t", Key: "id", Value: "sealed", Where: "kind = 'remote'"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = column.Read(t.Context(), nil, 10)
	_, _ = column.Read(t.Context(), int64(3), 10)
	_, _ = column.Replace(t.Context(), int64(3), []byte("a"), []byte("b"))
	for _, sql := range db.sql {
		if !strings.Contains(sql, ` AND (kind = 'remote')`) {
			t.Errorf("%q is not limited", sql)
		}
	}
}
