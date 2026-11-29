package saml_test

import (
	"encoding/base64"
	"testing"

	"github.com/beevik/etree"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/auth/saml/v2"
)

// signedAssertion is the Response's one assertion.
func signedAssertion(doc *etree.Document) *etree.Element {
	return doc.Root().SelectElement("Assertion")
}

// evil is a copy of the signed assertion naming another subject, under
// its own ID; withSignature keeps the original's (now wrong) Signature.
func evil(orig *etree.Element, withSignature bool) *etree.Element {
	e := orig.Copy()
	e.CreateAttr("ID", "_evil")
	e.FindElement("./Subject/NameID").SetText("admin")
	if sig := e.SelectElement("Signature"); sig != nil && !withSignature {
		e.RemoveChild(sig)
	}
	return e
}

func object(sig *etree.Element, content *etree.Element) {
	sig.CreateElement("ds:Object").AddChild(content)
}

// The eight signature wrapping attacks after Somorovsky et al., "On
// Breaking SAML" (2012): XSW 1 and 2 wrap a signed Response, 3 to 8 a
// signed Assertion. Each moves the signed original where the verifier
// still finds it and puts an evil assertion where the application reads.
var xsw = map[string]func(doc *etree.Document){
	"XSW1": func(doc *etree.Document) {
		root := doc.Root()
		orig := root.Copy()
		a := signedAssertion(doc)
		root.InsertChildAt(a.Index(), evil(a, false))
		root.RemoveChild(a)
		object(root.SelectElement("Signature"), orig)
	},
	"XSW2": func(doc *etree.Document) {
		root := doc.Root()
		orig := root.Copy()
		a := signedAssertion(doc)
		root.InsertChildAt(a.Index(), evil(a, false))
		root.RemoveChild(a)
		sig := root.SelectElement("Signature")
		root.InsertChildAt(sig.Index(), orig)
	},
	"XSW3": func(doc *etree.Document) {
		a := signedAssertion(doc)
		doc.Root().InsertChildAt(a.Index(), evil(a, false))
	},
	"XSW4": func(doc *etree.Document) {
		root := doc.Root()
		a := signedAssertion(doc)
		e := evil(a, false)
		root.InsertChildAt(a.Index(), e)
		root.RemoveChild(a)
		e.AddChild(a)
	},
	"XSW5": func(doc *etree.Document) {
		root := doc.Root()
		a := signedAssertion(doc)
		e := evil(a, true)
		root.InsertChildAt(a.Index(), e)
		root.RemoveChild(a)
		a.RemoveChild(a.SelectElement("Signature"))
		root.AddChild(a)
	},
	"XSW6": func(doc *etree.Document) {
		root := doc.Root()
		a := signedAssertion(doc)
		e := evil(a, true)
		root.InsertChildAt(a.Index(), e)
		root.RemoveChild(a)
		object(e.SelectElement("Signature"), a)
	},
	"XSW7": func(doc *etree.Document) {
		root := doc.Root()
		a := signedAssertion(doc)
		root.InsertChildAt(a.Index(), evil(a, false))
		root.RemoveChild(a)
		ext := etree.NewElement("samlp:Extensions")
		ext.AddChild(a)
		root.InsertChildAt(root.SelectElement("Status").Index(), ext)
	},
	"XSW8": func(doc *etree.Document) {
		root := doc.Root()
		a := signedAssertion(doc)
		e := evil(a, true)
		root.InsertChildAt(a.Index(), e)
		root.RemoveChild(a)
		a.RemoveChild(a.SelectElement("Signature"))
		object(e.SelectElement("Signature"), a)
	},
}

func TestFinishRefusesSignatureWrapping(t *testing.T) {
	for name, wrap := range xsw {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			s := h.start()
			a := h.answer(s)
			a.SignResponse = name == "XSW1" || name == "XSW2"
			a.Edit = wrap
			res, err := h.finish(s, a)
			require.ErrorIs(t, err, saml.ErrInvalidResponse)
			assert.Empty(t, res.NameID)
		})
	}
}

// malformed are documents with one signed assertion that precheck refuses.
var malformed = map[string]func(doc *etree.Document){
	"two assertions": func(doc *etree.Document) {
		a := signedAssertion(doc).Copy()
		a.CreateAttr("ID", "_second")
		doc.Root().AddChild(a)
	},
	"assertion outside the response's children": func(doc *etree.Document) {
		root := doc.Root()
		a := signedAssertion(doc)
		root.RemoveChild(a)
		ext := etree.NewElement("samlp:Extensions")
		ext.AddChild(a)
		root.InsertChildAt(root.SelectElement("Status").Index(), ext)
	},
	"comment in NameID": func(doc *etree.Document) {
		// "user-1" verifies, and a truncating reader would see "user".
		n := signedAssertion(doc).FindElement("./Subject/NameID")
		n.SetText("user")
		n.CreateComment("x")
		n.CreateText("-1")
	},
	"processing instruction": func(doc *etree.Document) {
		signedAssertion(doc).CreateProcInst("evil", "x")
	},
	"signature naming another element": func(doc *etree.Document) {
		ref := signedAssertion(doc).FindElement("./Signature/SignedInfo/Reference")
		ref.CreateAttr("URI", "#"+doc.Root().SelectAttrValue("ID", ""))
	},
	"duplicate ID": func(doc *etree.Document) {
		doc.Root().CreateAttr("ID", signedAssertion(doc).SelectAttrValue("ID", ""))
	},
	"PKCS#1 v1.5 encrypted assertion": func(doc *etree.Document) {
		root := doc.Root()
		a := signedAssertion(doc)
		enc := etree.NewElement("saml:EncryptedAssertion")
		data := enc.CreateElement("xenc:EncryptedData")
		data.CreateAttr("xmlns:xenc", "http://www.w3.org/2001/04/xmlenc#")
		data.CreateElement("xenc:EncryptionMethod").CreateAttr("Algorithm", "http://www.w3.org/2001/04/xmlenc#rsa-1_5")
		root.InsertChildAt(a.Index(), enc)
		root.RemoveChild(a)
	},
	"empty Reference URI": func(doc *etree.Document) {
		signedAssertion(doc).FindElement("./Signature/SignedInfo/Reference").CreateAttr("URI", "")
	},
	"two signatures": func(doc *etree.Document) {
		a := signedAssertion(doc)
		a.AddChild(a.SelectElement("Signature").Copy())
	},
	"nested signature": func(doc *etree.Document) {
		a := signedAssertion(doc)
		a.SelectElement("Subject").AddChild(a.SelectElement("Signature").Copy())
	},
	"HMAC signature method": func(doc *etree.Document) {
		signedAssertion(doc).FindElement("./Signature/SignedInfo/SignatureMethod").
			CreateAttr("Algorithm", "http://www.w3.org/2001/04/xmldsig-more#hmac-sha256")
	},
	"other transforms": func(doc *etree.Document) {
		ts := signedAssertion(doc).FindElement("./Signature/SignedInfo/Reference/Transforms")
		ts.RemoveChild(ts.ChildElements()[1])
	},
	"prefixed ID": func(doc *etree.Document) {
		a := signedAssertion(doc)
		a.CreateAttr("xmlns:x", "urn:example")
		a.CreateAttr("x:ID", "_other")
	},
	"deep nesting": func(doc *etree.Document) {
		root := doc.Root()
		el := etree.NewElement("samlp:Extensions")
		root.InsertChildAt(root.SelectElement("Status").Index(), el)
		for range 40 {
			el = el.CreateElement("x")
		}
	},
	"not a Response": func(doc *etree.Document) {
		doc.SetRoot(signedAssertion(doc).Copy())
	},
}

func TestFinishRefusesMalformedDocuments(t *testing.T) {
	for name, edit := range malformed {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			s := h.start()
			a := h.answer(s)
			a.Edit = edit
			_, err := h.finish(s, a)
			assert.ErrorIs(t, err, saml.ErrInvalidResponse)
		})
	}
}

func TestFinishRefusesADoctype(t *testing.T) {
	h := newHarness(t)
	s := h.start()
	raw, err := base64.StdEncoding.DecodeString(h.idp.Response(t, h.answer(s)))
	require.NoError(t, err)
	doctype := `<!DOCTYPE r [<!ENTITY e "x">]>`
	_, err = h.post("/saml/acs/p1", s.req.RelayState, base64.StdEncoding.EncodeToString(append([]byte(doctype), raw...)), s.cookie)
	assert.ErrorIs(t, err, saml.ErrInvalidResponse)
}
