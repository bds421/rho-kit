package samltest

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
)

func TestResponseIsSignedAndEditable(t *testing.T) {
	idp := NewIdP(t)
	a := idp.Answer(Request{ID: "_req", ACSURL: "https://sp.example.com/acs"}, "https://sp.example.com", time.Now())
	a.SignResponse = true
	a.Edit = func(doc *etree.Document) { doc.Root().CreateAttr("Edited", "yes") }
	raw, err := base64.StdEncoding.DecodeString(idp.Response(t, a))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if strings.Count(s, "<ds:Signature ") != 2 || !strings.Contains(s, `Edited="yes"`) || !strings.Contains(s, `InResponseTo="_req"`) {
		t.Fatalf("unexpected response: %s", s)
	}
}

func TestReadRequestRefusesAnUnsignedURL(t *testing.T) {
	idp := NewIdP(t)
	if _, err := idp.ReadRequest("https://idp.example.com/sso?SAMLRequest=x", idp.Cert); err == nil {
		t.Fatal("an unsigned request was read")
	}
}
