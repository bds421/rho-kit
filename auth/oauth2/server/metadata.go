package server

import (
	"net/url"
	"strconv"
	"strings"
)

// Well-known paths (RFC 8414 section 3, RFC 9728 section 3). The
// protected resource's document is at this path followed by the
// resource's own path.
const (
	ServerMetadataPath   = "/.well-known/oauth-authorization-server"
	ResourceMetadataPath = "/.well-known/oauth-protected-resource"
)

// ServerMetadata is the authorization server's metadata (RFC 8414).
type ServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint,omitempty"`
	RevocationEndpoint                string   `json:"revocation_endpoint,omitempty"`
	ScopesSupported                   []string `json:"scopes_supported,omitempty"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
	RevocationEndpointAuthMethods     []string `json:"revocation_endpoint_auth_methods_supported,omitempty"`
	ClientIDMetadataDocumentSupported bool     `json:"client_id_metadata_document_supported"`
	IssParameterSupported             bool     `json:"authorization_response_iss_parameter_supported"`
	ServiceDocumentation              string   `json:"service_documentation,omitempty"`
}

// ResourceMetadata is the protected resource's metadata (RFC 9728).
type ResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported,omitempty"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
	ResourceName           string   `json:"resource_name,omitempty"`
	ResourceDocumentation  string   `json:"resource_documentation,omitempty"`
}

// ServerMetadata is the authorization server's document.
func (s *Server) ServerMetadata() ServerMetadata {
	auth := []string{AuthNone, AuthBasic, AuthPost}
	m := ServerMetadata{
		Issuer: s.cfg.Issuer, AuthorizationEndpoint: s.cfg.AuthorizationEndpoint, TokenEndpoint: s.cfg.TokenEndpoint,
		RegistrationEndpoint: s.cfg.RegistrationEndpoint, RevocationEndpoint: s.cfg.RevocationEndpoint,
		ScopesSupported: s.cfg.Scopes, ResponseTypesSupported: []string{"code"},
		GrantTypesSupported: []string{GrantCode, GrantRefresh}, CodeChallengeMethodsSupported: []string{challengeMethodS256},
		TokenEndpointAuthMethodsSupported: auth, ClientIDMetadataDocumentSupported: s.fetch != nil,
		IssParameterSupported: true, ServiceDocumentation: s.cfg.Documentation,
	}
	if s.cfg.RevocationEndpoint != "" {
		m.RevocationEndpointAuthMethods = auth
	}
	return m
}

// ResourceMetadata is the protected resource's document.
func (s *Server) ResourceMetadata() ResourceMetadata {
	return ResourceMetadata{
		Resource: s.cfg.Resource, AuthorizationServers: []string{s.cfg.Issuer}, ScopesSupported: s.cfg.Scopes,
		BearerMethodsSupported: []string{"header"}, ResourceName: s.cfg.ResourceName, ResourceDocumentation: s.cfg.Documentation,
	}
}

// ResourceMetadataURL is where the resource's document is: the
// resource's origin, the well-known path, then the resource's path (RFC
// 9728 section 3.1).
func (s *Server) ResourceMetadataURL() string {
	u, err := url.Parse(s.cfg.Resource)
	if err != nil {
		return s.cfg.Issuer + ResourceMetadataPath
	}
	return u.Scheme + "://" + u.Host + ResourceMetadataPath + strings.TrimSuffix(u.Path, "/")
}

// Challenge is the WWW-Authenticate value of a 401 from the resource
// (RFC 9728 section 5.1), naming where its metadata is.
func (s *Server) Challenge() string {
	return "Bearer resource_metadata=" + strconv.Quote(s.ResourceMetadataURL())
}

// InvalidToken is the WWW-Authenticate value of a 401 for a token that
// is unknown, expired or revoked (RFC 6750 section 3.1).
func (s *Server) InvalidToken() string {
	return `Bearer error="invalid_token", resource_metadata=` + strconv.Quote(s.ResourceMetadataURL())
}

// InsufficientScope is the WWW-Authenticate value of a 403 for a call
// that needs scopes the token lacks (RFC 6750 section 3.1), naming every
// scope the call needs so the client asks for them at once.
func (s *Server) InsufficientScope(scopes []string) string {
	return `Bearer error="insufficient_scope", scope=` + strconv.Quote(strings.Join(scopes, " ")) +
		", resource_metadata=" + strconv.Quote(s.ResourceMetadataURL())
}
