package saml

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"time"

	saml2 "github.com/russellhaering/gosaml2"
	dsig "github.com/russellhaering/goxmldsig"
)

// NameID formats.
const (
	NameIDPersistent  = "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent"
	NameIDEmail       = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
	NameIDUnspecified = "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified"
)

// signatureMethod is how the SP signs its AuthnRequests (HTTP-Redirect).
const signatureMethod = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"

// Config is one identity provider as the service provider knows it. It is
// given per sign-in, so a changed provider applies to the next one.
type Config struct {
	// IdPEntityID is the identity provider's entity ID, the Issuer its
	// responses and assertions must name.
	IdPEntityID string
	// IdPSSOURL is the provider's SingleSignOnService for HTTP-Redirect.
	IdPSSOURL string
	// IdPCertificates are the provider's signing certificates; an assertion
	// signed by any of them verifies (several cover a key rotation).
	IdPCertificates []*x509.Certificate
	// SPEntityID is the service provider's entity ID, the Audience an
	// assertion must name.
	SPEntityID string
	// ACSURL is the service provider's AssertionConsumerService (HTTP-POST),
	// the Destination and Recipient an answer must name. One per provider,
	// so one provider's answer cannot be posted to another's.
	ACSURL string
	// SPKey signs the AuthnRequests; SPCertificate is its certificate, as
	// the metadata publishes it.
	SPKey         *rsa.PrivateKey
	SPCertificate *x509.Certificate
	// NameIDFormat is the format asked for and required of the answer;
	// empty means NameIDPersistent.
	NameIDFormat string
}

// ErrInvalidConfig names a Config the flow cannot use.
var ErrInvalidConfig = errors.New("saml: invalid configuration")

func (c Config) nameIDFormat() string {
	if c.NameIDFormat == "" {
		return NameIDPersistent
	}
	return c.NameIDFormat
}

// validate checks the whole Config a sign-in needs: the identity
// provider's side and the service provider's.
func (c Config) validate() error {
	switch {
	case c.IdPEntityID == "":
		return fmt.Errorf("%w: the identity provider's entity ID is required", ErrInvalidConfig)
	case !httpsURL(c.IdPSSOURL):
		return fmt.Errorf("%w: the SSO URL must be an https URL", ErrInvalidConfig)
	case len(c.IdPCertificates) == 0:
		return fmt.Errorf("%w: the identity provider's signing certificate is required", ErrInvalidConfig)
	}
	for _, cert := range c.IdPCertificates {
		if cert == nil || !strongKey(cert.PublicKey) {
			return fmt.Errorf("%w: an identity provider certificate's key is weaker than RSA 2048 or P-256", ErrInvalidConfig)
		}
	}
	return c.validateSP()
}

// validateSP checks the service provider's side alone, what its metadata
// publishes: it is written before the identity provider is known.
func (c Config) validateSP() error {
	switch {
	case c.SPEntityID == "":
		return fmt.Errorf("%w: the service provider's entity ID is required", ErrInvalidConfig)
	case !httpsURL(c.ACSURL):
		return fmt.Errorf("%w: the ACS URL must be an https URL", ErrInvalidConfig)
	case c.SPKey == nil || c.SPCertificate == nil:
		return fmt.Errorf("%w: the service provider's key and certificate are required", ErrInvalidConfig)
	case !c.SPKey.PublicKey.Equal(c.SPCertificate.PublicKey):
		return fmt.Errorf("%w: the service provider's certificate is not its key's", ErrInvalidConfig)
	case !strongKey(&c.SPKey.PublicKey):
		return fmt.Errorf("%w: the service provider's key is weaker than RSA 2048", ErrInvalidConfig)
	}
	return nil
}

// strongKey reports whether pub is RSA of at least 2048 bits or ECDSA on
// P-256 or a larger curve; other key types are not accepted.
func strongKey(pub any) bool {
	switch k := pub.(type) {
	case *rsa.PublicKey:
		return k.N.BitLen() >= 2048
	case *ecdsa.PublicKey:
		return k.Curve != nil && k.Curve.Params().BitSize >= 256
	}
	return false
}

func httpsURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == ""
}

// serviceProvider is gosaml2's service provider for c at the clock's time.
// Signatures are never skipped and encrypted assertions are not decrypted
// (precheck refuses them before gosaml2 sees them).
func (c Config) serviceProvider(now func() time.Time) (*saml2.SAMLServiceProvider, error) {
	sp := &saml2.SAMLServiceProvider{
		IdentityProviderSSOURL:      c.IdPSSOURL,
		IdentityProviderSSOBinding:  saml2.BindingHttpRedirect,
		IdentityProviderIssuer:      c.IdPEntityID,
		AssertionConsumerServiceURL: c.ACSURL,
		ServiceProviderIssuer:       c.SPEntityID,
		AudienceURI:                 c.SPEntityID,
		SignAuthnRequests:           true,
		SignAuthnRequestsAlgorithm:  signatureMethod,
		IDPCertificateStore:         &dsig.MemoryX509CertificateStore{Roots: c.IdPCertificates},
		NameIdFormat:                c.nameIDFormat(),
		Clock:                       dsig.NewFakeClockAt(now()),
	}
	if err := sp.SetSPKeyStore(&saml2.KeyStore{Signer: crypto.Signer(c.SPKey), Cert: c.SPCertificate.Raw}); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return sp, nil
}
