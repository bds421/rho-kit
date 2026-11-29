package saml

import (
	"errors"
	"fmt"
	"slices"

	"github.com/beevik/etree"
)

// The namespaces the checks match elements by.
const (
	nsProtocol  = "urn:oasis:names:tc:SAML:2.0:protocol"
	nsAssertion = "urn:oasis:names:tc:SAML:2.0:assertion"
	nsDSig      = "http://www.w3.org/2000/09/xmldsig#"
)

// The signature and digest algorithms an assertion may be signed with:
// SHA-256 or better. SHA-1 is refused.
var (
	signatureMethods = []string{
		"http://www.w3.org/2001/04/xmldsig-more#rsa-sha256",
		"http://www.w3.org/2001/04/xmldsig-more#rsa-sha384",
		"http://www.w3.org/2001/04/xmldsig-more#rsa-sha512",
		"http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha256",
		"http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha384",
		"http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha512",
	}
	digestMethods = []string{
		"http://www.w3.org/2001/04/xmlenc#sha256",
		"http://www.w3.org/2001/04/xmldsig-more#sha384",
		"http://www.w3.org/2001/04/xmlenc#sha512",
	}
)

// ErrInvalidResponse names an answer that does not verify or does not
// meet a check; the wrapped text says which, naming no value of it.
var ErrInvalidResponse = errors.New("saml: invalid response")

func invalid(reason string) error { return fmt.Errorf("%w: %s", ErrInvalidResponse, reason) }

// The transforms a signed element may name: enveloped signature, then
// exclusive canonicalization, as SAML profiles them.
var transforms = []string{
	"http://www.w3.org/2000/09/xmldsig#enveloped-signature",
	"http://www.w3.org/2001/10/xml-exc-c14n#",
}

// maxDepth bounds element nesting; a SAML Response needs about ten levels.
const maxDepth = 32

// precheck refuses, before any signature is checked, every document shape
// that signature wrapping (XSW) and comment truncation need, and returns
// the signed assertion's ID. The document must hold exactly one Assertion,
// a direct child of the Response, signed itself; a Signature may stand
// only as the Assertion's or the Response's child, at most one each, with
// one Reference to its parent's ID and only enveloped-signature plus
// exclusive c14n as transforms. No ds:Object, encrypted element, comment,
// directive or processing instruction, no ID twice or with a prefix, only
// SHA-256 or better, and at most maxDepth levels. gosaml2 then verifies
// that one assertion; a second one anywhere is never read.
func precheck(raw []byte) (string, error) {
	doc := etree.NewDocument()
	if err := doc.ReadFromBytes(raw); err != nil {
		return "", invalid("not XML")
	}
	root := doc.Root()
	if root == nil || root.NamespaceURI() != nsProtocol || root.Tag != "Response" {
		return "", invalid("not a Response")
	}
	if err := plainTokens(doc.Child, true); err != nil {
		return "", err
	}
	w := walker{root: root, ids: map[string]bool{}}
	if err := w.walk(root, 0); err != nil {
		return "", err
	}
	if len(w.assertions) != 1 {
		return "", invalid("exactly one assertion is required")
	}
	a := w.assertions[0]
	if a.Parent() != root {
		return "", invalid("the assertion must be the response's child")
	}
	if len(dsigChildren(a, "Signature")) != 1 {
		return "", invalid("the assertion must be signed itself")
	}
	return a.SelectAttrValue("ID", ""), nil
}

type walker struct {
	root       *etree.Element
	ids        map[string]bool
	assertions []*etree.Element
}

func (w *walker) walk(el *etree.Element, depth int) error {
	if depth > maxDepth {
		return invalid("the document is nested too deeply")
	}
	if err := w.check(el); err != nil {
		return err
	}
	for _, child := range el.ChildElements() {
		if err := w.walk(child, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (w *walker) check(el *etree.Element) error {
	if err := plainTokens(el.Child, false); err != nil {
		return err
	}
	if err := w.checkIDs(el); err != nil {
		return err
	}
	switch el.NamespaceURI() {
	case nsAssertion:
		switch el.Tag {
		case "Assertion":
			w.assertions = append(w.assertions, el)
		case "EncryptedAssertion", "EncryptedID", "EncryptedAttribute":
			return invalid("encrypted content is not accepted")
		}
	case nsDSig:
		return w.checkDSig(el)
	}
	return nil
}

func (w *walker) checkIDs(el *etree.Element) error {
	for _, attr := range el.Attr {
		if attr.Key != "ID" {
			continue
		}
		if attr.Space != "" {
			return invalid("an ID attribute has a prefix")
		}
		if w.ids[attr.Value] {
			return invalid("an ID appears twice")
		}
		w.ids[attr.Value] = true
	}
	return nil
}

func (w *walker) checkDSig(el *etree.Element) error {
	algorithm := el.SelectAttrValue("Algorithm", "")
	switch el.Tag {
	case "Signature":
		return checkSignature(el, w.root)
	case "Object":
		return invalid("a signature object is not accepted")
	case "SignatureMethod":
		if !slices.Contains(signatureMethods, algorithm) {
			return invalid("the signature algorithm is not SHA-256 or better")
		}
	case "DigestMethod":
		if !slices.Contains(digestMethods, algorithm) {
			return invalid("the digest algorithm is not SHA-256 or better")
		}
	case "Transforms":
		var got []string
		for _, t := range dsigChildren(el, "Transform") {
			got = append(got, t.SelectAttrValue("Algorithm", ""))
		}
		if len(el.ChildElements()) != len(got) || !slices.Equal(got, transforms) {
			return invalid("the transforms are not enveloped signature and exclusive c14n")
		}
	}
	return nil
}

// checkSignature requires a Signature to be the Response's child or its
// Assertion's, the only one there, with one Reference to its parent's ID.
func checkSignature(sig, root *etree.Element) error {
	parent := sig.Parent()
	assertionOfRoot := parent != nil && parent.Parent() == root &&
		parent.NamespaceURI() == nsAssertion && parent.Tag == "Assertion"
	if parent != root && !assertionOfRoot {
		return invalid("a signature stands where none is expected")
	}
	if len(dsigChildren(parent, "Signature")) != 1 {
		return invalid("an element carries more than one signature")
	}
	id := parent.SelectAttrValue("ID", "")
	var references []*etree.Element
	for _, info := range dsigChildren(sig, "SignedInfo") {
		references = append(references, dsigChildren(info, "Reference")...)
	}
	if id == "" || len(references) != 1 || references[0].SelectAttrValue("URI", "") != "#"+id {
		return invalid("a signature must name the element it signs")
	}
	return nil
}

// plainTokens refuses comments, directives and processing instructions; at
// the document's top only the XML declaration may stand.
func plainTokens(tokens []etree.Token, top bool) error {
	for _, t := range tokens {
		switch t := t.(type) {
		case *etree.Comment:
			return invalid("comments are not accepted")
		case *etree.Directive:
			return invalid("directives are not accepted")
		case *etree.ProcInst:
			if !top || t.Target != "xml" {
				return invalid("processing instructions are not accepted")
			}
		}
	}
	return nil
}

func dsigChildren(el *etree.Element, tag string) []*etree.Element {
	var out []*etree.Element
	for _, child := range el.ChildElements() {
		if child.NamespaceURI() == nsDSig && child.Tag == tag {
			out = append(out, child)
		}
	}
	return out
}
