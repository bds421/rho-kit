package oauth2

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// defaultTimeout bounds every request of the default client.
const defaultTimeout = 10 * time.Second

// defaultTransport is the transport of the default client and of an
// injected client that sets none. The module stays free of the kit's HTTP
// packages, so it builds its own instead of using the process-wide
// http.DefaultTransport, which any package may change: dial and TLS
// handshake are bounded, idle connections are limited, the proxy comes from the environment, and one instance is
// shared so connections are reused. It sets no response-header timeout:
// the client's Timeout, if it sets one, or the request's context bounds
// the wait for the answer; an injected client without a Timeout has no
// other limit. A caller that needs an egress guard (an SSRF allowlist) injects
// its own client with its own transport, for example from
// httpx.NewHTTPClient. Tests swap it through export_test.go.
var defaultTransport = sync.OnceValue(func() http.RoundTripper {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
})

// boundedClient is the client a Client, Flow or Connector stores: c when it
// sets a transport, a copy of c on the bounded default transport when it
// sets none (keeping its Timeout, CheckRedirect and Jar, and leaving the
// caller's client as it is), and the default client when c is nil.
func boundedClient(c *http.Client) *http.Client {
	if c == nil {
		// kit-doctor:allow default-http-client reason="the module stays free of httpx; this client sets a timeout and the bounded defaultTransport, and callers inject a hardened one with WithHTTPClient, WithFlowHTTPClient or WithConnectorHTTPClient"
		return &http.Client{Timeout: defaultTimeout, Transport: defaultTransport()}
	}
	if c.Transport != nil {
		return c
	}
	bounded := *c
	bounded.Transport = defaultTransport()
	return &bounded
}

// transportOf is client's transport, or the bounded default transport when
// it sets none, never http.DefaultTransport. Stored clients always set one
// (boundedClient); this guards code that wraps a client's transport.
func transportOf(client *http.Client) http.RoundTripper {
	if client.Transport != nil {
		return client.Transport
	}
	return defaultTransport()
}
