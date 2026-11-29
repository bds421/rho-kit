package saml

import (
	"encoding/base64"
	"testing"
	"time"

	"github.com/bds421/rho-kit/auth/saml/v2/samltest"
)

// FuzzPrecheck: precheck never panics, and whatever it accepts names one
// assertion ID.
func FuzzPrecheck(f *testing.F) {
	idp := samltest.NewIdP(f)
	a := idp.Answer(samltest.Request{ID: "_req", ACSURL: "https://sp.example.com/acs"}, "https://sp.example.com", time.Now())
	a.SignResponse = true
	raw, err := base64.StdEncoding.DecodeString(idp.Response(f, a))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(raw)
	f.Add([]byte(`<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol"/>`))
	f.Fuzz(func(t *testing.T, data []byte) {
		id, err := precheck(data)
		if err == nil && id == "" {
			t.Fatal("precheck accepted a document without a signed assertion ID")
		}
	})
}
