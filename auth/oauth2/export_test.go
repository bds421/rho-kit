package oauth2

import "net/http"

// SwapDefaultTransport makes rt the bounded default transport until the
// returned function restores it. Tests that call it must not run in
// parallel.
func SwapDefaultTransport(rt http.RoundTripper) (restore func()) {
	old := defaultTransport
	defaultTransport = func() http.RoundTripper { return rt }
	return func() { defaultTransport = old }
}

// StoredHTTPClient is the client a Client, Flow or Connector sends through.
func StoredHTTPClient(v any) *http.Client {
	switch x := v.(type) {
	case *Client:
		return x.httpClient
	case *Flow:
		return x.httpClient
	case *Connector:
		return x.httpClient
	}
	return nil
}
