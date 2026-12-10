package envelope_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bds421/rho-kit/crypto/v2/envelope"
	"github.com/bds421/rho-kit/crypto/v2/envelope/kekstatic"
)

// memoryColumn is a column in memory keyed by row number. failAfter > 0
// fails every replace after that many, as a run whose connection was
// lost half-way; written stands for a writer that changes a row between
// the read and the replace; reads counts the batches read.
type memoryColumn struct {
	values    [][]byte
	failAfter int
	replaced  int
	reads     int
	readErr   error
	written   func(values [][]byte)
}

func (m *memoryColumn) Read(_ context.Context, after any, limit int) ([]envelope.ColumnValue, error) {
	m.reads++
	if m.readErr != nil {
		return nil, m.readErr
	}
	start := 0
	if after != nil {
		start = after.(int) + 1
	}
	var out []envelope.ColumnValue
	for i := start; i < len(m.values) && len(out) < limit; i++ {
		if len(m.values[i]) > 0 {
			out = append(out, envelope.ColumnValue{Key: i, Value: bytes.Clone(m.values[i])})
		}
	}
	return out, nil
}

func (m *memoryColumn) Replace(_ context.Context, key any, old, next []byte) (bool, error) {
	if m.failAfter > 0 && m.replaced >= m.failAfter {
		return false, errors.New("connection lost")
	}
	if m.written != nil {
		m.written(m.values)
		m.written = nil
	}
	i := key.(int)
	if !bytes.Equal(m.values[i], old) {
		return false, nil
	}
	m.values[i] = next
	m.replaced++
	return true, nil
}

func testKEK(t *testing.T, id string, b byte, older map[string]byte) *kekstatic.KEK {
	t.Helper()
	kek, err := kekstatic.NewKEK(id, bytes.Repeat([]byte{b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for id, b := range older {
		if err := kek.AddKey(id, bytes.Repeat([]byte{b}, 32)); err != nil {
			t.Fatal(err)
		}
	}
	return kek
}

// sealedColumn seals n values under kek, each bound to its row.
func sealedColumn(t *testing.T, kek envelope.KEK, n int) *memoryColumn {
	t.Helper()
	m := &memoryColumn{}
	for i := range n {
		v, err := envelope.NewBox(kek, "p").Seal(t.Context(), []byte{byte(i)}, string(rune('a'+i)))
		if err != nil {
			t.Fatal(err)
		}
		m.values = append(m.values, v)
	}
	return m
}

// opensAll fails unless every value opens under kek, bound to its row.
func opensAll(t *testing.T, kek envelope.KEK, m *memoryColumn) {
	t.Helper()
	for i, v := range m.values {
		plain, err := envelope.NewBox(kek, "p").Open(t.Context(), v, string(rune('a'+i)))
		if err != nil || !bytes.Equal(plain, []byte{byte(i)}) {
			t.Errorf("value %d: %v, %v", i, plain, err)
		}
	}
}

// After a rotation the old key still opens; RewrapColumn moves every
// value under the new key, which then opens them alone, and a second run
// changes nothing.
func TestRewrapColumnMovesEveryValueUnderTheCurrentKey(t *testing.T) {
	column := sealedColumn(t, testKEK(t, "k-old", 1, nil), 5)
	rotated := testKEK(t, "k-new", 2, map[string]byte{"k-old": 1})

	n, err := envelope.RewrapColumn(t.Context(), column, rotated, envelope.WithRewrapBatch(2))
	if err != nil || n != (envelope.RewrapCount{Rewrapped: 5}) {
		t.Fatalf("first run: %+v, %v", n, err)
	}
	if column.reads != 3 {
		t.Errorf("read %d batches of 2 for 5 values, want 3", column.reads)
	}
	opensAll(t, testKEK(t, "k-new", 2, nil), column)

	n, err = envelope.RewrapColumn(t.Context(), column, rotated)
	if err != nil || n != (envelope.RewrapCount{Current: 5}) {
		t.Errorf("second run: %+v, %v", n, err)
	}
}

// A run that stops half-way leaves every value readable, some under the
// old key, and the next run finishes it.
func TestRewrapColumnThatStoppedHalfWayIsFinishedByTheNext(t *testing.T) {
	column := sealedColumn(t, testKEK(t, "k-old", 1, nil), 3)
	rotated := testKEK(t, "k-new", 2, map[string]byte{"k-old": 1})
	column.failAfter = 1

	n, err := envelope.RewrapColumn(t.Context(), column, rotated)
	if err == nil || !strings.Contains(err.Error(), "2 values kept their key") || n != (envelope.RewrapCount{Rewrapped: 1, Failed: 2}) {
		t.Fatalf("stopped run: %+v, %v", n, err)
	}
	opensAll(t, rotated, column)

	column.failAfter = 0
	n, err = envelope.RewrapColumn(t.Context(), column, rotated)
	if err != nil || n != (envelope.RewrapCount{Rewrapped: 2, Current: 1}) {
		t.Errorf("next run: %+v, %v", n, err)
	}
	opensAll(t, testKEK(t, "k-new", 2, nil), column)
}

// A value a writer replaced between the read and the replace is the
// writer's: it is kept and counted as changed, not as re-wrapped.
func TestRewrapColumnKeepsAValueAWriterChangedMeanwhile(t *testing.T) {
	column := sealedColumn(t, testKEK(t, "k-old", 1, nil), 2)
	rotated := testKEK(t, "k-new", 2, map[string]byte{"k-old": 1})
	written := sealedColumn(t, rotated, 1).values[0]
	column.written = func(values [][]byte) { values[0] = written }

	n, err := envelope.RewrapColumn(t.Context(), column, rotated)
	if err != nil || n != (envelope.RewrapCount{Rewrapped: 1, Changed: 1}) {
		t.Fatalf("run: %+v, %v", n, err)
	}
	if !bytes.Equal(column.values[0], written) {
		t.Errorf("the writer's value was replaced")
	}
}

// A value under a key the KEK does not hold, or no envelope at all, does
// not stop the others; the run fails with the count.
func TestRewrapColumnGoesOnPastAValueItCannotRewrap(t *testing.T) {
	column := sealedColumn(t, testKEK(t, "k-lost", 9, nil), 1)
	column.values = append(column.values, []byte("plain"), nil)
	column.values = append(column.values, sealedColumn(t, testKEK(t, "k-old", 1, nil), 1).values...)
	rotated := testKEK(t, "k-new", 2, map[string]byte{"k-old": 1})

	n, err := envelope.RewrapColumn(t.Context(), column, rotated)
	if err == nil || n != (envelope.RewrapCount{Rewrapped: 1, Failed: 2}) {
		t.Errorf("run: %+v, %v", n, err)
	}
}

// A failed read and an ended context stop the run with the counts so far.
func TestRewrapColumnStopsOnAFailedReadOrAnEndedContext(t *testing.T) {
	rotated := testKEK(t, "k-new", 2, nil)
	column := sealedColumn(t, rotated, 1)
	column.readErr = errors.New("database unreachable")
	if _, err := envelope.RewrapColumn(t.Context(), column, rotated); err == nil || !strings.Contains(err.Error(), "database unreachable") {
		t.Errorf("failed read: %v", err)
	}

	column.readErr = nil
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	n, err := envelope.RewrapColumn(ctx, column, rotated)
	if !errors.Is(err, context.Canceled) || n != (envelope.RewrapCount{}) {
		t.Errorf("ended context: %+v, %v", n, err)
	}
}

func TestRewrapColumnRefusesANilColumnOrKEK(t *testing.T) {
	if _, err := envelope.RewrapColumn(t.Context(), nil, testKEK(t, "k", 1, nil)); !errors.Is(err, envelope.ErrInvalidEncryptor) {
		t.Errorf("nil column: %v", err)
	}
	if _, err := envelope.RewrapColumn(t.Context(), &memoryColumn{}, nil); !errors.Is(err, envelope.ErrInvalidEncryptor) {
		t.Errorf("nil KEK: %v", err)
	}
}

func TestWithRewrapBatchPanicsUnlessPositive(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("no panic for 0")
		}
	}()
	envelope.WithRewrapBatch(0)
}

func TestRewrapColumnPanicsOnANilOption(t *testing.T) {
	defer func() {
		if got := recover(); got != "envelope: RewrapColumn option must not be nil" {
			t.Errorf("panic = %v", got)
		}
	}()
	_, _ = envelope.RewrapColumn(t.Context(), &memoryColumn{}, testKEK(t, "k", 1, nil), nil)
}
