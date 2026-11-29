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

// precheck refuses, before any signature is checked, every document shape
// that signature wrapping (XSW) and comment truncation need: it must hold
// exactly one Assertion in the whole document, a direct child of the
// Response, signed itself by exactly one Signature whose one Reference
// names it, no encrypted assertion, no comment, directive or processing
// instruction, no ID twice, and only SHA-256 or better algorithms. gosaml2
// then verifies that one assertion; a second one anywhere (in Extensions,
// in a Signature's Object, wrapped around or beside it) is never read.
func precheck(raw []byte) error {
	doc := etree.NewDocument()
	if err := doc.ReadFromBytes(raw); err != nil {
		return invalid("not XML")
	}
	root := doc.Root()
	if root == nil || root.NamespaceURI() != nsProtocol || root.Tag != "Response" {
		return invalid("not a Response")
	}
	if err := plainTokens(doc.Child, true); err != nil {
		return err
	}
	var assertions []*etree.Element
	ids := map[string]bool{}
	var walkErr error
	walk(root, func(el *etree.Element) {
		if walkErr != nil {
			return
		}
		walkErr = checkElement(el, ids, &assertions)
	})
	if walkErr != nil {
		return walkErr
	}
	if len(assertions) != 1 {
		return invalid("exactly one assertion is required")
	}
	return signedItself(assertions[0], root)
}

func checkElement(el *etree.Element, ids map[string]bool, assertions *[]*etree.Element) error {
	if err := plainTokens(el.Child, false); err != nil {
		return err
	}
	if id := el.SelectAttrValue("ID", ""); id != "" {
		if ids[id] {
			return invalid("an ID appears twice")
		}
		ids[id] = true
	}
	switch el.NamespaceURI() {
	case nsAssertion:
		switch el.Tag {
		case "Assertion":
			*assertions = append(*assertions, el)
		case "EncryptedAssertion", "EncryptedID", "EncryptedAttribute":
			return invalid("encrypted content is not accepted")
		}
	case nsDSig:
		algorithm := el.SelectAttrValue("Algorithm", "")
		switch {
		case el.Tag == "SignatureMethod" && !slices.Contains(signatureMethods, algorithm):
			return invalid("the signature algorithm is not SHA-256 or better")
		case el.Tag == "DigestMethod" && !slices.Contains(digestMethods, algorithm):
			return invalid("the digest algorithm is not SHA-256 or better")
		}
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

func walk(el *etree.Element, fn func(*etree.Element)) {
	fn(el)
	for _, child := range el.ChildElements() {
		walk(child, fn)
	}
}

// signedItself requires the assertion to be the Response's child and to
// carry one Signature with one Reference to its own ID.
func signedItself(assertion, root *etree.Element) error {
	if assertion.Parent() != root {
		return invalid("the assertion must be the response's child")
	}
	id := assertion.SelectAttrValue("ID", "")
	signatures := dsigChildren(assertion, "Signature")
	if id == "" || len(signatures) != 1 {
		return invalid("the assertion must be signed itself")
	}
	var references []*etree.Element
	for _, info := range dsigChildren(signatures[0], "SignedInfo") {
		references = append(references, dsigChildren(info, "Reference")...)
	}
	if len(references) != 1 || references[0].SelectAttrValue("URI", "") != "#"+id {
		return invalid("the assertion's signature must name the assertion")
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
