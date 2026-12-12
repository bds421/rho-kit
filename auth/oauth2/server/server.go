package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Defaults of [Config].
const (
	DefaultAccessTokenLifetime = time.Hour
	DefaultCodeLifetime        = 10 * time.Minute
	DefaultRefreshGrace        = time.Minute
	DefaultMetadataLifetime    = time.Hour
	DefaultMetadataStale       = 24 * time.Hour
	DefaultUnclaimedLifetime   = 24 * time.Hour
	// maxScopes bounds the scopes one request names.
	maxScopes = 200
)

// Config describes the authorization server and its one resource.
type Config struct {
	// Issuer is the authorization server's identifier, an https origin
	// (RFC 8414 section 2); it is sent as iss with every authorization
	// response (RFC 9207).
	Issuer string
	// Resource is the protected resource tokens are bound to (RFC 8707),
	// such as https://example.com/mcp.
	Resource string
	// AuthorizationEndpoint is the application's consent page, which
	// calls [Server.Authorize] and, after the person's answer,
	// [Server.Approve] or [Server.Deny].
	AuthorizationEndpoint string
	// TokenEndpoint, RevocationEndpoint and RegistrationEndpoint are
	// where the application mounts the handlers; RegistrationEndpoint
	// empty leaves Dynamic Client Registration out of the metadata.
	TokenEndpoint, RevocationEndpoint, RegistrationEndpoint string
	// Scopes are what the metadata offers (scopes_supported). The server
	// passes the scopes a client asks for to the consent page as they are;
	// the application decides which of them it can grant.
	Scopes []string
	// ResourceName and Documentation fill the metadata documents.
	ResourceName, Documentation string
	// Prefixes of the opaque tokens, for leak scanners, such as
	// "app_oat_"; empty is allowed but discouraged.
	AccessPrefix, RefreshPrefix, CodePrefix, ClientSecretPrefix string
	// Lifetimes; zero means the Default constant. MetadataStale is how
	// long a metadata document read before stays in use while it cannot be
	// fetched; UnclaimedLifetime how long Sweep keeps a dynamic client no
	// grant names.
	AccessTokenLifetime, CodeLifetime, RefreshGrace, MetadataLifetime, MetadataStale, UnclaimedLifetime time.Duration
}

// Grant is what the application granted, as far as the protocol needs
// it.
type Grant struct {
	ID string
	// Scopes are sent back with the tokens.
	Scopes []string
	// ExpiresAt bounds every token of the grant; refreshing never moves it.
	// It is required: a grant whose end is zero or passed has ended.
	ExpiresAt time.Time
}

// EndReason says why the server ends a grant. The set may grow in a
// minor release; treat an unknown reason like EndClient.
type EndReason string

const (
	// EndCodeReuse: a code was presented again by its client: it was copied.
	EndCodeReuse EndReason = "code_reuse"
	// EndRefreshReuse: a refresh token of the grant came back that is
	// neither its current one nor a retry of the previous one within the
	// grace, at any age.
	EndRefreshReuse EndReason = "refresh_reuse"
	// EndClient: the client revoked a token (RFC 7009).
	EndClient EndReason = "client"
)

// Grants is the application's side: it owns grants, their scopes, and
// what ending one means (audit, notifications, queued work).
type Grants interface {
	// Live is the grant of id for clientID if it still holds at now;
	// [ErrGrantEnded] otherwise.
	Live(ctx context.Context, id, clientID string, now time.Time) (Grant, error)
	// End ends the grant of id; ending an ended grant is no error.
	End(ctx context.Context, id string, reason EndReason) error
}

// Server is the authorization server. Build it with [New]; it is safe
// for concurrent use.
type Server struct {
	cfg      Config
	store    Store
	grants   Grants
	now      func() time.Time
	random   io.Reader
	fetch    *http.Client
	mu       sync.Mutex
	failures map[string]failure
	allow    func(ctx context.Context, c Client) error
	onEvent  func(Event)
}

// Option changes how a Server is built.
type Option func(*Server)

// WithClock sets the clock (tests move it).
func WithClock(now func() time.Time) Option { return func(s *Server) { s.now = now } }

// WithRandom sets the source of every token (crypto/rand by default).
func WithRandom(r io.Reader) Option { return func(s *Server) { s.random = r } }

// WithMetadataDocuments reads Client ID Metadata Documents with client,
// which must guard against server-side request forgery (an https
// client_id names any host, and the token endpoint is anonymous):
// security/netutil's guarded dialer, or the application's egress proxy.
// The server bounds each fetch to 5 seconds, follows no redirect and
// does not try a failed document again for a minute. Without it only
// registered clients sign in, and the metadata does not offer
// client_id_metadata_document_supported.
func WithMetadataDocuments(client *http.Client) Option {
	return func(s *Server) {
		c := *client
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		s.fetch = &c
	}
}

// WithClientGate runs allow before a client starts or continues a flow;
// an error (wrap [ErrClosed]) refuses it, so an application setting can
// close the server or limit it to some clients without revoking grants.
func WithClientGate(allow func(ctx context.Context, c Client) error) Option {
	return func(s *Server) { s.allow = allow }
}

// Event is something worth a metric: a registration, a reuse. Kinds may
// be added in a minor release.
type Event struct {
	// "registered", "code_reuse", "refresh_reuse", "refresh_retry", and
	// "refresh_race_lost": a refresh whose token was current lost the
	// rotation to one the winner's client already continued; it is refused
	// without ending the grant, so watch it like a reuse.
	Kind     string
	ClientID string
}

// WithEvents calls fn on every [Event].
func WithEvents(fn func(Event)) Option { return func(s *Server) { s.onEvent = fn } }

// New builds a Server; it fails on a configuration that cannot work.
func New(cfg Config, store Store, grants Grants, opts ...Option) (*Server, error) {
	switch {
	case !validIssuer(cfg.Issuer):
		return nil, errors.New("oauth2 server: Issuer must be an https URL without query or fragment (http only on localhost)")
	case !validIssuer(cfg.Resource):
		return nil, errors.New("oauth2 server: Resource must be an absolute https URL without query or fragment")
	case cfg.AuthorizationEndpoint == "", cfg.TokenEndpoint == "":
		return nil, errors.New("oauth2 server: AuthorizationEndpoint and TokenEndpoint are required")
	case store == nil, grants == nil:
		return nil, errors.New("oauth2 server: a Store and Grants are required")
	}
	cfg.Issuer = strings.TrimSuffix(cfg.Issuer, "/")
	cfg.AccessTokenLifetime = orDefault(cfg.AccessTokenLifetime, DefaultAccessTokenLifetime)
	cfg.CodeLifetime = orDefault(cfg.CodeLifetime, DefaultCodeLifetime)
	cfg.RefreshGrace = orDefault(cfg.RefreshGrace, DefaultRefreshGrace)
	cfg.MetadataLifetime = orDefault(cfg.MetadataLifetime, DefaultMetadataLifetime)
	cfg.MetadataStale = orDefault(cfg.MetadataStale, DefaultMetadataStale)
	cfg.UnclaimedLifetime = orDefault(cfg.UnclaimedLifetime, DefaultUnclaimedLifetime)
	s := &Server{
		cfg: cfg, store: store, grants: grants, now: time.Now, random: rand.Reader,
		allow: func(context.Context, Client) error { return nil }, onEvent: func(Event) {}, failures: map[string]failure{},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// Config is the configuration in effect, defaults filled in.
func (s *Server) Config() Config { return s.cfg }

// expired reports whether t is over at now.
func expired(t, now time.Time) bool { return !now.Before(t) }

// validIssuer reports whether u is an https URL with a host and without
// user, query or fragment; http only on localhost, 127.0.0.1 or [::1].
func validIssuer(u string) bool {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" || p.User != nil || p.RawQuery != "" || p.Fragment != "" {
		return false
	}
	return p.Scheme == "https" || (p.Scheme == "http" && (p.Hostname() == "localhost" || loopback(p.Hostname())))
}

// Sweep deletes the codes, tokens and refresh families that are over,
// the previous refresh tokens and sealed answers past the grace, and the
// dynamic clients no grant names after UnclaimedLifetime; run it now and then
// (a cron job). It says how many clients went.
func (s *Server) Sweep(ctx context.Context) (int, error) {
	now := s.now()
	if err := s.store.ClearPrevious(ctx, now.Add(-s.cfg.RefreshGrace)); err != nil {
		return 0, fmt.Errorf("oauth2 server: clear previous refresh tokens: %w", err)
	}
	if err := s.store.DeleteExpired(ctx, now); err != nil {
		return 0, fmt.Errorf("oauth2 server: delete expired: %w", err)
	}
	n, err := s.store.DeleteUnclaimedClients(ctx, now.Add(-s.cfg.UnclaimedLifetime))
	if err != nil {
		return 0, fmt.Errorf("oauth2 server: delete unclaimed clients: %w", err)
	}
	return n, nil
}
