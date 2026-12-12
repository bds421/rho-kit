package server

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
)

// maxFormBytes bounds a token or revocation request body, maxRegistration
// a registration.
const (
	maxFormBytes    = 16 << 10
	maxRegistration = 16 << 10
)

// TokenHandler is the token endpoint (RFC 6749 section 3.2): POST,
// form-encoded, the client's secret in the Authorization header or the
// form.
func (s *Server) TokenHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := s.form(w, r)
		if !ok {
			return
		}
		out, err := s.Exchange(r.Context(), TokenRequest{
			GrantType: r.PostForm.Get("grant_type"), Code: r.PostForm.Get("code"), RedirectURI: r.PostForm.Get("redirect_uri"),
			CodeVerifier: r.PostForm.Get("code_verifier"), RefreshToken: r.PostForm.Get("refresh_token"),
			ClientID: id, ClientSecret: secret, Resource: r.PostForm["resource"],
		})
		if err != nil {
			writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
}

// RevocationHandler is the revocation endpoint (RFC 7009).
func (s *Server) RevocationHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := s.form(w, r)
		if !ok {
			return
		}
		if err := s.Revoke(r.Context(), r.PostForm.Get("token"), id, secret); err != nil {
			writeError(w, r, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
	})
}

// form parses a POST form and its client credentials.
func (s *Server) form(w http.ResponseWriter, r *http.Request) (id, secret string, ok bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, r, &Error{Code: CodeInvalidRequest, Description: "POST only", Status: http.StatusMethodNotAllowed})
		return "", "", false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		writeError(w, r, protocolError(CodeInvalidRequest, "a form-encoded body is required"))
		return "", "", false
	}
	id, secret, basic := basicCredentials(r)
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	} else if form := r.PostForm.Get("client_id"); form != "" && form != id {
		writeError(w, r, protocolError(CodeInvalidRequest, "client_id differs from the Authorization header"))
		return "", "", false
	}
	return id, secret, true
}

// registrationResponse is RFC 7591 section 3.2.1's answer.
type registrationResponse struct {
	ClientID              string   `json:"client_id"`
	ClientSecret          string   `json:"client_secret,omitempty"`
	ClientSecretExpiresAt *int64   `json:"client_secret_expires_at,omitempty"`
	ClientIDIssuedAt      int64    `json:"client_id_issued_at"`
	ClientName            string   `json:"client_name"`
	RedirectURIs          []string `json:"redirect_uris"`
	AuthMethod            string   `json:"token_endpoint_auth_method"`
	GrantTypes            []string `json:"grant_types"`
	ResponseTypes         []string `json:"response_types"`
}

// RegistrationHandler is the Dynamic Client Registration endpoint (RFC
// 7591). Put a rate limit in front of it: anyone may call it.
func (s *Server) RegistrationHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, r, &Error{Code: CodeInvalidRequest, Description: "POST only", Status: http.StatusMethodNotAllowed})
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRegistration))
		var m ClientMetadata
		if err != nil || json.Unmarshal(raw, &m) != nil {
			writeError(w, r, protocolError(CodeInvalidClientMeta, "a JSON body of client metadata is required"))
			return
		}
		reg, err := s.Register(r.Context(), m)
		if err != nil {
			writeError(w, r, err)
			return
		}
		out := registrationResponse{
			ClientID: reg.Client.ID, ClientSecret: reg.Secret, ClientIDIssuedAt: reg.Client.CreatedAt.Unix(),
			ClientName: reg.Client.Name, RedirectURIs: reg.Client.RedirectURIs, AuthMethod: reg.AuthMethod,
			GrantTypes: []string{GrantCode, GrantRefresh}, ResponseTypes: []string{"code"},
		}
		if reg.Secret != "" {
			never := int64(0)
			out.ClientSecretExpiresAt = &never
		}
		writeJSON(w, http.StatusCreated, out)
	})
}

// ServerMetadataHandler and ResourceMetadataHandler serve the documents.
func (s *Server) ServerMetadataHandler() http.Handler {
	return documentHandler(func() any { return s.ServerMetadata() })
}

// ResourceMetadataHandler serves the protected resource's document.
func (s *Server) ResourceMetadataHandler() http.Handler {
	return documentHandler(func() any { return s.ResourceMetadata() })
}

func documentHandler(doc func() any) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_ = json.NewEncoder(w).Encode(doc())
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError answers a protocol error with its body, anything else with
// server_error and nothing of the cause.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var perr *Error
	if !errors.As(err, &perr) {
		slog.ErrorContext(r.Context(), "oauth2 server: request failed", slog.String("error", err.Error()))
		perr = &Error{Code: "server_error", Status: http.StatusInternalServerError}
	}
	if perr.Code == CodeInvalidClient && r.Header.Get("Authorization") != "" {
		w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
	}
	writeJSON(w, perr.Status, perr)
}
