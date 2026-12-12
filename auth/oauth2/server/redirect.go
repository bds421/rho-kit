package server

import (
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// privateScheme is a private-use URI scheme in reverse-domain form (RFC
// 8252 section 7.1), such as com.example.app: at least one dot, so it is
// never http, https, javascript or another registered scheme.
var privateScheme = regexp.MustCompile(`^[a-z][a-z0-9+-]*(\.[a-z0-9+-]+)+$`)

// RedirectKind is how a redirect URI reaches the client.
type RedirectKind int

const (
	// RedirectInvalid is a URI no client may register.
	RedirectInvalid RedirectKind = iota
	// RedirectHTTPS is an https URI: its host proves where the code goes.
	RedirectHTTPS
	// RedirectLoopback is http to localhost, 127.0.0.1 or [::1] on any
	// port (RFC 8252 section 7.3): a native app on the device.
	RedirectLoopback
	// RedirectPrivateUse is a private-use scheme (RFC 8252 section 7.1):
	// any app on the device can claim it.
	RedirectPrivateUse
)

// ClassifyRedirect tells how uri would reach a client, and
// RedirectInvalid for a URI with a fragment, user info, no host where
// one is needed, or another scheme.
func ClassifyRedirect(uri string) RedirectKind {
	u, err := url.Parse(uri)
	if err != nil || u.Fragment != "" || u.User != nil || u.Opaque != "" {
		return RedirectInvalid
	}
	switch {
	case u.Scheme == "https" && u.Hostname() != "":
		return RedirectHTTPS
	case u.Scheme == "http" && loopback(u.Hostname()):
		return RedirectLoopback
	case privateScheme.MatchString(u.Scheme):
		return RedirectPrivateUse
	}
	return RedirectInvalid
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback() && (ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback))
}

// MatchRedirect returns the registered URI that requested names: an
// exact match, or a loopback URI that differs only in its port (RFC 8252
// section 7.3, as native apps pick a free port each time). With
// requested empty, the only registered URI.
func MatchRedirect(registered []string, requested string) (string, bool) {
	if requested == "" {
		if len(registered) == 1 {
			return registered[0], true
		}
		return "", false
	}
	if slices.Contains(registered, requested) {
		return requested, true
	}
	if ClassifyRedirect(requested) != RedirectLoopback {
		return "", false
	}
	want, err := url.Parse(requested)
	if err != nil {
		return "", false
	}
	for _, r := range registered {
		have, err := url.Parse(r)
		if err == nil && ClassifyRedirect(r) == RedirectLoopback && have.Hostname() == want.Hostname() &&
			have.Path == want.Path && have.RawQuery == want.RawQuery {
			return requested, true
		}
	}
	return "", false
}

// redirectHost is the host a redirect URI names, or its scheme for a
// private-use one.
func redirectHost(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	if ClassifyRedirect(uri) == RedirectPrivateUse {
		return u.Scheme
	}
	return strings.ToLower(u.Hostname())
}
