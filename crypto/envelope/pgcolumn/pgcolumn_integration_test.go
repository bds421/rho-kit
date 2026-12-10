//go:build integration

package pgcolumn_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bds421/rho-kit/crypto/envelope/pgcolumn/v2"
	"github.com/bds421/rho-kit/crypto/v2/envelope"
	"github.com/bds421/rho-kit/infra/sqldb/dbtest/v2"
)

func startPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg := dbtest.StartPostgres(t, "rewrap")
	u := url.URL{Scheme: "postgres", User: url.UserPassword(cfg.User, cfg.Password), Host: fmt.Sprintf("%s:%d", cfg.Host, cfg.Port), Path: "/rewrap", RawQuery: "sslmode=disable"}
	pool, err := pgxpool.New(t.Context(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// stopping is a column whose run ends after stopAfter replaces, as a
// process that was stopped half-way.
type stopping struct {
	envelope.Column
	stopAfter int
	cancel    context.CancelFunc
}

func (s *stopping) Replace(ctx context.Context, key any, old, next []byte) (bool, error) {
	if s.stopAfter == 0 {
		s.cancel()
		return false, context.Canceled
	}
	s.stopAfter--
	return s.Column.Replace(ctx, key, old, next)
}

// A column under a quoted schema and a uuid key: a run that stopped
// half-way is finished by the next, a value a writer changed is kept,
// and every value then opens under the new key alone.
func TestRewrapColumnInPostgreSQL(t *testing.T) {
	pool := startPool(t)
	ctx := t.Context()
	for _, stmt := range []string{
		`CREATE SCHEMA "odd""schema"`,
		`CREATE TABLE "odd""schema".secrets (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), "sealed value" bytea)`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	old := kek(t, "k-old", 1)
	box := envelope.NewBox(old, "secret")
	for i := range 5 {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO "odd""schema".secrets ("sealed value") VALUES (NULL) RETURNING id::text`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		v, err := box.Seal(ctx, []byte{byte(i)}, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE "odd""schema".secrets SET "sealed value" = $1 WHERE id = $2`, v, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO "odd""schema".secrets ("sealed value") VALUES (NULL), ('')`); err != nil {
		t.Fatal(err)
	}
	rotated := kek(t, "k-new", 2)
	if err := rotated.AddKey("k-old", bytes.Repeat([]byte{1}, 32)); err != nil {
		t.Fatal(err)
	}
	column, err := pgcolumn.New(pool, pgcolumn.Spec{Schema: `odd"schema`, Table: "secrets", Key: "id", Value: "sealed value"})
	if err != nil {
		t.Fatal(err)
	}

	stopped, cancel := context.WithCancel(ctx)
	n, err := envelope.RewrapColumn(stopped, &stopping{Column: column, stopAfter: 2, cancel: cancel}, rotated, envelope.WithRewrapBatch(2))
	if !errors.Is(err, context.Canceled) || n.Rewrapped != 2 {
		t.Fatalf("stopped run: %+v, %v", n, err)
	}

	n, err = envelope.RewrapColumn(ctx, column, rotated, envelope.WithRewrapBatch(2))
	if err != nil || n != (envelope.RewrapCount{Rewrapped: 3, Current: 2}) {
		t.Fatalf("next run: %+v, %v", n, err)
	}

	alone := envelope.NewBox(kek(t, "k-new", 2), "secret")
	rows, err := pool.Query(ctx, `SELECT id::text, "sealed value" FROM "odd""schema".secrets WHERE octet_length("sealed value") > 0`)
	if err != nil {
		t.Fatal(err)
	}
	opened := 0
	for rows.Next() {
		var id string
		var v []byte
		if err := rows.Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		if _, err := alone.Open(ctx, v, id); err != nil {
			t.Errorf("row %s: %v", id, err)
		}
		opened++
	}
	if rows.Err() != nil || opened != 5 {
		t.Errorf("opened %d values, %v", opened, rows.Err())
	}
}

// A value a writer replaced since it was read matches no row.
func TestReplaceLeavesAValueAWriterChanged(t *testing.T) {
	pool := startPool(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `CREATE TABLE secrets (id bigint PRIMARY KEY, sealed bytea); INSERT INTO secrets VALUES (1, 'written')`); err != nil {
		t.Fatal(err)
	}
	column, err := pgcolumn.New(pool, pgcolumn.Spec{Table: "secrets", Key: "id", Value: "sealed"})
	if err != nil {
		t.Fatal(err)
	}
	values, err := column.Read(ctx, nil, 10)
	if err != nil || len(values) != 1 {
		t.Fatalf("read: %v, %v", values, err)
	}
	replaced, err := column.Replace(ctx, values[0].Key, []byte("read"), []byte("re-wrapped"))
	if err != nil || replaced {
		t.Errorf("replace of a value no longer there: %v, %v", replaced, err)
	}
	replaced, err = column.Replace(ctx, values[0].Key, []byte("written"), []byte("re-wrapped"))
	if err != nil || !replaced {
		t.Errorf("replace of the value there: %v, %v", replaced, err)
	}
}
