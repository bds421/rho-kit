// Package redirect checks where a redirect may send a browser.
//
// [Relative] keeps a target only when it stays on the current origin; the
// sign-in flows (auth/oauth2, auth/saml) store such a target at the start
// and hand it back at the end, and httpx.SafeRedirect builds its
// allowed-host check on the same rules.
package redirect

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Relative reports whether rawTarget is a safe origin-relative redirect
// target ("/dashboard", "/dashboard?tab=billing", "settings", "#done") and
// returns its canonical form. It refuses absolute URLs, scheme-relative
// "//host", "/\host" and their percent-encoded forms, userinfo,
// backslashes, control bytes, whitespace and invalid UTF-8: any of these
// would let an attacker-chosen target leave the origin (open redirect).
func Relative(rawTarget string) (string, bool) {
	if rawTarget == "" || !utf8.ValidString(rawTarget) || HasUnsafeByte(rawTarget) {
		return "", false
	}
	u, err := url.Parse(rawTarget)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || SchemeRelative(u) {
		return "", false
	}
	return u.String(), true
}

// HasUnsafeByte reports whether s holds a backslash, a control character
// or whitespace, none of which belongs in a redirect target.
func HasUnsafeByte(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return r == '\\' || unicode.IsControl(r) || unicode.IsSpace(r)
	})
}

// SchemeRelative reports whether u's path starts with two slashes or
// backslashes, as written or once percent-decoded, which a browser
// resolves as a URL on another host. A path that does not decode counts
// as scheme-relative.
func SchemeRelative(u *url.URL) bool {
	path := u.EscapedPath()
	if path == "" {
		path = u.Path
	}
	if doubleSlash(path) {
		return true
	}
	unescaped, err := url.PathUnescape(path)
	return err != nil || doubleSlash(unescaped)
}

func doubleSlash(path string) bool {
	slash := func(b byte) bool { return b == '/' || b == '\\' }
	return len(path) >= 2 && slash(path[0]) && slash(path[1])
}
