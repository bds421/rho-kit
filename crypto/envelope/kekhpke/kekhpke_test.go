package kekhpke_test

import (
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"testing"

	"github.com/bds421/rho-kit/crypto/v2/envelope"
	"github.com/bds421/rho-kit/crypto/v2/envelope/kekhpke"
	"github.com/bds421/rho-kit/crypto/v2/envelope/kekstatic"
	"github.com/bds421/rho-kit/crypto/v2/envelope/kektest"
)

func newKEK(t *testing.T, id string) *kekhpke.KEK {
	t.Helper()
	priv, err := hpke.MLKEM768X25519().GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := kekhpke.NewKEK(id, priv)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestTheHPKEKEKConforms(t *testing.T) {
	kektest.Conform(t, newKEK(t, "k1"))
}

// A value sealed with the public key alone opens only with the private
// key; the sealer opens nothing, not even what it sealed.
func TestASealerSealsWhatOnlyThePrivateKeyOpens(t *testing.T) {
	ctx := context.Background()
	priv, pub := pemPair(t)
	k, err := kekhpke.NewKEK("k1", priv)
	if err != nil {
		t.Fatal(err)
	}
	s, err := kekhpke.NewSealer("k1", pub)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := envelope.NewBox(s, "p").Seal(ctx, []byte("secret"), "row")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := envelope.NewBox(s, "p").Open(ctx, sealed, "row"); !errors.Is(err, kekhpke.ErrSealOnly) {
		t.Errorf("the sealer opened: %v", err)
	}
	plain, err := envelope.NewBox(k, "p").Open(ctx, sealed, "row")
	if err != nil || string(plain) != "secret" {
		t.Errorf("the private key: %q, %v", plain, err)
	}
	other := newKEK(t, "k1")
	if _, err := envelope.NewBox(other, "p").Open(ctx, sealed, "row"); err == nil {
		t.Error("another private key under the same ID opened it")
	}
}

// After a move to a new key, values sealed under an older KEK of another
// kind open through WithOlder and RewrapColumn moves them under the new
// key, which a KEK without the older one then opens.
func TestValuesOfAnOlderKEKMoveUnderTheHPKEKey(t *testing.T) {
	ctx := context.Background()
	old, err := kekstatic.NewKEK("old", make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := envelope.NewBox(old, "p").Seal(ctx, []byte("secret"), "row")
	if err != nil {
		t.Fatal(err)
	}
	k := newKEK(t, "new")
	column := &memColumn{values: []envelope.ColumnValue{{Key: 1, Value: sealed}}}
	n, err := envelope.RewrapColumn(ctx, column, envelope.WithOlder(k, old))
	if err != nil || n.Rewrapped != 1 {
		t.Fatalf("rewrap: %+v, %v", n, err)
	}
	plain, err := envelope.NewBox(k, "p").Open(ctx, column.values[0].Value, "row")
	if err != nil || string(plain) != "secret" {
		t.Errorf("after the move: %q, %v", plain, err)
	}
}

type memColumn struct{ values []envelope.ColumnValue }

func (c *memColumn) Read(_ context.Context, after any, limit int) ([]envelope.ColumnValue, error) {
	if after != nil {
		return nil, nil
	}
	return c.values[:min(limit, len(c.values))], nil
}

func (c *memColumn) Replace(_ context.Context, key any, old, next []byte) (bool, error) {
	for i, v := range c.values {
		if v.Key == key && string(v.Value) == string(old) {
			c.values[i].Value = next
			return true, nil
		}
	}
	return false, nil
}

// pemPair is an X25519 pair in PEM, as `openssl genpkey -algorithm x25519`
// and `openssl pkey -pubout` write it.
func pemPair(t *testing.T) (hpke.PrivateKey, hpke.PublicKey) {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	priv, err := kekhpke.ParsePrivateKeyPEM(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if err != nil {
		t.Fatal(err)
	}
	pub, err := kekhpke.ParsePublicKeyPEM(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub
}

// A wrap opens only under the key ID it was made for, even where the same
// private key is held under another ID.
func TestAWrapOpensOnlyUnderItsKeyID(t *testing.T) {
	priv, err := hpke.MLKEM768X25519().GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := kekhpke.NewKEK("a", priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.AddKey("b", priv); err != nil {
		t.Fatal(err)
	}
	_, wrapped, err := k.Wrap(context.Background(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Unwrap(context.Background(), "b", wrapped); err == nil {
		t.Error("a wrap for a opened under b")
	}
}
