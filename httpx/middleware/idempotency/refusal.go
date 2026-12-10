package idempotency

import (
	"net/http"

	"github.com/bds421/rho-kit/httpx/v2"
)

// Reason names why the middleware refused a request itself, without
// running the handler. A [WithRefusal] writer maps each to its own answer.
type Reason string

// The reasons a request is refused, each with the status the middleware
// passes along.
const (
	// ReasonKeyMissing: a required method arrived without the key header
	// (400).
	ReasonKeyMissing Reason = "key_missing"
	// ReasonKeyInvalid: the key header was sent more than once or its value
	// is not a valid key (400).
	ReasonKeyInvalid Reason = "key_invalid"
	// ReasonUnauthenticated: the [WithUserExtractor] function returned no
	// user or an identity that cannot scope a key (400).
	ReasonUnauthenticated Reason = "unauthenticated"
	// ReasonHeaderInvalid: a [WithSemanticHeaders] header was missing, or it
	// or a header the body fingerprint covers was repeated or invalid (400).
	ReasonHeaderInvalid Reason = "header_invalid"
	// ReasonBodyUnreadable: reading the body for its fingerprint failed
	// (400).
	ReasonBodyUnreadable Reason = "body_unreadable"
	// ReasonTooLarge: the body exceeds the 1 MiB fingerprint limit or a
	// smaller limit set before the middleware (413).
	ReasonTooLarge Reason = "too_large"
	// ReasonInFlight: a request with the same key is still running (409).
	ReasonInFlight Reason = "in_flight"
	// ReasonReused: the key was used before for a different request body
	// (422).
	ReasonReused Reason = "reused"
	// ReasonStoreFailed: the store could not be read or locked (500).
	ReasonStoreFailed Reason = "store_failed"
)

// RefusalWriter answers a request the middleware refuses; status is the
// HTTP status the middleware's own answer uses.
type RefusalWriter func(w http.ResponseWriter, r *http.Request, status int, reason Reason)

// WithRefusal sets the writer of the middleware's refusals, for a service
// that answers every error in a format of its own (RFC 9457 problem
// details with its own types, for example). Unset, a refusal is written
// with [httpx.WriteError]: the {error, code} envelope with a message per
// case. Panics on nil.
func WithRefusal(write RefusalWriter) Option {
	if write == nil {
		panic("middleware/idempotency: WithRefusal requires a non-nil writer (omit the option for the default)")
	}
	return func(c *config) { c.refusal = write }
}

// refuse answers a refused request through the configured writer, or with
// msg in the kit's error envelope.
func (g *guard) refuse(w http.ResponseWriter, r *http.Request, status int, reason Reason, msg string) {
	if g.cfg.refusal != nil {
		g.cfg.refusal(w, r, status, reason)
		return
	}
	httpx.WriteError(w, status, msg)
}
