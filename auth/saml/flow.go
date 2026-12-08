package saml

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/bds421/rho-kit/core/v2/redirect"
)

// Defaults of a Flow (WithLimits, WithRequestTTL).
const (
	DefaultRequestTTL = 10 * time.Minute
	DefaultSkew       = 2 * time.Minute
	DefaultMaxAge     = 5 * time.Minute
	// DefaultMaxBodyBytes bounds the posted answer.
	DefaultMaxBodyBytes = 256 << 10
	cookiePrefix        = "__Host-saml_"
)

// Errors of Finish beside ErrInvalidResponse and ErrRequestNotFound.
var (
	// ErrIdPInitiated names an answer to no request of this service
	// provider: one the identity provider sent unasked (no RelayState).
	ErrIdPInitiated = errors.New("saml: unsolicited response")
	// ErrBindingMismatch names an answer that comes back to another browser
	// than the one that started the sign-in (login CSRF).
	ErrBindingMismatch = errors.New("saml: the browser did not start this sign-in")
	// ErrWrongProvider names an answer posted to another provider's ACS, or
	// one whose configuration now names another identity provider.
	ErrWrongProvider = errors.New("saml: the answer is not this provider's")
	// ErrReplay names an assertion used before.
	ErrReplay = errors.New("saml: assertion replayed")
	// ErrNotReauthenticated names an answer to a ForceAuthn request whose
	// AuthnInstant is missing or older than the request: the identity
	// provider reused a session instead of authenticating the user again.
	ErrNotReauthenticated = errors.New("saml: the identity provider did not authenticate again")
)

// authnInstantSkew tolerates an identity provider clock slightly behind
// ours when an AuthnInstant is compared with the request's start; it is
// auth/oauth2's skew for auth_time against max_age.
const authnInstantSkew = time.Minute

// Flow runs the service provider's side of a SAML 2.0 sign-in for an
// application that keeps its own sessions: Start sends the browser to the
// identity provider with a signed AuthnRequest, Finish verifies what the
// provider posts back. It keeps no session.
type Flow struct {
	requests     RequestStore
	replays      ReplayCache
	now          func() time.Time
	ttl          time.Duration
	limits       limits
	maxBodyBytes int64
}

// FlowOption changes a Flow.
type FlowOption func(*Flow)

// WithClock sets the Flow's clock (tests).
func WithClock(now func() time.Time) FlowOption { return func(f *Flow) { f.now = now } }

// WithRequestTTL sets how long a request waits for its answer.
func WithRequestTTL(ttl time.Duration) FlowOption { return func(f *Flow) { f.ttl = ttl } }

// WithLimits sets the clock skew allowed either way and the age an
// IssueInstant may have.
func WithLimits(skew, maxAge time.Duration) FlowOption {
	return func(f *Flow) { f.limits = limits{skew: skew, maxAge: maxAge} }
}

// WithMaxBodyBytes bounds the posted answer's body.
func WithMaxBodyBytes(n int64) FlowOption { return func(f *Flow) { f.maxBodyBytes = n } }

// NewFlow returns a Flow keeping requests in requests and used assertion
// IDs in replays. Nil stores or non-positive limits panic (fail fast).
func NewFlow(requests RequestStore, replays ReplayCache, opts ...FlowOption) *Flow {
	if requests == nil || replays == nil {
		panic("saml: NewFlow needs a request store and a replay cache")
	}
	f := &Flow{
		requests: requests, replays: replays, now: time.Now, ttl: DefaultRequestTTL,
		limits: limits{skew: DefaultSkew, maxAge: DefaultMaxAge}, maxBodyBytes: DefaultMaxBodyBytes,
	}
	for _, opt := range opts {
		opt(f)
	}
	if f.ttl <= 0 || f.limits.skew < 0 || f.limits.maxAge <= 0 || f.maxBodyBytes <= 0 {
		panic("saml: NewFlow limits must be positive")
	}
	return f
}

// StartRequest is what a sign-in starts with.
type StartRequest struct {
	Config Config
	// Key names Config, so Finish resolves it again.
	Key string
	// Data is the caller's value, returned by Finish.
	Data string
	// RedirectTo is an origin-relative path returned by Finish; any other
	// value is dropped (core/redirect.Relative).
	RedirectTo string
	// ForceAuthn asks the identity provider to authenticate the user again
	// rather than reuse its session; Finish then refuses an assertion whose
	// AuthnInstant is older than the request (ErrNotReauthenticated).
	ForceAuthn bool
}

// Start stores the request, sets the browser binding cookie on w and
// returns the identity provider's URL with the signed AuthnRequest
// (HTTP-Redirect binding).
func (f *Flow) Start(w http.ResponseWriter, r *http.Request, req StartRequest) (string, error) {
	if err := req.Config.validate(); err != nil {
		return "", err
	}
	if req.Key == "" {
		return "", fmt.Errorf("%w: a key is required", ErrInvalidConfig)
	}
	now := f.now()
	sp, err := req.Config.serviceProvider(func() time.Time { return now })
	if err != nil {
		return "", err
	}
	sp.ForceAuthn = req.ForceAuthn
	doc, err := sp.BuildAuthRequestDocumentNoSig()
	if err != nil {
		return "", fmt.Errorf("saml: build the request: %w", err)
	}
	relayState, binding := rand.Text(), rand.Text()
	stored := Request{
		ID: doc.Root().SelectAttrValue("ID", ""), Key: req.Key, IdPEntityID: req.Config.IdPEntityID,
		Data: req.Data, Binding: hash(binding), CreatedAt: now, ForceAuthn: req.ForceAuthn,
	}
	if safe, ok := redirect.Relative(req.RedirectTo); ok {
		stored.RedirectTo = safe
	}
	target, err := sp.BuildAuthURLRedirect(relayState, doc)
	if err != nil {
		return "", fmt.Errorf("saml: sign the request: %w", err)
	}
	if err := f.requests.Put(r.Context(), relayState, stored, f.ttl); err != nil {
		return "", fmt.Errorf("saml: store the request: %w", err)
	}
	http.SetCookie(w, f.cookie(relayState, binding, f.ttl))
	return target, nil
}

// Result is a verified sign-in.
type Result struct {
	Key, Data, RedirectTo string
	// Issuer is the identity provider's entity ID.
	Issuer string
	// NameID is the subject as the provider names it, in NameIDFormat.
	NameID, NameIDFormat string
	SessionIndex         string
	// AuthnInstant is when the identity provider authenticated the user;
	// zero when the assertion names no time.
	AuthnInstant time.Time
	// Attributes are the assertion's attributes by Name, the key a
	// consumer reads. FriendlyNames are the same values by FriendlyName,
	// for display only: a provider chooses them freely.
	Attributes, FriendlyNames map[string][]string
	// AssertionID and NotOnOrAfter are the assertion's; it is recorded as
	// used until NotOnOrAfter.
	AssertionID  string
	NotOnOrAfter time.Time
}

// Finish verifies the answer posted to the ACS: the request it names is
// taken once, the browser must hold its binding cookie, the ACS path must
// be the configuration's, and the assertion must pass every check and not
// have been used before. resolve finds the configuration by the request's
// key; a configuration removed since the start is refused by it.
func (f *Flow) Finish(w http.ResponseWriter, r *http.Request, resolve func(ctx context.Context, key string) (Config, error)) (Result, error) {
	r.Body = http.MaxBytesReader(w, r.Body, f.maxBodyBytes)
	if err := r.ParseForm(); err != nil {
		return Result{}, invalid("the form does not parse")
	}
	relayState, encoded := r.PostForm.Get("RelayState"), r.PostForm.Get("SAMLResponse")
	if relayState == "" {
		return Result{}, ErrIdPInitiated
	}
	stored, err := f.take(w, r, relayState)
	if err != nil {
		return Result{}, err
	}
	cfg, err := resolve(r.Context(), stored.Key)
	if err != nil {
		return Result{}, err
	}
	if cfg.IdPEntityID != stored.IdPEntityID || !samePath(cfg.ACSURL, r.URL.Path) {
		return Result{}, ErrWrongProvider
	}
	if err := cfg.validate(); err != nil {
		return Result{}, err
	}
	now := f.now()
	v, err := verify(cfg, encoded, stored.ID, now, f.limits)
	if err != nil {
		return Result{}, err
	}
	first, err := f.replays.Remember(r.Context(), "saml:"+cfg.IdPEntityID+":"+v.assertion.ID, v.until.Sub(now))
	if err != nil {
		return Result{}, fmt.Errorf("saml: record the assertion: %w", err)
	}
	if !first {
		return Result{}, ErrReplay
	}
	res := resultOf(stored, cfg, v)
	if stored.ForceAuthn && (res.AuthnInstant.IsZero() || res.AuthnInstant.Before(stored.CreatedAt.Add(-authnInstantSkew))) {
		return Result{}, ErrNotReauthenticated
	}
	return res, nil
}

// take returns the request named by relayState once, and only to the
// browser holding its binding cookie: the binding is checked before the
// request is taken, so a leaked RelayState cannot use up the sign-in of
// the browser that started it.
func (f *Flow) take(w http.ResponseWriter, r *http.Request, relayState string) (Request, error) {
	seen, err := f.requests.Get(r.Context(), relayState)
	if err != nil {
		return Request{}, err
	}
	if !f.bound(r, relayState, seen) {
		return Request{}, ErrBindingMismatch
	}
	stored, err := f.requests.Take(r.Context(), relayState)
	if err != nil {
		return Request{}, err
	}
	http.SetCookie(w, f.cookie(relayState, "", -1))
	if stored.ID != seen.ID || stored.Binding != seen.Binding {
		return Request{}, ErrRequestNotFound
	}
	return stored, nil
}

// cookie is the browser binding. SameSite is None: the identity provider
// posts back cross-site, and a Lax or Strict cookie does not come along on
// a cross-site POST. The binding value, not SameSite, refuses login CSRF.
func (f *Flow) cookie(relayState, binding string, ttl time.Duration) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // G124: SameSite=None is required for the cross-site POST; the cookie is __Host-, Secure and HttpOnly.
		Name: cookiePrefix + hash(relayState)[:16], Value: binding, Path: "/",
		HttpOnly: true, Secure: true, SameSite: http.SameSiteNoneMode, MaxAge: int(ttl.Seconds()),
	}
}

func (f *Flow) bound(r *http.Request, relayState string, stored Request) bool {
	c, err := r.Cookie(cookiePrefix + hash(relayState)[:16])
	return err == nil && subtle.ConstantTimeCompare([]byte(hash(c.Value)), []byte(stored.Binding)) == 1
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func samePath(acs, path string) bool {
	u, err := url.Parse(acs)
	return err == nil && u.Path == path
}

func resultOf(stored Request, cfg Config, v verified) Result {
	a := v.assertion
	res := Result{
		Key: stored.Key, Data: stored.Data, Issuer: cfg.IdPEntityID,
		NameID: a.Subject.NameID.Value, NameIDFormat: a.Subject.NameID.Format,
		Attributes: map[string][]string{}, FriendlyNames: map[string][]string{}, AssertionID: a.ID, NotOnOrAfter: v.until,
	}
	// Checked again: a request stored by an earlier version kept any target.
	if safe, ok := redirect.Relative(stored.RedirectTo); ok {
		res.RedirectTo = safe
	}
	if a.AuthnStatement != nil {
		res.SessionIndex = a.AuthnStatement.SessionIndex
		if a.AuthnStatement.AuthnInstant != nil {
			res.AuthnInstant = a.AuthnStatement.AuthnInstant.UTC()
		}
	}
	if a.AttributeStatement != nil {
		for _, attr := range a.AttributeStatement.Attributes {
			for _, value := range attr.Values {
				res.Attributes[attr.Name] = append(res.Attributes[attr.Name], value.Value)
				if attr.FriendlyName != "" {
					res.FriendlyNames[attr.FriendlyName] = append(res.FriendlyNames[attr.FriendlyName], value.Value)
				}
			}
		}
	}
	return res
}
