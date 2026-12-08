package saml_test

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/auth/saml/v2"
	"github.com/bds421/rho-kit/auth/saml/v2/cache"
	"github.com/bds421/rho-kit/auth/saml/v2/samltest"
	sharedcache "github.com/bds421/rho-kit/data/v2/cache"
)

const (
	spEntityID = "https://sp.example.com/saml/metadata"
	acsURL     = "https://sp.example.com/saml/acs/p1"
)

// harness is a service provider with one identity provider at a fixed
// time.
type harness struct {
	t    testing.TB
	idp  *samltest.IdP
	cfg  saml.Config
	flow *saml.Flow
	now  time.Time
}

// keys are generated once: RSA key generation is most of a test's time.
var keys struct {
	once   sync.Once
	idp    *samltest.IdP
	spKey  *rsa.PrivateKey
	spCert *x509.Certificate
}

func newHarness(t testing.TB) *harness {
	t.Helper()
	keys.once.Do(func() {
		keys.idp = samltest.NewIdP(t)
		keys.spKey, keys.spCert = samltest.KeyPair(t, "sp.example.com")
	})
	idpCopy := *keys.idp
	idp, key, cert := &idpCopy, keys.spKey, keys.spCert
	mc := sharedcache.MustNewMemoryCache()
	t.Cleanup(func() { _ = mc.Close() })
	store := cache.New(mc, "saml:")
	h := &harness{t: t, idp: idp, now: time.Now().UTC().Truncate(time.Second)}
	h.cfg = saml.Config{
		IdPEntityID: idp.EntityID, IdPSSOURL: idp.SSOURL, IdPCertificates: []*x509.Certificate{idp.Cert},
		SPEntityID: spEntityID, ACSURL: acsURL, SPKey: key, SPCertificate: cert,
	}
	h.flow = saml.NewFlow(store, store, saml.WithClock(func() time.Time { return h.now }))
	return h
}

// signIn is one started sign-in: the request as the IdP read it and the
// browser's binding cookie.
type signIn struct {
	req    samltest.Request
	cookie *http.Cookie
}

func (h *harness) start() signIn {
	h.t.Helper()
	return h.startTo("/home")
}

// startTo starts a sign-in that returns to redirectTo.
func (h *harness) startTo(redirectTo string) signIn {
	h.t.Helper()
	rec := httptest.NewRecorder()
	target, err := h.flow.Start(rec, httptest.NewRequest(http.MethodGet, "https://sp.example.com/sign-in", nil),
		saml.StartRequest{Config: h.cfg, Key: "p1", Data: "intent", RedirectTo: redirectTo})
	require.NoError(h.t, err)
	req, err := h.idp.ReadRequest(target, h.cfg.SPCertificate)
	require.NoError(h.t, err)
	cookies := rec.Result().Cookies()
	require.Len(h.t, cookies, 1)
	return signIn{req: req, cookie: cookies[0]}
}

// startWith is the error of starting a sign-in with cfg.
func (h *harness) startWith(cfg saml.Config) error {
	_, err := h.flow.Start(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "https://sp.example.com/sign-in", nil),
		saml.StartRequest{Config: cfg, Key: "p1"})
	return err
}

func (h *harness) answer(s signIn) samltest.Answer {
	return h.idp.Answer(s.req, spEntityID, h.now)
}

func (h *harness) post(path, relayState, response string, cookie *http.Cookie) (saml.Result, error) {
	form := url.Values{"SAMLResponse": {response}}
	if relayState != "" {
		form.Set("RelayState", relayState)
	}
	r := httptest.NewRequest(http.MethodPost, "https://sp.example.com"+path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		r.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	}
	return h.flow.Finish(httptest.NewRecorder(), r, func(_ context.Context, key string) (saml.Config, error) {
		if key != "p1" {
			return saml.Config{}, errors.New("unknown provider")
		}
		return h.cfg, nil
	})
}

func (h *harness) finish(s signIn, a samltest.Answer) (saml.Result, error) {
	return h.post("/saml/acs/p1", s.req.RelayState, h.idp.Response(h.t, a), s.cookie)
}

func TestSignIn(t *testing.T) {
	h := newHarness(t)
	s := h.start()
	assert.Equal(t, spEntityID, s.req.Issuer)
	assert.Equal(t, acsURL, s.req.ACSURL)
	assert.Equal(t, saml.NameIDPersistent, s.req.NameIDFormat)
	assert.True(t, strings.HasPrefix(s.cookie.Name, "__Host-saml_"))
	assert.True(t, s.cookie.HttpOnly && s.cookie.Secure)
	assert.Equal(t, http.SameSiteNoneMode, s.cookie.SameSite)
	assert.Equal(t, "/", s.cookie.Path)

	a := h.answer(s)
	a.Unsigned = func(as *etree.Element) {
		as.FindElement("./AttributeStatement/Attribute[@Name='email']").CreateAttr("FriendlyName", "mail")
	}
	res, err := h.finish(s, a)
	require.NoError(t, err)
	assert.Equal(t, a.AssertionID, res.AssertionID)
	assert.Equal(t, []string{"user@example.com"}, res.FriendlyNames["mail"])
	assert.NotContains(t, res.Attributes, "mail")
	assert.Equal(t, "p1", res.Key)
	assert.Equal(t, "intent", res.Data)
	assert.Equal(t, "/home", res.RedirectTo)
	assert.Equal(t, h.idp.EntityID, res.Issuer)
	assert.Equal(t, "user-1", res.NameID)
	assert.Equal(t, saml.NameIDPersistent, res.NameIDFormat)
	assert.Equal(t, "session-1", res.SessionIndex)
	assert.Equal(t, []string{"user@example.com"}, res.Attributes["email"])
	assert.Equal(t, h.now.Add(5*time.Minute+saml.DefaultSkew), res.NotOnOrAfter)
}

func TestSignInAcceptsASignedResponseAroundTheSignedAssertion(t *testing.T) {
	h := newHarness(t)
	s := h.start()
	a := h.answer(s)
	a.SignResponse = true
	_, err := h.finish(s, a)
	require.NoError(t, err)
}

func TestFinishRefusesTheRequestFlow(t *testing.T) {
	t.Run("IdP-initiated", func(t *testing.T) {
		h := newHarness(t)
		s := h.start()
		_, err := h.post("/saml/acs/p1", "", h.idp.Response(t, h.answer(s)), s.cookie)
		assert.ErrorIs(t, err, saml.ErrIdPInitiated)
	})
	t.Run("unknown RelayState", func(t *testing.T) {
		h := newHarness(t)
		s := h.start()
		_, err := h.post("/saml/acs/p1", "other", h.idp.Response(t, h.answer(s)), s.cookie)
		assert.ErrorIs(t, err, saml.ErrRequestNotFound)
	})
	t.Run("reused InResponseTo", func(t *testing.T) {
		h := newHarness(t)
		s := h.start()
		_, err := h.finish(s, h.answer(s))
		require.NoError(t, err)
		// The request was taken: the same RelayState names nothing now.
		_, err = h.finish(s, h.answer(s))
		require.ErrorIs(t, err, saml.ErrRequestNotFound)
		// An answer to the used request under a new one is refused too.
		next := h.start()
		a := h.answer(s)
		_, err = h.post("/saml/acs/p1", next.req.RelayState, h.idp.Response(t, a), next.cookie)
		assert.ErrorIs(t, err, saml.ErrInvalidResponse)
	})
}

func TestFinishRefusesAnotherBrowserProviderOrReplay(t *testing.T) {
	t.Run("another browser", func(t *testing.T) {
		h := newHarness(t)
		s := h.start()
		_, err := h.post("/saml/acs/p1", s.req.RelayState, h.idp.Response(t, h.answer(s)), nil)
		assert.ErrorIs(t, err, saml.ErrBindingMismatch)
		other := &http.Cookie{Name: s.cookie.Name, Value: "forged"}
		_, err = h.post("/saml/acs/p1", s.req.RelayState, h.idp.Response(t, h.answer(s)), other)
		assert.ErrorIs(t, err, saml.ErrBindingMismatch)
		// The refused answers did not use up the sign-in: the browser that
		// started it still finishes it.
		_, err = h.finish(s, h.answer(s))
		require.NoError(t, err)
	})
	t.Run("another provider's ACS", func(t *testing.T) {
		h := newHarness(t)
		s := h.start()
		_, err := h.post("/saml/acs/p2", s.req.RelayState, h.idp.Response(t, h.answer(s)), s.cookie)
		assert.ErrorIs(t, err, saml.ErrWrongProvider)
	})
	t.Run("another provider's response", func(t *testing.T) {
		h := newHarness(t)
		s := h.start()
		other := samltest.NewIdP(t)
		other.EntityID = h.idp.EntityID
		_, err := h.post("/saml/acs/p1", s.req.RelayState, other.Response(t, other.Answer(s.req, spEntityID, h.now)), s.cookie)
		assert.ErrorIs(t, err, saml.ErrInvalidResponse)
	})
	t.Run("replay", func(t *testing.T) {
		h := newHarness(t)
		s := h.start()
		a := h.answer(s)
		_, err := h.finish(s, a)
		require.NoError(t, err)
		next := h.start()
		b := h.answer(next)
		b.AssertionID = a.AssertionID
		_, err = h.finish(next, b)
		assert.ErrorIs(t, err, saml.ErrReplay)
	})
	t.Run("body too large", func(t *testing.T) {
		h := newHarness(t)
		s := h.start()
		_, err := h.post("/saml/acs/p1", s.req.RelayState, strings.Repeat("A", saml.DefaultMaxBodyBytes), s.cookie)
		assert.ErrorIs(t, err, saml.ErrInvalidResponse)
	})
}

func TestFinishRefusesWrongAnswers(t *testing.T) {
	cases := map[string]func(a *samltest.Answer, now time.Time){
		"unsigned assertion in a signed response": func(a *samltest.Answer, _ time.Time) { a.SignAssertion, a.SignResponse = false, true },
		"nothing signed":                   func(a *samltest.Answer, _ time.Time) { a.SignAssertion = false },
		"SHA-1":                            func(a *samltest.Answer, _ time.Time) { a.SHA1 = true },
		"wrong audience":                   func(a *samltest.Answer, _ time.Time) { a.Audience = "https://other.example.com" },
		"wrong recipient":                  func(a *samltest.Answer, _ time.Time) { a.Recipient = "https://sp.example.com/saml/acs/p2" },
		"wrong destination":                func(a *samltest.Answer, _ time.Time) { a.Destination = "https://sp.example.com/saml/acs/p2" },
		"wrong issuer":                     func(a *samltest.Answer, _ time.Time) { a.AssertionIssuer = "https://other.example.com" },
		"unknown InResponseTo":             func(a *samltest.Answer, _ time.Time) { a.InResponseTo, a.ConfirmationInResponseTo = "_x", "_x" },
		"confirmation for another request": func(a *samltest.Answer, _ time.Time) { a.ConfirmationInResponseTo = "_x" },
		"response for another request":     func(a *samltest.Answer, _ time.Time) { a.InResponseTo = "_x" },
		"expired": func(a *samltest.Answer, now time.Time) {
			a.NotBefore, a.NotOnOrAfter = now.Add(-10*time.Minute), now.Add(-3*time.Minute)
		},
		"not yet valid": func(a *samltest.Answer, now time.Time) {
			a.NotBefore = now.Add(3 * time.Minute)
		},
		"issued too long ago":   func(a *samltest.Answer, now time.Time) { a.IssueInstant = now.Add(-6 * time.Minute) },
		"issued in the future":  func(a *samltest.Answer, now time.Time) { a.IssueInstant = now.Add(3 * time.Minute) },
		"other NameID format":   func(a *samltest.Answer, _ time.Time) { a.NameIDFormat = saml.NameIDEmail },
		"empty NameID":          func(a *samltest.Answer, _ time.Time) { a.NameID = "" },
		"wrong response issuer": func(a *samltest.Answer, _ time.Time) { a.Issuer = "https://other.example.com" },
		"non-Success status": func(a *samltest.Answer, _ time.Time) {
			a.Status = "urn:oasis:names:tc:SAML:2.0:status:Requester"
		},
		"expired confirmation": func(a *samltest.Answer, now time.Time) {
			a.Unsigned = func(as *etree.Element) {
				as.FindElement("./Subject/SubjectConfirmation/SubjectConfirmationData").
					CreateAttr("NotOnOrAfter", now.Add(-3*time.Minute).UTC().Format(time.RFC3339))
			}
		},
		"holder-of-key confirmation": func(a *samltest.Answer, _ time.Time) {
			a.Unsigned = func(as *etree.Element) {
				as.FindElement("./Subject/SubjectConfirmation").CreateAttr("Method", "urn:oasis:names:tc:SAML:2.0:cm:holder-of-key")
			}
		},
		"no conditions": func(a *samltest.Answer, _ time.Time) {
			a.Unsigned = func(as *etree.Element) { as.RemoveChild(as.SelectElement("Conditions")) }
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			s := h.start()
			a := h.answer(s)
			change(&a, h.now)
			_, err := h.finish(s, a)
			assert.ErrorIs(t, err, saml.ErrInvalidResponse)
		})
	}
}

func TestNewFlowFailsFast(t *testing.T) {
	h := newHarness(t)
	assert.Panics(t, func() { saml.NewFlow(nil, nil) })
	mc := sharedcache.MustNewMemoryCache()
	t.Cleanup(func() { _ = mc.Close() })
	store := cache.New(mc, "saml:")
	assert.Panics(t, func() { saml.NewFlow(store, store, saml.WithRequestTTL(0)) })
	_, err := h.flow.Start(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), saml.StartRequest{Config: h.cfg})
	assert.ErrorIs(t, err, saml.ErrInvalidConfig)
}

// FuzzFinish: no posted answer, however malformed, panics Finish or
// signs anyone in (each answer is for a request it does not name).
func FuzzFinish(f *testing.F) {
	h := newHarness(f)
	s := h.start()
	a := h.answer(s)
	a.SignResponse = true
	raw, err := base64.StdEncoding.DecodeString(h.idp.Response(f, a))
	require.NoError(f, err)
	f.Add(raw)
	f.Fuzz(func(t *testing.T, data []byte) {
		h := newHarness(t)
		s := h.start()
		if _, err := h.post("/saml/acs/p1", s.req.RelayState, base64.StdEncoding.EncodeToString(data), s.cookie); err == nil {
			t.Fatal("a fuzzed answer verified")
		}
	})
}

func TestStartKeepsOnlyAnOriginRelativeTarget(t *testing.T) {
	for target, want := range map[string]string{
		"/home?tab=1":           "/home?tab=1",
		"//evil.example":        "",
		"/\\evil.example":       "",
		"/%2F%2Fevil.example":   "",
		"/%2fevil.example":      "",
		"https://evil.example/": "",
		"javascript:alert(1)":   "",
		"/home\r\nLocation: x":  "",
		"":                      "",
	} {
		h := newHarness(t)
		s := h.startTo(target)
		res, err := h.finish(s, h.answer(s))
		require.NoError(t, err)
		assert.Equal(t, want, res.RedirectTo, "start with %q", target)
	}
}

func TestAForcedSignInNeedsAFreshAuthentication(t *testing.T) {
	h := newHarness(t)
	start := func(force bool) signIn {
		rec := httptest.NewRecorder()
		target, err := h.flow.Start(rec, httptest.NewRequest(http.MethodGet, "https://sp.example.com/sign-in", nil),
			saml.StartRequest{Config: h.cfg, Key: "p1", ForceAuthn: force})
		require.NoError(t, err)
		req, err := h.idp.ReadRequest(target, h.cfg.SPCertificate)
		require.NoError(t, err)
		require.Equal(t, force, req.ForceAuthn)
		return signIn{req: req, cookie: rec.Result().Cookies()[0]}
	}
	for name, tc := range map[string]struct {
		force   bool
		authnAt time.Duration
		wantErr error
	}{
		"a session older than the request is refused":    {force: true, authnAt: -2 * time.Minute, wantErr: saml.ErrNotReauthenticated},
		"a provider clock a little behind is tolerated":  {force: true, authnAt: -30 * time.Second},
		"an authentication after the request passes":     {force: true},
		"an unforced sign-in takes the provider session": {authnAt: -time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			s := start(tc.force)
			a := h.answer(s)
			a.AuthnInstant = h.now.Add(tc.authnAt)
			res, err := h.finish(s, a)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, a.AuthnInstant, res.AuthnInstant)
		})
	}
	t.Run("an assertion without an AuthnInstant is refused", func(t *testing.T) {
		s := start(true)
		a := h.answer(s)
		a.Unsigned = func(as *etree.Element) {
			as.FindElement("./AuthnStatement").RemoveAttr("AuthnInstant")
		}
		_, err := h.finish(s, a)
		require.ErrorIs(t, err, saml.ErrNotReauthenticated)
	})
}
