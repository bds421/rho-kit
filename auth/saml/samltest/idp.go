// Package samltest is a local SAML 2.0 identity provider for tests of
// service providers built on auth/saml: it reads and checks their
// signed AuthnRequests (HTTP-Redirect) and writes signed Responses as a
// test tells it to, including the malformed and malicious ones a service
// provider must refuse. It holds no real accounts and needs no network.
package samltest

import (
	"bytes"
	"compress/flate"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/beevik/etree"
	dsig "github.com/russellhaering/goxmldsig"
)

// KeyPair returns a new RSA key and a self-signed certificate for it,
// valid from an hour ago for a day.
func KeyPair(t testing.TB, name string) (*rsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("samltest: generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("samltest: create certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("samltest: parse certificate: %v", err)
	}
	return key, cert
}

// IdP is a local identity provider.
type IdP struct {
	EntityID string
	SSOURL   string
	Key      *rsa.PrivateKey
	Cert     *x509.Certificate
}

// NewIdP returns an identity provider with entity ID
// https://idp.example.com/metadata, SSO URL https://idp.example.com/sso
// and a new signing key.
func NewIdP(t testing.TB) *IdP {
	t.Helper()
	key, cert := KeyPair(t, "idp.example.com")
	return &IdP{EntityID: "https://idp.example.com/metadata", SSOURL: "https://idp.example.com/sso", Key: key, Cert: cert}
}

// Request is an AuthnRequest as the identity provider received it.
type Request struct {
	ID, Issuer, ACSURL, NameIDFormat, RelayState string
	// ForceAuthn is the request's ForceAuthn attribute.
	ForceAuthn bool
}

// ReadRequest reads the AuthnRequest in target, the URL a service
// provider sent the browser to, and checks its HTTP-Redirect signature
// (RSA-SHA256) against spCert.
func (i *IdP) ReadRequest(target string, spCert *x509.Certificate) (Request, error) {
	u, err := url.Parse(target)
	if err != nil {
		return Request{}, err
	}
	q := u.Query()
	if q.Get("SigAlg") != "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256" {
		return Request{}, errors.New("samltest: the request is not signed with RSA-SHA256")
	}
	signed := "SAMLRequest=" + url.QueryEscape(q.Get("SAMLRequest"))
	if q.Has("RelayState") {
		signed += "&RelayState=" + url.QueryEscape(q.Get("RelayState"))
	}
	signed += "&SigAlg=" + url.QueryEscape(q.Get("SigAlg"))
	sig, err := base64.StdEncoding.DecodeString(q.Get("Signature"))
	if err != nil {
		return Request{}, err
	}
	sum := sha256.Sum256([]byte(signed))
	pub, ok := spCert.PublicKey.(*rsa.PublicKey)
	if !ok || rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig) != nil {
		return Request{}, errors.New("samltest: the request's signature does not verify")
	}
	deflated, err := base64.StdEncoding.DecodeString(q.Get("SAMLRequest"))
	if err != nil {
		return Request{}, err
	}
	raw, err := io.ReadAll(flate.NewReader(bytes.NewReader(deflated)))
	if err != nil {
		return Request{}, err
	}
	doc := etree.NewDocument()
	if err := doc.ReadFromBytes(raw); err != nil {
		return Request{}, err
	}
	root := doc.Root()
	r := Request{ID: root.SelectAttrValue("ID", ""), ACSURL: root.SelectAttrValue("AssertionConsumerServiceURL", ""), RelayState: q.Get("RelayState")}
	if issuer := root.SelectElement("Issuer"); issuer != nil {
		r.Issuer = issuer.Text()
	}
	r.ForceAuthn = root.SelectAttrValue("ForceAuthn", "") == "true"
	if policy := root.SelectElement("NameIDPolicy"); policy != nil {
		r.NameIDFormat = policy.SelectAttrValue("Format", "")
	}
	return r, nil
}

// Answer is what a Response says. Answer fills it for a request; a test
// changes fields to make it wrong.
type Answer struct {
	Issuer, AssertionIssuer                string
	InResponseTo, ConfirmationInResponseTo string
	Destination, Recipient, Audience       string
	NameID, NameIDFormat, SessionIndex     string
	ResponseID, AssertionID                string
	IssueInstant, NotBefore, NotOnOrAfter  time.Time
	// AuthnInstant is when the user signed in; zero means IssueInstant.
	AuthnInstant time.Time
	Attributes   map[string][]string
	// SignAssertion and SignResponse choose what is signed.
	SignAssertion, SignResponse bool
	// SHA1 signs with RSA-SHA1 and SHA-1 digests.
	SHA1 bool
	// Status is the StatusCode; empty means Success.
	Status string
	// Unsigned changes the assertion before it is signed (a wrong but
	// validly signed answer); Edit changes the document after it was
	// signed (signature wrapping).
	Unsigned func(assertion *etree.Element)
	Edit     func(doc *etree.Document)
}

// Answer is a correct answer to r at now for the audience audience: the
// assertion signed, NameID persistent, valid for five minutes.
func (i *IdP) Answer(r Request, audience string, now time.Time) Answer {
	return Answer{
		Issuer: i.EntityID, AssertionIssuer: i.EntityID, InResponseTo: r.ID, ConfirmationInResponseTo: r.ID,
		Destination: r.ACSURL, Recipient: r.ACSURL, Audience: audience,
		NameID: "user-1", NameIDFormat: "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent", SessionIndex: "session-1",
		ResponseID: "_r" + rand.Text(), AssertionID: "_a" + rand.Text(),
		IssueInstant: now, NotBefore: now.Add(-time.Minute), NotOnOrAfter: now.Add(5 * time.Minute),
		Attributes:    map[string][]string{"email": {"user@example.com"}, "displayName": {"Test User"}},
		SignAssertion: true,
	}
}

// Response is a's Response, base64 as the HTTP-POST binding sends it.
func (i *IdP) Response(t testing.TB, a Answer) string {
	t.Helper()
	assertion := i.assertion(a)
	if a.Unsigned != nil {
		a.Unsigned(assertion)
	}
	if a.SignAssertion {
		assertion = i.sign(t, assertion, a.SHA1)
	}
	resp := etree.NewElement("samlp:Response")
	resp.CreateAttr("xmlns:samlp", "urn:oasis:names:tc:SAML:2.0:protocol")
	resp.CreateAttr("xmlns:saml", "urn:oasis:names:tc:SAML:2.0:assertion")
	resp.CreateAttr("ID", a.ResponseID)
	resp.CreateAttr("Version", "2.0")
	resp.CreateAttr("IssueInstant", stamp(a.IssueInstant))
	resp.CreateAttr("Destination", a.Destination)
	if a.InResponseTo != "" {
		resp.CreateAttr("InResponseTo", a.InResponseTo)
	}
	resp.CreateElement("saml:Issuer").SetText(a.Issuer)
	status := a.Status
	if status == "" {
		status = "urn:oasis:names:tc:SAML:2.0:status:Success"
	}
	resp.CreateElement("samlp:Status").CreateElement("samlp:StatusCode").CreateAttr("Value", status)
	resp.AddChild(assertion)
	if a.SignResponse {
		resp = i.sign(t, resp, a.SHA1)
	}
	doc := etree.NewDocument()
	doc.SetRoot(resp)
	if a.Edit != nil {
		a.Edit(doc)
	}
	out, err := doc.WriteToBytes()
	if err != nil {
		t.Fatalf("samltest: write the response: %v", err)
	}
	return base64.StdEncoding.EncodeToString(out)
}

func (i *IdP) assertion(a Answer) *etree.Element {
	as := etree.NewElement("saml:Assertion")
	as.CreateAttr("xmlns:saml", "urn:oasis:names:tc:SAML:2.0:assertion")
	as.CreateAttr("ID", a.AssertionID)
	as.CreateAttr("Version", "2.0")
	as.CreateAttr("IssueInstant", stamp(a.IssueInstant))
	as.CreateElement("saml:Issuer").SetText(a.AssertionIssuer)
	subject := as.CreateElement("saml:Subject")
	nameID := subject.CreateElement("saml:NameID")
	nameID.CreateAttr("Format", a.NameIDFormat)
	nameID.SetText(a.NameID)
	confirmation := subject.CreateElement("saml:SubjectConfirmation")
	confirmation.CreateAttr("Method", "urn:oasis:names:tc:SAML:2.0:cm:bearer")
	data := confirmation.CreateElement("saml:SubjectConfirmationData")
	if a.ConfirmationInResponseTo != "" {
		data.CreateAttr("InResponseTo", a.ConfirmationInResponseTo)
	}
	data.CreateAttr("NotOnOrAfter", stamp(a.NotOnOrAfter))
	data.CreateAttr("Recipient", a.Recipient)
	conditions := as.CreateElement("saml:Conditions")
	conditions.CreateAttr("NotBefore", stamp(a.NotBefore))
	conditions.CreateAttr("NotOnOrAfter", stamp(a.NotOnOrAfter))
	conditions.CreateElement("saml:AudienceRestriction").CreateElement("saml:Audience").SetText(a.Audience)
	authn := as.CreateElement("saml:AuthnStatement")
	authnInstant := a.AuthnInstant
	if authnInstant.IsZero() {
		authnInstant = a.IssueInstant
	}
	authn.CreateAttr("AuthnInstant", stamp(authnInstant))
	authn.CreateAttr("SessionIndex", a.SessionIndex)
	authn.CreateElement("saml:AuthnContext").CreateElement("saml:AuthnContextClassRef").
		SetText("urn:oasis:names:tc:SAML:2.0:ac:classes:PasswordProtectedTransport")
	if len(a.Attributes) > 0 {
		statement := as.CreateElement("saml:AttributeStatement")
		for name, values := range a.Attributes {
			attr := statement.CreateElement("saml:Attribute")
			attr.CreateAttr("Name", name)
			for _, v := range values {
				attr.CreateElement("saml:AttributeValue").SetText(v)
			}
		}
	}
	return as
}

// sign signs el enveloped, the Signature right after its Issuer, as the
// SAML schema places it.
func (i *IdP) sign(t testing.TB, el *etree.Element, sha1 bool) *etree.Element {
	t.Helper()
	ctx, err := dsig.NewSigningContext(i.Key, [][]byte{i.Cert.Raw})
	if err != nil {
		t.Fatalf("samltest: signing context: %v", err)
	}
	ctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	method := "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"
	if sha1 {
		method, ctx.Hash = "http://www.w3.org/2000/09/xmldsig#rsa-sha1", crypto.SHA1
	}
	if err := ctx.SetSignatureMethod(method); err != nil {
		t.Fatalf("samltest: signature method: %v", err)
	}
	signed, err := ctx.SignEnveloped(el)
	if err != nil {
		t.Fatalf("samltest: sign: %v", err)
	}
	// SignEnveloped appends the Signature; move it after the Issuer.
	sig := signed.Child[len(signed.Child)-1]
	rest := signed.Child[1 : len(signed.Child)-1]
	signed.Child = append([]etree.Token{signed.Child[0], sig}, rest...)
	return signed
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// Metadata is the identity provider's metadata: its entity ID, its SSO
// URL for HTTP-Redirect and its signing certificate.
func (i *IdP) Metadata() []byte {
	return fmt.Appendf(nil, `<?xml version="1.0"?>
<md:EntityDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata" entityID="%s">
  <md:IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">
    <md:KeyDescriptor use="signing"><ds:KeyInfo xmlns:ds="http://www.w3.org/2000/09/xmldsig#"><ds:X509Data><ds:X509Certificate>%s</ds:X509Certificate></ds:X509Data></ds:KeyInfo></md:KeyDescriptor>
    <md:SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="%s"/>
  </md:IDPSSODescriptor>
</md:EntityDescriptor>`, i.EntityID, base64.StdEncoding.EncodeToString(i.Cert.Raw), i.SSOURL)
}
