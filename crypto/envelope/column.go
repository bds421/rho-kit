package envelope

import (
	"context"
	"fmt"
)

// DefaultRewrapBatch is how many values [RewrapColumn] reads at once
// unless [WithRewrapBatch] says otherwise.
const DefaultRewrapBatch = 500

// Column is a stored column of sealed values, as [RewrapColumn] reads and
// changes it. crypto/envelope/pgcolumn is its PostgreSQL adapter.
type Column interface {
	// Read returns up to limit values in the order of their row keys,
	// starting after the row key after (nil for the first batch). Empty
	// and missing values are left out; fewer than limit values means the
	// column has no more.
	Read(ctx context.Context, after any, limit int) ([]ColumnValue, error)
	// Replace puts next into the row of key only if that row still holds
	// old, and reports whether it did: false when a writer changed or
	// deleted the row since it was read.
	Replace(ctx context.Context, key any, old, next []byte) (bool, error)
}

// ColumnValue is one sealed value of a [Column] and the key of its row.
type ColumnValue struct {
	// Key identifies the row; [Column.Read] continues after it.
	Key any
	// Value is the sealed value as stored.
	Value []byte
}

// RewrapCount is what [RewrapColumn] did with a column's values.
type RewrapCount struct {
	// Rewrapped were under an older key and are now under the current one.
	Rewrapped int
	// Current were under the KEK's current key already and stay as they are.
	Current int
	// Changed were changed or deleted by a writer since they were read. A
	// writer seals under the current key, so they are left alone.
	Changed int
	// Failed name a key the KEK does not hold, are no envelope, or could
	// not be replaced; they keep their key.
	Failed int
}

// RewrapOption configures [RewrapColumn].
type RewrapOption func(*rewrapConfig)

type rewrapConfig struct {
	batch int
}

// WithRewrapBatch sets how many values [RewrapColumn] reads at once. It
// panics unless n is positive.
func WithRewrapBatch(n int) RewrapOption {
	if n < 1 {
		panic("envelope: WithRewrapBatch needs a positive batch size")
	}
	return func(c *rewrapConfig) { c.batch = n }
}

// RewrapColumn moves every value of column under kek's current key
// ([KEK.KeyID]) with [Encryptor.Rewrap], which leaves the ciphertext and
// its binding as they are, so it needs neither a value's purpose nor what
// it is bound to.
//
// It reads the column in batches and replaces each value on its own, only
// where it is still the value read; a value already under the current key
// ([KeyID]) is left alone. So a run is idempotent, a run that stopped
// half-way is finished by running it again, and a value a writer seals
// meanwhile is kept. A value it cannot re-wrap does not stop the others:
// the error names how many kept their key and the last cause. A failed
// read or an ended ctx stops the run with the counts so far.
//
// A KEK whose KeyID differs from the key ID its Wrap embeds (a KMS that
// names key versions) re-wraps every value on every run; the values stay
// readable either way.
// A nil option panics.
func RewrapColumn(ctx context.Context, column Column, kek KEK, opts ...RewrapOption) (RewrapCount, error) {
	var n RewrapCount
	if column == nil || kek == nil {
		return n, ErrInvalidEncryptor
	}
	cfg := rewrapConfig{batch: DefaultRewrapBatch}
	for _, opt := range opts {
		if opt == nil {
			panic("envelope: RewrapColumn option must not be nil")
		}
		opt(&cfg)
	}
	current, enc := kek.KeyID(), NewEncryptor(kek)
	var after any
	var failed error
	for {
		batch, err := column.Read(ctx, after, cfg.batch)
		if err != nil {
			return n, fmt.Errorf("envelope: read column: %w", err)
		}
		for _, v := range batch {
			if err := ctx.Err(); err != nil {
				return n, err
			}
			done, err := rewrapValue(ctx, column, enc, current, v)
			switch {
			case err != nil:
				n.Failed++
				failed = err
			case done == wasCurrent:
				n.Current++
			case done == rewrapped:
				n.Rewrapped++
			default:
				n.Changed++
			}
		}
		if len(batch) < cfg.batch {
			break
		}
		after = batch[len(batch)-1].Key
	}
	if n.Failed > 0 {
		return n, fmt.Errorf("envelope: %d values kept their key, the last: %w", n.Failed, failed)
	}
	return n, nil
}

// outcome is what happened to one value.
type outcome int

const (
	wasCurrent outcome = iota
	rewrapped
	changed
)

// rewrapValue re-wraps v unless it is under current, and replaces it.
func rewrapValue(ctx context.Context, column Column, enc *Encryptor, current string, v ColumnValue) (outcome, error) {
	id, err := KeyID(v.Value)
	if err != nil {
		return 0, err
	}
	if id == current {
		return wasCurrent, nil
	}
	next, err := enc.Rewrap(ctx, v.Value)
	if err != nil {
		return 0, err
	}
	replaced, err := column.Replace(ctx, v.Key, v.Value, next)
	if err != nil || !replaced {
		return changed, err
	}
	return rewrapped, nil
}
