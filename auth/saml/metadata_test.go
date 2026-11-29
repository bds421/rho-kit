package saml_test

import (
	"strings"
	"testing"
	"time"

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
	for name, change := range map[string]func(c *saml.Config){
		"no IdP entity ID":           func(c *saml.Config) { c.IdPEntityID = "" },
		"http SSO URL":               func(c *saml.Config) { c.IdPSSOURL = "http://idp.example.com/sso" },
		"http ACS URL":               func(c *saml.Config) { c.ACSURL = "http://sp.example.com/acs" },
		"no IdP certificate":         func(c *saml.Config) { c.IdPCertificates = nil },
		"no SP key":                  func(c *saml.Config) { c.SPKey = nil },
		"certificate of another key": func(c *saml.Config) { c.SPCertificate = h.idp.Cert },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := h.cfg
			change(&cfg)
			_, err := saml.Metadata(cfg, time.Now())
			assert.ErrorIs(t, err, saml.ErrInvalidConfig)
		})
	}
}
