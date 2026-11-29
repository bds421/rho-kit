package saml

import (
	"crypto/x509"
	"encoding/base64"
	"time"

	"github.com/russellhaering/gosaml2/types"
)

// limits are the time checks: the clock skew allowed either way, and the
// age an IssueInstant may have.
type limits struct {
	skew, maxAge time.Duration
}

// verified is an assertion that passed every check, and when it expires.
type verified struct {
	assertion types.Assertion
	until     time.Time
}

// verify checks an encoded SAMLResponse answering requestID against cfg:
// precheck, then gosaml2's signature and confirmation checks on the one
// assertion, then the checks gosaml2 leaves to its caller or only warns
// about. Only the verified assertion is read; the Response's own
// attributes are compared, never trusted.
func verify(cfg Config, encoded, requestID string, now time.Time, l limits) (verified, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return verified{}, invalid("not base64")
	}
	signedID, err := precheck(raw)
	if err != nil {
		return verified{}, err
	}
	resp, err := validateWithAny(cfg, encoded, now)
	if err != nil {
		return verified{}, err
	}
	if len(resp.Assertions) != 1 || len(resp.EncryptedAssertions) != 0 || resp.Assertions[0].ID != signedID {
		return verified{}, invalid("exactly one assertion is required")
	}
	if resp.Destination != cfg.ACSURL {
		return verified{}, invalid("the destination is not this service provider's")
	}
	if resp.InResponseTo != requestID {
		return verified{}, invalid("the response answers another request")
	}
	if err := issuedRecently(resp.IssueInstant, now, l); err != nil {
		return verified{}, err
	}
	a := resp.Assertions[0]
	if err := checkSubject(a, cfg, requestID); err != nil {
		return verified{}, err
	}
	until, err := checkConditions(a, cfg, now, l)
	if err != nil {
		return verified{}, err
	}
	if err := issuedRecently(a.IssueInstant, now, l); err != nil {
		return verified{}, err
	}
	return verified{assertion: a, until: until}, nil
}

// validateWithAny verifies the response with one certificate at a time:
// goxmldsig refuses a signature without KeyInfo when it trusts more than
// one certificate, so a rotation (old and new certificate configured)
// would otherwise refuse such a provider. A KeyInfo certificate must still
// equal the one tried.
func validateWithAny(cfg Config, encoded string, now time.Time) (*types.Response, error) {
	for _, cert := range cfg.IdPCertificates {
		one := cfg
		one.IdPCertificates = []*x509.Certificate{cert}
		sp, err := one.serviceProvider(func() time.Time { return now })
		if err != nil {
			return nil, err
		}
		if resp, err := sp.ValidateEncodedResponse(encoded); err == nil {
			return resp, nil
		}
	}
	return nil, invalid("the signature or confirmation does not verify")
}

func issuedRecently(at, now time.Time, l limits) error {
	if at.IsZero() || at.After(now.Add(l.skew)) || now.Sub(at) > l.maxAge {
		return invalid("the IssueInstant is too old or in the future")
	}
	return nil
}

// checkSubject requires a bearer confirmation for this request at this
// ACS and a NameID of the configured format.
func checkSubject(a types.Assertion, cfg Config, requestID string) error {
	s := a.Subject
	if s == nil || s.SubjectConfirmation == nil || s.SubjectConfirmation.SubjectConfirmationData == nil {
		return invalid("the subject confirmation is missing")
	}
	data := s.SubjectConfirmation.SubjectConfirmationData
	switch {
	case s.SubjectConfirmation.Method != "urn:oasis:names:tc:SAML:2.0:cm:bearer":
		return invalid("the confirmation is not bearer")
	case data.Recipient != cfg.ACSURL:
		return invalid("the recipient is not this service provider's")
	case data.InResponseTo != requestID:
		return invalid("the assertion answers another request")
	case s.NameID == nil || s.NameID.Value == "" || len(s.NameID.Value) > 1024:
		return invalid("the NameID is missing")
	case s.NameID.Format != cfg.nameIDFormat():
		return invalid("the NameID has another format")
	}
	return nil
}

// checkConditions requires NotBefore and NotOnOrAfter around now, within
// the skew, and an audience restriction naming this service provider; it
// returns when the assertion expires.
func checkConditions(a types.Assertion, cfg Config, now time.Time, l limits) (time.Time, error) {
	c := a.Conditions
	if c == nil {
		return time.Time{}, invalid("the conditions are missing")
	}
	notBefore, err1 := time.Parse(time.RFC3339, c.NotBefore)
	notOnOrAfter, err2 := time.Parse(time.RFC3339, c.NotOnOrAfter)
	if err1 != nil || err2 != nil {
		return time.Time{}, invalid("the validity period is missing")
	}
	if now.Add(l.skew).Before(notBefore) || !now.Add(-l.skew).Before(notOnOrAfter) {
		return time.Time{}, invalid("the assertion is not valid now")
	}
	if len(c.AudienceRestrictions) == 0 {
		return time.Time{}, invalid("the audience is missing")
	}
	for _, r := range c.AudienceRestrictions {
		if !audienceNames(r, cfg.SPEntityID) {
			return time.Time{}, invalid("the audience is not this service provider")
		}
	}
	return notOnOrAfter.Add(l.skew), nil
}

func audienceNames(r types.AudienceRestriction, entityID string) bool {
	for _, a := range r.Audiences {
		if a.Value == entityID {
			return true
		}
	}
	return false
}
