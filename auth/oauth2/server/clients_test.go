package server_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bds421/rho-kit/auth/oauth2/server/v2"
)

func TestRedirectURIs(t *testing.T) {
	for uri, want := range map[string]server.RedirectKind{
		"https://app.example.com/cb":      server.RedirectHTTPS,
		"http://127.0.0.1:4242/cb":        server.RedirectLoopback,
		"http://[::1]/cb":                 server.RedirectLoopback,
		"http://localhost:9/cb":           server.RedirectLoopback,
		"com.example.app:/cb":             server.RedirectPrivateUse,
		"http://app.example.com/cb":       server.RedirectInvalid,
		"https://app.example.com/cb#frag": server.RedirectInvalid,
		"https://user@app.example.com/cb": server.RedirectInvalid,
		"javascript:alert(1)":             server.RedirectInvalid,
		"myapp:/cb":                       server.RedirectInvalid,
		"http://127.0.0.2/cb":             server.RedirectInvalid,
	} {
		got := server.ClassifyRedirect(uri)
		if got != want {
			t.Errorf("%s: got %v, want %v", uri, got, want)
		}
	}
	got, ok := server.MatchRedirect([]string{"http://127.0.0.1/cb"}, "http://127.0.0.1:51000/cb")
	if !ok || got != "http://127.0.0.1:51000/cb" {
		t.Errorf("a loopback port is the native app's choice: %q %v", got, ok)
	}
	_, ok = server.MatchRedirect([]string{"https://app.example.com/cb"}, "https://app.example.com:8443/cb")
	if ok {
		t.Error("an https port must match exactly")
	}
}

func TestAConsentPageCanTellWhichAppItIs(t *testing.T) {
	for _, tc := range []struct {
		c         server.Client
		host      string
		confirmed bool
	}{
		{server.Client{ID: "https://tool.example.org/client.json", Source: server.SourceMetadata, RedirectURIs: []string{"https://tool.example.org/cb"}}, "tool.example.org", true},
		{server.Client{ID: "https://tool.example.org/client.json", Source: server.SourceMetadata, RedirectURIs: []string{"http://127.0.0.1/cb"}}, "tool.example.org", false},
		{server.Client{ID: "https://tool.example.org/client.json", Source: server.SourceMetadata, RedirectURIs: []string{"https://evil.example.com/cb"}}, "tool.example.org", false},
		{server.Client{ID: "https://tool.example.org/client.json", Source: server.SourceMetadata, RedirectURIs: []string{"https://app.tool.example.org/cb"}}, "tool.example.org", true},
		{server.Client{ID: "x", Source: server.SourceDynamic, RedirectURIs: []string{"https://tool.example.org/cb"}}, "tool.example.org", false},
		{server.Client{ID: "x", Source: server.SourceDynamic, RedirectURIs: []string{"org.example.tool:/cb"}}, "org.example.tool", false},
		{server.Client{ID: "x", Source: server.SourceRegistered, RedirectURIs: []string{"http://localhost/cb"}}, "localhost", true},
	} {
		if got := tc.c.ProvenHost(); got != tc.host {
			t.Errorf("%+v: host %q", tc.c, got)
		}
		if got := tc.c.Confirmed(); got != tc.confirmed {
			t.Errorf("%+v: confirmed %v", tc.c, got)
		}
	}
}

// documents serves Client ID Metadata Documents over TLS; status, when
// set, answers instead.
func documents(t *testing.T, body func(id string) string) (*httptest.Server, *int, *int) {
	t.Helper()
	fetched, status := 0, 0
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetched++
		switch {
		case status != 0:
			w.WriteHeader(status)
			return
		case r.URL.Path == "/missing.json":
			http.NotFound(w, r)
			return
		case r.URL.Path == "/moved.json":
			http.Redirect(w, r, "/client.json", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, body(srv.URL+r.URL.Path))
	}))
	t.Cleanup(srv.Close)
	return srv, &fetched, &status
}

func TestAMetadataDocumentNamesItsOwnURL(t *testing.T) {
	srv, fetched, status := documents(t, func(id string) string {
		if strings.HasSuffix(id, "/liar.json") {
			id = "https://elsewhere.example.com/client.json"
		}
		return fmt.Sprintf(`{"client_id":%q,"client_name":"Tool\u202e","redirect_uris":["https://tool.example.org/cb"]}`, id)
	})
	w := newWorld(t, server.WithMetadataDocuments(srv.Client()))
	q := func(id string) url.Values {
		return url.Values{"response_type": {"code"}, "client_id": {id}, "redirect_uri": {"https://tool.example.org/cb"}, "code_challenge_method": {"S256"}, "code_challenge": {server.S256(verifier(t))}}
	}
	authorize := func(path string) error {
		_, err := w.s.Authorize(t.Context(), q(srv.URL+path))
		return err
	}
	req, err := w.s.Authorize(t.Context(), q(srv.URL+"/client.json"))
	if err != nil || req.Client.Name != "Tool" || req.Client.Source != server.SourceMetadata || req.ProvenHost() != "127.0.0.1" {
		t.Fatalf("got %+v, %v", req.Client, err)
	}
	for _, path := range []string{"/liar.json", "/missing.json", "/moved.json"} {
		var aerr *server.AuthorizeError
		if err := authorize(path); !errors.As(err, &aerr) || aerr.Untrusted != server.UntrustedClient {
			t.Errorf("%s: %v", path, err)
		}
	}
	before := *fetched
	if err := authorize("/missing.json"); err == nil || *fetched != before {
		t.Fatalf("a failed document is tried again at once: %v, fetched %d more", err, *fetched-before)
	}
	if err := authorize("/client.json"); err != nil || *fetched != before {
		t.Fatalf("within the hour: %v, fetched %d more", err, *fetched-before)
	}
	// Unreachable after the hour: the document read before stays, for a day.
	*status = http.StatusServiceUnavailable
	w.now = w.now.Add(2 * time.Hour)
	if err := authorize("/client.json"); err != nil || *fetched != before+1 {
		t.Fatalf("unreachable: %v, fetched %d more", err, *fetched-before)
	}
	w.now = w.now.Add(23 * time.Hour)
	if err := authorize("/client.json"); err == nil {
		t.Fatal("a document unreachable for a day is still used")
	}
	// A document that answers it is gone ends the client at once.
	*status = 0
	w.now = w.now.Add(time.Hour)
	if err := authorize("/client.json"); err != nil {
		t.Fatal(err)
	}
	*status = http.StatusNotFound
	w.now = w.now.Add(2 * time.Hour)
	if err := authorize("/client.json"); err == nil {
		t.Fatal("a document that answers 404 is still used")
	}
	// Nor within the minute a failed fetch is not tried again.
	w.now = w.now.Add(10 * time.Second)
	if err := authorize("/client.json"); err == nil {
		t.Fatal("a document that answered 404 is used again within the minute")
	}
}

func TestDynamicRegistration(t *testing.T) {
	w := newWorld(t)
	h := w.s.RegistrationHandler()
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/oauth/register", strings.NewReader(body)))
		return rec
	}
	rec := post(`{"client_name":"Desk","redirect_uris":["http://127.0.0.1/cb"]}`)
	var got struct {
		ClientID   string `json:"client_id"`
		AuthMethod string `json:"token_endpoint_auth_method"`
		Secret     string `json:"client_secret"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.AuthMethod != "none" || got.Secret != "" {
		t.Fatalf("public client: %d %s", rec.Code, rec.Body)
	}
	c, err := w.store.Client(t.Context(), got.ClientID)
	if err != nil || c.Source != server.SourceDynamic || c.Confirmed() {
		t.Fatalf("stored %+v, %v", c, err)
	}
	rec = post(`{"redirect_uris":["https://desk.example.org/cb"],"token_endpoint_auth_method":"client_secret_basic"}`)
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &got) != nil || !strings.HasPrefix(got.Secret, "t_ocs_") {
		t.Fatalf("confidential client: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{
		`{"redirect_uris":["http://desk.example.org/cb"]}`,
		`{"redirect_uris":[]}`,
		`{"redirect_uris":["https://desk.example.org/cb"],"grant_types":["client_credentials"]}`,
		`not json`,
	} {
		rec := post(body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
}

func TestTheTokenEndpointSpeaksForms(t *testing.T) {
	w := newWorld(t)
	secret, hash, err := w.s.NewClientSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.store.SaveClient(t.Context(), server.Client{ID: "app", RedirectURIs: []string{redirect}, Source: server.SourceRegistered, SecretHash: hash}); err != nil {
		t.Fatal(err)
	}
	code, v := w.code(t, "g1")
	post := func(form url.Values, basic string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if basic != "" {
			r.SetBasicAuth("app", basic)
		}
		rec := httptest.NewRecorder()
		w.s.TokenHandler().ServeHTTP(rec, r)
		return rec
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {v}, "redirect_uri": {redirect}}
	rec := post(form, "wrong")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "invalid_client") {
		t.Fatalf("wrong secret: %d %s", rec.Code, rec.Body)
	}
	rec = post(form, secret)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), `"access_token":"t_oat_`) {
		t.Fatalf("right secret: %d %s", rec.Code, rec.Body)
	}
}

func TestDiscovery(t *testing.T) {
	w := newWorld(t)
	m := w.s.ServerMetadata()
	if m.Issuer != issuer || !m.IssParameterSupported || m.CodeChallengeMethodsSupported[0] != "S256" || m.ClientIDMetadataDocumentSupported {
		t.Errorf("server metadata %+v", m)
	}
	if got := w.s.ResourceMetadataURL(); got != issuer+"/.well-known/oauth-protected-resource/mcp" {
		t.Errorf("resource metadata at %s", got)
	}
	if got := w.s.Challenge(); got != `Bearer resource_metadata="`+issuer+`/.well-known/oauth-protected-resource/mcp"` {
		t.Errorf("challenge %s", got)
	}
	if got := w.s.InsufficientScope([]string{"chat:read", "chat:write"}); !strings.HasPrefix(got, `Bearer error="insufficient_scope", scope="chat:read chat:write"`) {
		t.Errorf("step-up %s", got)
	}
}
