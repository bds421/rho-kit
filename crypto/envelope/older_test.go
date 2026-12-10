package envelope_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/bds421/rho-kit/crypto/v2/envelope"
	"github.com/bds421/rho-kit/crypto/v2/envelope/kekstatic"
)

// WithOlder seals with current and opens what current or an older KEK
// sealed, and nothing neither holds.
func TestWithOlderOpensWhatEitherSealed(t *testing.T) {
	ctx := context.Background()
	old, err := kekstatic.NewKEK("old", bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	cur, err := kekstatic.NewKEK("new", bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	other, err := kekstatic.NewKEK("other", bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	both := envelope.NewBox(envelope.WithOlder(cur, old), "p")
	for _, k := range []envelope.KEK{old, cur} {
		sealed, err := envelope.NewBox(k, "p").Seal(ctx, []byte("v"), "row")
		if err != nil {
			t.Fatal(err)
		}
		if plain, err := both.Open(ctx, sealed, "row"); err != nil || string(plain) != "v" {
			t.Errorf("sealed under %s: %q, %v", k.KeyID(), plain, err)
		}
	}
	sealed, err := both.Seal(ctx, []byte("v"), "row")
	if id, _ := envelope.KeyID(sealed); err != nil || id != "new" {
		t.Errorf("sealed under %q: %v", id, err)
	}
	foreign, err := envelope.NewBox(other, "p").Seal(ctx, []byte("v"), "row")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := both.Open(ctx, foreign, "row"); err == nil {
		t.Error("opened what neither KEK holds")
	}
}
