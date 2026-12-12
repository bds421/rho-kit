package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Bounds of a client's metadata.
const (
	maxMetadataBytes = 16 << 10
	maxRedirectURIs  = 10
	maxRedirectLen   = 2048
	maxNameRunes     = 100
)

// Token endpoint client authentication methods and grant types.
const (
	AuthNone            = "none"
	AuthBasic           = "client_secret_basic"
	AuthPost            = "client_secret_post"
	GrantCode           = "authorization_code"
	GrantRefresh        = "refresh_token"
	challengeMethodS256 = "S256"
)

// ClientMetadata is what a client says about itself, in a registration
// (RFC 7591 section 2) or a Client ID Metadata Document.
type ClientMetadata struct {
	ClientID      string   `json:"client_id,omitempty"`
	ClientName    string   `json:"client_name,omitempty"`
	RedirectURIs  []string `json:"redirect_uris"`
	AuthMethod    string   `json:"token_endpoint_auth_method,omitempty"`
	GrantTypes    []string `json:"grant_types,omitempty"`
	ResponseTypes []string `json:"response_types,omitempty"`
}

// Check validates the metadata and returns its auth method (none when it
// names none): 1 to 10 valid redirect URIs, the code flow only.
func (m ClientMetadata) Check() (string, error) {
	if len(m.RedirectURIs) == 0 || len(m.RedirectURIs) > maxRedirectURIs {
		return "", protocolError(CodeInvalidRedirectURI, fmt.Sprintf("redirect_uris: 1 to %d", maxRedirectURIs))
	}
	for _, r := range m.RedirectURIs {
		if len(r) > maxRedirectLen || ClassifyRedirect(r) == RedirectInvalid {
			return "", protocolError(CodeInvalidRedirectURI,
				"redirect_uris: https, http on localhost, 127.0.0.1 or [::1], or a private-use scheme like com.example.app, without a fragment")
		}
	}
	method := cmp.Or(m.AuthMethod, AuthNone)
	switch {
	case !slices.Contains([]string{AuthNone, AuthBasic, AuthPost}, method):
		return "", protocolError(CodeInvalidClientMeta, "token_endpoint_auth_method: none, client_secret_basic or client_secret_post")
	case slices.ContainsFunc(m.GrantTypes, func(g string) bool { return g != GrantCode && g != GrantRefresh }):
		return "", protocolError(CodeInvalidClientMeta, "grant_types: authorization_code and refresh_token only")
	case m.GrantTypes != nil && !slices.Contains(m.GrantTypes, GrantCode):
		return "", protocolError(CodeInvalidClientMeta, "grant_types must include authorization_code")
	case slices.ContainsFunc(m.ResponseTypes, func(r string) bool { return r != "code" }):
		return "", protocolError(CodeInvalidClientMeta, "response_types: code only")
	}
	return method, nil
}

// cleanName is the name a client gives itself without control or format
// characters, cut to 100 runes; fallback when nothing is left.
func cleanName(name, fallback string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name)
	clean = strings.Join(strings.Fields(clean), " ")
	if r := []rune(clean); len(r) > maxNameRunes {
		clean = string(r[:maxNameRunes])
	}
	return cmp.Or(clean, fallback)
}

// MetadataURL reports whether a client_id names a Client ID Metadata
// Document: https with a host and a path, without credentials, query,
// fragment or dot segments.
func MetadataURL(id string) bool {
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || len(u.Path) < 2 {
		return false
	}
	segments := strings.Split(u.Path, "/")
	return !slices.Contains(segments, "..") && !slices.Contains(segments, ".")
}

// client is the client of id: one the store holds, a metadata client
// read again when older than MetadataLifetime, or a new metadata client.
// While a document cannot be fetched (the network or a 5xx), the one read
// before stays in use for MetadataStale at most; a document that answers
// 4xx or no longer validates ends the client at once. A failed fetch is
// not tried again for a minute. It is passed through the client gate.
// [ErrNotFound] for an unknown client.
func (s *Server) client(ctx context.Context, id string) (Client, error) {
	known, err := s.store.Client(ctx, id)
	switch {
	case err != nil && !errors.Is(err, ErrNotFound):
		return Client{}, err
	case err == nil && (known.Source != SourceMetadata || s.now().Sub(known.FetchedAt) < s.cfg.MetadataLifetime):
		return known, s.allow(ctx, known)
	case s.fetch == nil || !MetadataURL(id):
		return Client{}, ErrNotFound
	}
	stale := err == nil && s.now().Sub(known.FetchedAt) < s.cfg.MetadataStale
	if unreachable, failing := s.failing(id); failing {
		if stale && unreachable {
			return known, s.allow(ctx, known)
		}
		return Client{}, ErrNotFound
	}
	fetched, ferr := s.fetchDocument(ctx, id)
	if ferr != nil {
		s.failed(id, errors.Is(ferr, errUnreachable))
		if stale && errors.Is(ferr, errUnreachable) {
			return known, s.allow(ctx, known)
		}
		return Client{}, fmt.Errorf("%w: %w", ErrNotFound, ferr)
	}
	if err == nil {
		fetched.CreatedAt = known.CreatedAt
	}
	if err := s.allow(ctx, fetched); err != nil {
		return Client{}, err
	}
	if err := s.store.SaveClient(ctx, fetched); err != nil {
		return Client{}, fmt.Errorf("oauth2 server: save client: %w", err)
	}
	return fetched, nil
}

// errUnreachable is a document that could not be fetched (the network, a
// timeout, a 5xx), as opposed to one that answered what it is.
var errUnreachable = errors.New("client metadata unreachable")

// fetchTimeout bounds one document fetch, failedFor how long a failed one
// is not tried again.
const (
	fetchTimeout = 5 * time.Second
	failedFor    = time.Minute
	maxFailed    = 10000
)

// failing reports whether a fetch of id failed within failedFor, and
// whether it was unreachable rather than refused; with the list full of
// recent failures every id counts as failing, so a flood of ids cannot
// make the server fetch without bound.
func (s *Server) failing(id string) (unreachable, failing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if f, ok := s.failures[id]; ok && now.Sub(f.at) < failedFor {
		return f.unreachable, true
	}
	if len(s.failures) >= maxFailed {
		for k, f := range s.failures {
			if now.Sub(f.at) >= failedFor {
				delete(s.failures, k)
			}
		}
		// A flood: no fetch, and no copy stands in (a refused document
		// must not outlive its refusal because of someone else's ids).
		if len(s.failures) >= maxFailed {
			return false, true
		}
	}
	return false, false
}

func (s *Server) failed(id string, unreachable bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.failures) < maxFailed {
		s.failures[id] = failure{at: s.now(), unreachable: unreachable}
	}
}

// failure is a failed fetch: when, and whether the document was
// unreachable (the copy read before may stand in) or refused (4xx,
// invalid: it may not).
type failure struct {
	at          time.Time
	unreachable bool
}

// fetchDocument reads the metadata document at id within fetchTimeout,
// without following redirects: at most 16 KiB of JSON whose client_id is
// id, a public client with valid redirect URIs.
func (s *Server) fetchDocument(ctx context.Context, id string) (Client, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil) //nolint:gosec // G704: id passed MetadataURL, and the caller's client guards the dial (WithMetadataDocuments)
	if err != nil {
		return Client{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.fetch.Do(req) //nolint:gosec // G704: see above
	if err != nil {
		return Client{}, fmt.Errorf("%w: %w", errUnreachable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode >= http.StatusInternalServerError:
		return Client{}, fmt.Errorf("%w: status %d", errUnreachable, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return Client{}, fmt.Errorf("fetch client metadata: status %d", resp.StatusCode)
	case !jsonType(resp.Header.Get("Content-Type")):
		return Client{}, errors.New("client metadata: not application/json")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil {
		return Client{}, fmt.Errorf("%w: %w", errUnreachable, err)
	}
	if len(raw) > maxMetadataBytes {
		return Client{}, errors.New("client metadata: larger than 16 KiB")
	}
	var m ClientMetadata
	if err := json.Unmarshal(raw, &m); err != nil {
		return Client{}, fmt.Errorf("client metadata: %w", err)
	}
	if m.ClientID != id {
		return Client{}, errors.New("client metadata: client_id is not the document's URL")
	}
	method, err := m.Check()
	if err != nil {
		return Client{}, err
	}
	if method != AuthNone {
		return Client{}, errors.New("client metadata: a metadata document client is public (none)")
	}
	now := s.now()
	return Client{
		ID: id, Name: cleanName(m.ClientName, redirectHost(id)), RedirectURIs: m.RedirectURIs, Source: SourceMetadata,
		CreatedAt: now, FetchedAt: now,
	}, nil
}

func jsonType(contentType string) bool {
	media, _, err := mime.ParseMediaType(contentType)
	return err == nil && (media == "application/json" || strings.HasSuffix(media, "+json"))
}

// Registration is a new dynamically registered client, with its secret
// shown only now (RFC 7591 section 3.2.1).
type Registration struct {
	Client     Client
	AuthMethod string
	Secret     string
}

// Register registers a client (Dynamic Client Registration). Rate
// limiting is the caller's, as only the transport knows the address.
func (s *Server) Register(ctx context.Context, m ClientMetadata) (Registration, error) {
	method, err := m.Check()
	if err != nil {
		return Registration{}, err
	}
	id, _, err := NewToken(s.random, "")
	if err != nil {
		return Registration{}, err
	}
	now := s.now()
	c := Client{
		ID: id[:22], Name: cleanName(m.ClientName, redirectHost(m.RedirectURIs[0])), RedirectURIs: m.RedirectURIs,
		Source: SourceDynamic, CreatedAt: now, FetchedAt: now,
	}
	if err := s.allow(ctx, c); err != nil {
		if errors.Is(err, ErrClosed) {
			return Registration{}, protocolError(CodeUnauthorizedClient, "this server takes no registrations now")
		}
		return Registration{}, err
	}
	var secret string
	if method != AuthNone {
		if secret, c.SecretHash, err = NewToken(s.random, s.cfg.ClientSecretPrefix); err != nil {
			return Registration{}, err
		}
	}
	if err := s.store.SaveClient(ctx, c); err != nil {
		return Registration{}, fmt.Errorf("oauth2 server: register client: %w", err)
	}
	s.onEvent(Event{Kind: "registered", ClientID: c.ID})
	return Registration{Client: c, AuthMethod: method, Secret: secret}, nil
}

// NewClientSecret is a secret for a client registered in advance, and the
// hash to keep in [Client.SecretHash].
func (s *Server) NewClientSecret() (secret string, hash []byte, err error) {
	return NewToken(s.random, s.cfg.ClientSecretPrefix)
}

// authenticate is the client of id, which may use the server now,
// proved by its secret if it has one. A public client that sends a
// secret is refused, so it is never taken for one that proved itself.
func (s *Server) authenticate(ctx context.Context, id, secret string) (Client, error) {
	failed := protocolError(CodeInvalidClient, "client authentication failed")
	if id == "" {
		return Client{}, failed
	}
	c, err := s.client(ctx, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return Client{}, failed
	case errors.Is(err, ErrClosed):
		return Client{}, protocolError(CodeUnauthorizedClient, "this client may not sign in here now")
	case err != nil:
		return Client{}, err
	case c.SecretHash == nil && secret == "":
		return c, nil
	case c.SecretHash == nil, secret == "", !equalHash(secret, c.SecretHash):
		return Client{}, failed
	}
	return c, nil
}

// basicCredentials reads client_secret_basic (RFC 6749 section 2.3.1:
// both parts form-encoded).
func basicCredentials(r *http.Request) (id, secret string, ok bool) {
	h := r.Header.Get("Authorization")
	scheme, encoded, found := strings.Cut(h, " ")
	if !found || !strings.EqualFold(scheme, "Basic") {
		return "", "", false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", "", false
	}
	user, pass, found := strings.Cut(string(raw), ":")
	if !found {
		return "", "", false
	}
	id, err1 := url.QueryUnescape(user)
	secret, err2 := url.QueryUnescape(pass)
	return id, secret, found && err1 == nil && err2 == nil
}
