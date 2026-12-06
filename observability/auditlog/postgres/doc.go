// Package postgres is the pgx-backed [auditlog.Store]. It implements
// the tamper-evident chain contract the in-process [auditlog.Logger]
// expects: AppendChained serialises every append under a per-store
// advisory lock, RangeChain iterates in monotonic append order
// independent of caller-supplied timestamps, Tail reads the same order
// after a position for log shipping, and Query exposes the signed-cursor
// paginated view used by operator tooling.
//
// Inside an infra/sqldb/pgx Pool.InTx, a success event is appended in the
// transaction right before it commits ([Store.BeforeCommit]), so the chain
// lock is held only from that append to COMMIT, and a refusal or failure
// right after it ends ([Store.AfterEnd]), so auditing never takes a second
// connection while a transaction holds one.
//
// The module ships its own embedded [Migrations] so a service can
// apply the schema with the kit migrate helper without copying SQL.
// Integration tests live in the sibling integrationtest module so
// production callers do not transitively pull testcontainers.
package postgres
