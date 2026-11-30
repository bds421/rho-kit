package saml

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"time"

	saml2 "github.com/russellhaering/gosaml2"
	"github.com/russellhaering/gosaml2/types"
	dsigtypes "github.com/russellhaering/goxmldsig/types"
)

// metadataValidity is how long published metadata says it holds.
const metadataValidity = 7 * 24 * time.Hour

// Metadata is the service provider's metadata in cfg, for its identity
// provider to import: its entity ID, the ACS (HTTP-POST), the NameID
// format, the signing certificate, and AuthnRequestsSigned and
// WantAssertionsSigned. It offers no encryption key, as encrypted
// assertions are refused. Only the service provider's side is checked
// (SPEntityID, ACSURL, SPKey, SPCertificate): the identity provider is set
// up with this metadata, so its own fields may still be empty.
func Metadata(cfg Config, now time.Time) ([]byte, error) {
	if err := cfg.validateSP(); err != nil {
		return nil, err
	}
	ed := types.EntityDescriptor{
		ValidUntil: now.UTC().Add(metadataValidity).Truncate(time.Second),
		EntityID:   cfg.SPEntityID,
		SPSSODescriptor: &types.SPSSODescriptor{
			AuthnRequestsSigned:        true,
			WantAssertionsSigned:       true,
			ProtocolSupportEnumeration: nsProtocol,
			KeyDescriptors: []types.KeyDescriptor{{
				Use: "signing",
				KeyInfo: dsigtypes.KeyInfo{X509Data: dsigtypes.X509Data{X509Certificates: []dsigtypes.X509Certificate{
					{Data: base64.StdEncoding.EncodeToString(cfg.SPCertificate.Raw)},
				}}},
			}},
			NameIDFormats: []string{cfg.nameIDFormat()},
			AssertionConsumerServices: []types.IndexedEndpoint{
				{Binding: saml2.BindingHttpPost, Location: cfg.ACSURL, Index: 1},
			},
		},
	}
	out, err := xml.MarshalIndent(ed, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("saml: encode the metadata: %w", err)
	}
	return append([]byte(xml.Header), out...), nil
}

// IdPMetadata is what an identity provider's metadata gives a Config.
type IdPMetadata struct {
	EntityID string
	// SSOURL is the SingleSignOnService for HTTP-Redirect.
	SSOURL       string
	Certificates []*x509.Certificate
}

// ErrInvalidMetadata names metadata that is not one identity provider's
// with an HTTP-Redirect SSO service and a signing certificate.
var ErrInvalidMetadata = errors.New("saml: invalid identity provider metadata")

// ParseIdPMetadata reads one identity provider's EntityDescriptor. An
// EntitiesDescriptor (a federation's list) is refused: the caller names
// the one provider it trusts. It checks neither a metadata signature nor
// validUntil, so the metadata MUST come over a trusted channel: pasted by
// an administrator or fetched over verified https from the provider's own
// host. Whoever controls the metadata controls the trusted certificates.
func ParseIdPMetadata(data []byte) (IdPMetadata, error) {
	var ed types.EntityDescriptor
	if err := xml.Unmarshal(data, &ed); err != nil {
		return IdPMetadata{}, fmt.Errorf("%w: not one EntityDescriptor", ErrInvalidMetadata)
	}
	idp := ed.IDPSSODescriptor
	if ed.EntityID == "" || idp == nil {
		return IdPMetadata{}, fmt.Errorf("%w: no identity provider", ErrInvalidMetadata)
	}
	md := IdPMetadata{EntityID: ed.EntityID}
	for _, s := range idp.SingleSignOnServices {
		if s.Binding == saml2.BindingHttpRedirect && httpsURL(s.Location) {
			md.SSOURL = s.Location
			break
		}
	}
	certs, err := signingCertificates(idp.KeyDescriptors)
	if err != nil {
		return IdPMetadata{}, err
	}
	md.Certificates = certs
	if md.SSOURL == "" || len(md.Certificates) == 0 {
		return IdPMetadata{}, fmt.Errorf("%w: an https HTTP-Redirect SSO service and a signing certificate are required", ErrInvalidMetadata)
	}
	return md, nil
}

// signingCertificates are the certificates of the key descriptors for
// signing (a descriptor without use is for both).
func signingCertificates(descriptors []types.KeyDescriptor) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for _, kd := range descriptors {
		if kd.Use != "" && kd.Use != "signing" {
			continue
		}
		for _, c := range kd.KeyInfo.X509Data.X509Certificates {
			der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(c.Data), ""))
			if err != nil {
				return nil, fmt.Errorf("%w: a certificate is not base64", ErrInvalidMetadata)
			}
			cert, err := x509.ParseCertificate(der)
			if err != nil {
				return nil, fmt.Errorf("%w: a certificate does not parse", ErrInvalidMetadata)
			}
			if !strongKey(cert.PublicKey) {
				return nil, fmt.Errorf("%w: a certificate's key is weaker than RSA 2048 or P-256", ErrInvalidMetadata)
			}
			certs = append(certs, cert)
		}
	}
	return certs, nil
}
