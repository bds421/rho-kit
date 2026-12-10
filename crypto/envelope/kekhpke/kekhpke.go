// Package kekhpke is an asymmetric [envelope.KEK]: each DEK is sealed
// with HPKE (RFC 9180, Go's crypto/hpke) to a public key, so a process
// that only seals values holds the public key alone and cannot open what
// it sealed, not even its own; the process that opens them holds the
// private key.
//
// The KEM is the key's: MLKEM768-X25519 (X-Wing, post-quantum hybrid)
// for keys made in Go (hpke.MLKEM768X25519().GenerateKey()), or DHKEM
// over X25519 or a NIST curve for keys made elsewhere, such as with
// `openssl genpkey -algorithm x25519`, read with [ParsePrivateKeyPEM] and
// [ParsePublicKeyPEM]. The KDF is HKDF-SHA256, the AEAD AES-256-GCM. The
// key ID is bound into each wrap as HPKE info, as kekstatic binds it as
// AAD: a wrap opens only under the key ID it was made for.
//
// [Sealer] holds a public key and only wraps; its Unwrap fails with
// [ErrSealOnly]. [KEK] holds private keys: it wraps to the current one's
// public key and unwraps under any key it holds, so after a rotation
// ([KEK.AddKey], [KEK.Rotate]) the older keys open what they sealed until
// [envelope.RewrapColumn] has moved it. Values sealed under a KEK of
// another kind open through [envelope.WithOlder].
//
// Like kekstatic, the private keys live in process memory: whoever reads
// the opening process's memory reads every value; Close drops them but
// cannot zero them. HPKE's base mode authenticates no sender: whoever
// holds the public key, the sealing process too, can seal a value that
// opens under its key ID, so a sealer keeps values secret, not authentic
// beyond their binding.
package kekhpke

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hpke"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/bds421/rho-kit/crypto/v2/envelope"
)

// ErrSealOnly is returned by [Sealer.Unwrap]: a sealer holds no private
// key.
var ErrSealOnly = errors.New("kekhpke: a sealer holds no private key and opens nothing")

// ErrUnknownKeyID is returned by [KEK.Unwrap] for a key ID the KEK does not
// hold.
var ErrUnknownKeyID = errors.New("kekhpke: unknown keyID")

// ErrKEKClosed is returned by every call on a [KEK] after [KEK.Close].
var ErrKEKClosed = errors.New("kekhpke: KEK closed")

// infoDomain opens the HPKE info of a wrap; the key ID follows it.
const infoDomain = "rho-kit/envelope/kekhpke/v1\x00"

func info(keyID string) []byte { return append([]byte(infoDomain), keyID...) }

// ParsePrivateKeyPEM reads a PKCS #8 PEM private key of X25519 or a NIST
// curve (P-256, P-384, P-521) as a DHKEM private key.
func ParsePrivateKeyPEM(text []byte) (hpke.PrivateKey, error) {
	block, _ := pem.Decode(text)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("kekhpke: not a PEM private key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("kekhpke: not a PKCS #8 private key")
	}
	var priv *ecdh.PrivateKey
	switch k := key.(type) {
	case *ecdh.PrivateKey:
		priv = k
	case *ecdsa.PrivateKey:
		if priv, err = k.ECDH(); err != nil {
			return nil, errors.New("kekhpke: the private key's curve has no key exchange")
		}
	default:
		return nil, errors.New("kekhpke: the private key is not X25519 or a NIST curve")
	}
	return hpke.NewDHKEMPrivateKey(priv)
}

// ParsePublicKeyPEM reads a PKIX PEM public key of X25519 or a NIST curve
// as a DHKEM public key.
func ParsePublicKeyPEM(text []byte) (hpke.PublicKey, error) {
	block, _ := pem.Decode(text)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("kekhpke: not a PEM public key")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, errors.New("kekhpke: not a PKIX public key")
	}
	var pub *ecdh.PublicKey
	switch k := key.(type) {
	case *ecdh.PublicKey:
		pub = k
	case *ecdsa.PublicKey:
		if pub, err = k.ECDH(); err != nil {
			return nil, errors.New("kekhpke: the public key's curve has no key exchange")
		}
	default:
		return nil, errors.New("kekhpke: the public key is not X25519 or a NIST curve")
	}
	return hpke.NewDHKEMPublicKey(pub)
}

func wrap(pub hpke.PublicKey, keyID string, dek []byte) ([]byte, error) {
	out, err := hpke.Seal(pub, hpke.HKDFSHA256(), hpke.AES256GCM(), info(keyID), dek)
	if err != nil {
		return nil, fmt.Errorf("kekhpke: seal: %w", err)
	}
	return out, nil
}

// Sealer wraps DEKs to one public key and opens none.
type Sealer struct {
	keyID string
	pub   hpke.PublicKey
}

var _ envelope.KEK = (*Sealer)(nil)

// NewSealer returns a sealer that wraps to publicKey under keyID.
func NewSealer(keyID string, publicKey hpke.PublicKey) (*Sealer, error) {
	if err := validateKeyID(keyID); err != nil {
		return nil, err
	}
	if publicKey == nil {
		return nil, errors.New("kekhpke: no public key")
	}
	return &Sealer{keyID: keyID, pub: publicKey}, nil
}

// KeyID returns the key ID it wraps under.
func (s *Sealer) KeyID() string { return s.keyID }

// Wrap seals dek to the public key.
func (s *Sealer) Wrap(_ context.Context, dek []byte) (string, []byte, error) {
	wrapped, err := wrap(s.pub, s.keyID, dek)
	return s.keyID, wrapped, err
}

// Unwrap fails with [ErrSealOnly].
func (s *Sealer) Unwrap(context.Context, string, []byte) ([]byte, error) {
	return nil, ErrSealOnly
}

// KEK holds named private keys: it wraps to the current one's public key
// and unwraps under any of them. Once [KEK.Close] was called every call
// fails with [ErrKEKClosed].
type KEK struct {
	mu      sync.RWMutex
	keys    map[string]hpke.PrivateKey
	current string
	closed  bool
}

var _ envelope.KEK = (*KEK)(nil)

// NewKEK returns a KEK with privateKey current under keyID.
func NewKEK(keyID string, privateKey hpke.PrivateKey) (*KEK, error) {
	k := &KEK{keys: map[string]hpke.PrivateKey{}}
	if err := k.AddKey(keyID, privateKey); err != nil {
		return nil, err
	}
	k.current = keyID
	return k, nil
}

// AddKey adds privateKey under keyID; it opens what it sealed and becomes
// current only through [KEK.Rotate].
func (k *KEK) AddKey(keyID string, privateKey hpke.PrivateKey) error {
	if err := validateKeyID(keyID); err != nil {
		return err
	}
	if privateKey == nil {
		return errors.New("kekhpke: no private key")
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return ErrKEKClosed
	}
	if _, ok := k.keys[keyID]; ok {
		return errors.New("kekhpke: keyID already registered")
	}
	k.keys[keyID] = privateKey
	return nil
}

// Rotate makes the key keyID current.
func (k *KEK) Rotate(keyID string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return ErrKEKClosed
	}
	if _, ok := k.keys[keyID]; !ok {
		return errors.New("kekhpke: keyID not registered")
	}
	k.current = keyID
	return nil
}

// RemoveKey removes the key keyID, which must not be current; remove a
// key only once nothing is sealed under it any more.
func (k *KEK) RemoveKey(keyID string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return ErrKEKClosed
	}
	if keyID == k.current {
		return errors.New("kekhpke: cannot remove the current keyID; rotate first")
	}
	if _, ok := k.keys[keyID]; !ok {
		return errors.New("kekhpke: keyID not registered")
	}
	delete(k.keys, keyID)
	return nil
}

// Close drops every key; it is idempotent.
func (k *KEK) Close() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.closed, k.keys, k.current = true, nil, ""
	return nil
}

// KeyID returns the current key's ID.
func (k *KEK) KeyID() string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.current
}

// Wrap seals dek to the current key's public key. The key ID it returns
// and the one bound into the wrap are read together, so a concurrent
// [KEK.Rotate] cannot part them.
func (k *KEK) Wrap(_ context.Context, dek []byte) (string, []byte, error) {
	k.mu.RLock()
	if k.closed {
		k.mu.RUnlock()
		return "", nil, ErrKEKClosed
	}
	keyID, priv := k.current, k.keys[k.current]
	k.mu.RUnlock()
	if priv == nil {
		return "", nil, errors.New("kekhpke: no current key")
	}
	wrapped, err := wrap(priv.PublicKey(), keyID, dek)
	return keyID, wrapped, err
}

// Unwrap opens wrapped under the key keyID; [ErrUnknownKeyID] when the KEK
// does not hold it.
func (k *KEK) Unwrap(_ context.Context, keyID string, wrapped []byte) ([]byte, error) {
	k.mu.RLock()
	if k.closed {
		k.mu.RUnlock()
		return nil, ErrKEKClosed
	}
	priv, ok := k.keys[keyID]
	k.mu.RUnlock()
	if !ok {
		return nil, ErrUnknownKeyID
	}
	dek, err := hpke.Open(priv, hpke.HKDFSHA256(), hpke.AES256GCM(), info(keyID), wrapped)
	if err != nil {
		return nil, errors.New("kekhpke: the wrap does not open")
	}
	return dek, nil
}

// validateKeyID admits the key IDs kekstatic admits: 1 to 255 bytes of
// ASCII letters, digits and '.', '_', ':', '/', '-'.
func validateKeyID(keyID string) error {
	if keyID == "" || len(keyID) > 255 || !utf8.ValidString(keyID) {
		return errors.New("kekhpke: keyID must be 1 to 255 bytes")
	}
	for _, r := range keyID {
		allowed := unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._:/-", r)
		if r > unicode.MaxASCII || !allowed {
			return errors.New("kekhpke: keyID must match [A-Za-z0-9._:/-]")
		}
	}
	return nil
}
