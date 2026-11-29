package saml_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/auth/saml/v2"
	"github.com/bds421/rho-kit/auth/saml/v2/samltest"
)

// certFor is a certificate for pub, signed by a throwaway RSA key.
func certFor(t *testing.T, pub crypto.PublicKey) *x509.Certificate {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "key.example.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, keys.spKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func TestWeakKeysAreRefused(t *testing.T) {
	h := newHarness(t)
	weakRSA, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)
	p224, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	require.NoError(t, err)
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	for name, cert := range map[string]*x509.Certificate{
		"RSA 1024": certFor(t, &weakRSA.PublicKey), "ECDSA P-224": certFor(t, &p224.PublicKey),
	} {
		t.Run("IdP "+name, func(t *testing.T) {
			cfg := h.cfg
			cfg.IdPCertificates = []*x509.Certificate{h.idp.Cert, cert}
			_, err := saml.Metadata(cfg, h.now)
			require.ErrorIs(t, err, saml.ErrInvalidConfig)
			md := strings.Replace(string(h.idp.Metadata()), base64.StdEncoding.EncodeToString(h.idp.Cert.Raw),
				base64.StdEncoding.EncodeToString(cert.Raw), 1)
			_, err = saml.ParseIdPMetadata([]byte(md))
			assert.ErrorIs(t, err, saml.ErrInvalidMetadata)
		})
	}
	t.Run("IdP ECDSA P-256", func(t *testing.T) {
		cfg := h.cfg
		cfg.IdPCertificates = []*x509.Certificate{certFor(t, &p256.PublicKey)}
		_, err := saml.Metadata(cfg, h.now)
		assert.NoError(t, err)
	})
	t.Run("SP RSA 1024", func(t *testing.T) {
		cfg := h.cfg
		cfg.SPKey, cfg.SPCertificate = weakRSA, certFor(t, &weakRSA.PublicKey)
		_, err := saml.Metadata(cfg, h.now)
		assert.ErrorIs(t, err, saml.ErrInvalidConfig)
	})
}

// During a rotation the provider is configured with its old and its new
// certificate; an answer signed with either verifies, with or without a
// KeyInfo, and a KeyInfo naming a third certificate does not.
func TestRotationAcceptsEitherCertificate(t *testing.T) {
	old := samltest.NewIdP(t)
	keyInfo := func(edit func(info *etree.Element)) func(doc *etree.Document) {
		return func(doc *etree.Document) {
			edit(doc.Root().SelectElement("Assertion").FindElement("./Signature/KeyInfo"))
		}
	}
	foreign := samltest.NewIdP(t).Cert
	cases := map[string]struct {
		edit func(doc *etree.Document)
		ok   bool
	}{
		"with KeyInfo":    {ok: true},
		"without KeyInfo": {ok: true, edit: keyInfo(func(info *etree.Element) { info.Parent().RemoveChild(info) })},
		"foreign certificate in KeyInfo": {edit: keyInfo(func(info *etree.Element) {
			info.FindElement("./X509Data/X509Certificate").SetText(base64.StdEncoding.EncodeToString(foreign.Raw))
		})},
	}
	for name, c := range cases {
		for _, order := range []string{"new last", "new first"} {
			t.Run(name+", "+order, func(t *testing.T) {
				h := newHarness(t)
				h.cfg.IdPCertificates = []*x509.Certificate{old.Cert, h.idp.Cert}
				if order == "new first" {
					h.cfg.IdPCertificates = []*x509.Certificate{h.idp.Cert, old.Cert}
				}
				s := h.start()
				a := h.answer(s)
				a.Edit = c.edit
				_, err := h.finish(s, a)
				if c.ok {
					assert.NoError(t, err)
				} else {
					assert.ErrorIs(t, err, saml.ErrInvalidResponse)
				}
			})
		}
	}
}
