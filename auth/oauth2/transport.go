package oauth2

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// defaultTimeout bounds every request of the default client.
const defaultTimeout = 10 * time.Second

// defaultTransport is the transport of the default client, and of a
// caller's client that sets none. The module stays free of the kit's HTTP
// packages, so it builds its own: every phase is bounded, unlike the bare
// http.DefaultTransport, and one instance is shared so connections are
// reused. A caller that needs an egress guard (an SSRF allowlist) injects
// its own client, for example from httpx.NewHTTPClient.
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
		ResponseHeaderTimeout: defaultTimeout,
		ExpectContinueTimeout: time.Second,
	}
})

// defaultHTTPClient is the client of a Client, Flow or Connector the caller
// gave none: a timeout on every request and the bounded default transport.
func defaultHTTPClient() *http.Client {
	// kit-doctor:allow default-http-client reason="the module stays free of httpx; this client sets a timeout and the bounded defaultTransport, and callers inject a hardened one with WithHTTPClient, WithFlowHTTPClient or WithConnectorHTTPClient"
	return &http.Client{Timeout: defaultTimeout, Transport: defaultTransport()}
}

// transportOf is client's transport, or the bounded default transport when
// it sets none, never http.DefaultTransport.
func transportOf(client *http.Client) http.RoundTripper {
	if client.Transport != nil {
		return client.Transport
	}
	return defaultTransport()
}
