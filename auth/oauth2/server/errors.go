package server

import (
	"errors"
	"net/http"
)

// Error codes of RFC 6749 section 5.2, RFC 7591 section 3.2.2 and RFC
// 8707 section 2.
const (
	CodeInvalidRequest       = "invalid_request"
	CodeInvalidClient        = "invalid_client"
	CodeInvalidGrant         = "invalid_grant"
	CodeUnauthorizedClient   = "unauthorized_client"
	CodeUnsupportedGrantType = "unsupported_grant_type"
	CodeUnsupportedResponse  = "unsupported_response_type"
	CodeInvalidScope         = "invalid_scope"
	CodeInvalidTarget        = "invalid_target"
	CodeAccessDenied         = "access_denied"
	CodeInvalidRedirectURI   = "invalid_redirect_uri"
	CodeInvalidClientMeta    = "invalid_client_metadata"
	CodeTemporarilyDown      = "temporarily_unavailable"
)

// Error is a protocol error as the client receives it: a JSON body with
// error and error_description, and Status (400, or 401 for
// invalid_client).
type Error struct {
	Code        string `json:"error"`
	Description string `json:"error_description,omitempty"`
	Status      int    `json:"-"`
}

func (e *Error) Error() string { return "oauth2 server: " + e.Code + ": " + e.Description }

func protocolError(code, description string) *Error {
	status := http.StatusBadRequest
	if code == CodeInvalidClient {
		status = http.StatusUnauthorized
	}
	return &Error{Code: code, Description: description, Status: status}
}

// Sentinel errors of the ports. Match with [errors.Is].
var (
	// ErrNotFound is a client, code or token the store does not hold.
	ErrNotFound = errors.New("oauth2 server: not found")
	// ErrUsed is a code or refresh token used before, from Redeem or
	// Rotate; the server reads the record again to tell a copy from a
	// retry.
	ErrUsed = errors.New("oauth2 server: already used")
	// ErrGrantEnded is a grant the application no longer honours
	// (revoked, expired, its account disabled).
	ErrGrantEnded = errors.New("oauth2 server: grant ended")
	// ErrClosed is the application refusing the client now (a setting
	// closed the flow); the token endpoint answers invalid_client.
	ErrClosed = errors.New("oauth2 server: client not allowed")
)
