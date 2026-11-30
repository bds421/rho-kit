package saml_test

import (
	"crypto/x509"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/auth/saml/v2"
)

func TestMetadataPublishesTheSigningKeyOnly(t *testing.T) {
	h := newHarness(t)
	md, err := saml.Metadata(h.cfg, h.now)
	require.NoError(t, err)
	s := string(md)
	for _, want := range []string{
		`entityID="` + spEntityID + `"`, `AuthnRequestsSigned="true"`, `WantAssertionsSigned="true"`,
		`use="signing"`, `Location="` + acsURL + `"`, saml.NameIDPersistent,
		"urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST",
	} {
		assert.Contains(t, s, want)
	}
	assert.NotContains(t, s, "encryption")
}

func TestParseIdPMetadata(t *testing.T) {
	h := newHarness(t)
	md, err := saml.ParseIdPMetadata(h.idp.Metadata())
	require.NoError(t, err)
	assert.Equal(t, h.idp.EntityID, md.EntityID)
	assert.Equal(t, h.idp.SSOURL, md.SSOURL)
	require.Len(t, md.Certificates, 1)
	assert.True(t, md.Certificates[0].Equal(h.idp.Cert))

	for name, data := range map[string]string{
		"federation list":   `<md:EntitiesDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata"/>`,
		"no SSO over https": strings.Replace(string(h.idp.Metadata()), "https://idp.example.com/sso", "http://idp.example.com/sso", 1),
		"no certificate":    strings.Replace(string(h.idp.Metadata()), `use="signing"`, `use="encryption"`, 1),
		"not XML":           "<",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := saml.ParseIdPMetadata([]byte(data))
			assert.ErrorIs(t, err, saml.ErrInvalidMetadata)
		})
	}
}

func TestConfigIsValidated(t *testing.T) {
	h := newHarness(t)
	idpSide := map[string]func(c *saml.Config){
		"no IdP entity ID":   func(c *saml.Config) { c.IdPEntityID = "" },
		"http SSO URL":       func(c *saml.Config) { c.IdPSSOURL = "http://idp.example.com/sso" },
		"no IdP certificate": func(c *saml.Config) { c.IdPCertificates = nil },
		"nil IdP certificate": func(c *saml.Config) {
			c.IdPCertificates = []*x509.Certificate{nil}
		},
	}
	spSide := map[string]func(c *saml.Config){
		"no SP entity ID":            func(c *saml.Config) { c.SPEntityID = "" },
		"http ACS URL":               func(c *saml.Config) { c.ACSURL = "http://sp.example.com/acs" },
		"no SP key":                  func(c *saml.Config) { c.SPKey = nil },
		"no SP certificate":          func(c *saml.Config) { c.SPCertificate = nil },
		"certificate of another key": func(c *saml.Config) { c.SPCertificate = h.idp.Cert },
	}
	for name, change := range idpSide {
		t.Run("sign-in/"+name, func(t *testing.T) {
			cfg := h.cfg
			change(&cfg)
			assert.ErrorIs(t, h.startWith(cfg), saml.ErrInvalidConfig)
			_, err := saml.Metadata(cfg, h.now)
			assert.NoError(t, err, "the metadata names the service provider only")
		})
	}
	for name, change := range spSide {
		t.Run("both/"+name, func(t *testing.T) {
			cfg := h.cfg
			change(&cfg)
			assert.ErrorIs(t, h.startWith(cfg), saml.ErrInvalidConfig)
			_, err := saml.Metadata(cfg, h.now)
			assert.ErrorIs(t, err, saml.ErrInvalidConfig)
		})
	}
}

// A service provider publishes its metadata before its identity provider
// exists: the identity provider is set up with it.
func TestMetadataBeforeTheIdentityProvider(t *testing.T) {
	h := newHarness(t)
	md, err := saml.Metadata(saml.Config{
		SPEntityID: spEntityID, ACSURL: acsURL, SPKey: h.cfg.SPKey, SPCertificate: h.cfg.SPCertificate,
	}, h.now)
	require.NoError(t, err)
	assert.Contains(t, string(md), `entityID="`+spEntityID+`"`)
	assert.Contains(t, string(md), `Location="`+acsURL+`"`)
}
