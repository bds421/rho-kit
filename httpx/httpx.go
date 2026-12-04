package httpx

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bds421/rho-kit/core/v2/apperror"
	"github.com/bds421/rho-kit/core/v2/redact"
	"github.com/bds421/rho-kit/httpx/v2/internal/transportdefaults"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/net/http/httpguts"
)

// defaultMaxIdleConnsPerHost overrides the stdlib default of 2, which causes
// connection churn when a service makes many concurrent requests to a single
// downstream. 100 matches the typical service-to-service workload without
// being so large that misbehaving downstreams hog file descriptors.
const defaultMaxIdleConnsPerHost = transportdefaults.DefaultMaxIdleConnsPerHost

const minimumTLSVersion = transportdefaults.MinimumTLSVersion

// HTTP/2 limits applied by [NewServer] to TLS servers. Explicit limits keep
// the receive-frame and concurrent-stream budgets stable across Go releases.
const (
	defaultHTTP2MaxReadFrameSize     uint32 = 1 << 20
	defaultHTTP2MaxConcurrentStreams uint32 = 1000
)

// ClientOption configures the kit-wide HTTP client transport.
type ClientOption func(*clientConfig)

type clientConfig struct {
	idleConnTimeout time.Duration
	checkRedirect   func(*http.Request, []*http.Request) error
}

// ErrRedirectBlocked is returned by kit-created HTTP clients when a response
// attempts to redirect but redirect following was not explicitly enabled.
var ErrRedirectBlocked = errors.New("httpx: redirects are disabled by default")

// ErrRedirectLimitExceeded is returned when an explicitly-enabled redirect
// chain exceeds the configured hop limit.
var ErrRedirectLimitExceeded = errors.New("httpx: redirect limit exceeded")

// WithIdleConnTimeout sets the maximum amount of time an idle (keep-alive)
// connection will remain idle before closing itself. The stdlib default
// (90s) outlives many production load balancers' idle-connection cap (often
// 60s on AWS ALB, 30s on Cloudflare), so the LB closes the conn first and
// the client retries against a half-closed socket.
//
// Default 0 keeps the stdlib's 90s. Set to under your LB's cap (typically
// 30s–60s) so the client closes first.
func WithIdleConnTimeout(d time.Duration) ClientOption {
	if d < 0 {
		panic("httpx: WithIdleConnTimeout requires a non-negative duration")
	}
	return func(c *clientConfig) { c.idleConnTimeout = d }
}

// WithFollowRedirects enables bounded redirect following for kit-created HTTP
// clients. By default redirects are blocked with [ErrRedirectBlocked], which
// avoids surprising cross-host requests from internal service clients.
func WithFollowRedirects(maxHops int) ClientOption {
	if maxHops <= 0 {
		panic("httpx: WithFollowRedirects requires maxHops > 0")
	}
	return func(c *clientConfig) { c.checkRedirect = boundedRedirectPolicy(maxHops) }
}

func redirectPolicyOrDefault(policy func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	if policy != nil {
		return policy
	}
	return blockRedirect
}

func blockRedirect(_ *http.Request, _ []*http.Request) error {
	return ErrRedirectBlocked
}

func boundedRedirectPolicy(maxHops int) func(*http.Request, []*http.Request) error {
	return func(_ *http.Request, via []*http.Request) error {
		if len(via) > maxHops {
			return ErrRedirectLimitExceeded
		}
		return nil
	}
}

// newKitTransport clones http.DefaultTransport and applies kit-wide overrides.
// Processes that replace http.DefaultTransport with a custom RoundTripper
// (otelhttp wrappers, test doubles) cause the type assertion to fail; in that
// case fall back to a fresh *http.Transport with stdlib-style defaults so
// construction stays panic-free.
func cloneTLSConfigWithFloor(cfg *tls.Config, label string) *tls.Config {
	return transportdefaults.CloneTLSConfigWithFloor(cfg, label)
}

func newKitTransport(tlsConfig *tls.Config, cfg clientConfig) *http.Transport {
	return newKitTransportWithLabel(tlsConfig, cfg, "httpx: NewHTTPClient")
}

func newKitTransportWithLabel(tlsConfig *tls.Config, cfg clientConfig, label string) *http.Transport {
	return transportdefaults.New(tlsConfig, cfg.idleConnTimeout, label)
}

// NewHTTPClient returns an *http.Client with the given timeout and optional TLS
// configuration. When tlsConfig is non-nil the client trusts the internal CA,
// ensuring all inter-service HTTPS calls work under mTLS.
// Use this instead of &http.Client{} to avoid accidentally creating a client
// that cannot verify the internal PKI certificates or that hits the stdlib's
// MaxIdleConnsPerHost=2 perf cliff.
//
// The transport is cloned from http.DefaultTransport to inherit production
// defaults (idle connection management, TLS handshake timeout, proxy support).
// Use [WithIdleConnTimeout] to override the stdlib 90s idle-connection cap
// when fronting a load balancer with a tighter idle timeout.
func NewHTTPClient(timeout time.Duration, tlsConfig *tls.Config, opts ...ClientOption) *http.Client {
	if timeout <= 0 {
		panic("httpx: NewHTTPClient requires a positive timeout — pass an explicit upper bound to avoid hung requests")
	}
	var cfg clientConfig
	for _, opt := range opts {
		if opt == nil {
			panic("httpx: NewHTTPClient option must not be nil")
		}
		opt(&cfg)
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     newKitTransport(tlsConfig, cfg),
		CheckRedirect: redirectPolicyOrDefault(cfg.checkRedirect),
	}
}

// TracingClientOption configures the kit-tracing HTTP client. It accepts
// either a kit-level [ClientOption] (e.g. [WithIdleConnTimeout]) via
// [WithKitOption], or an OpenTelemetry transport option via [WithOTel].
//
// Why the wrapper? NewTracingHTTPClient threads two distinct option
// families through one variadic tail: the kit's [ClientOption] and
// the otel-http [otelhttp.Option]. The alternative — two separate
// slice arguments — would break the kit-wide options-only convention
// every other constructor uses. The wrapper adds one extra symbol
// per call site but keeps the constructor signature uniform.
type TracingClientOption func(*tracingClientConfig)

type tracingClientConfig struct {
	kit  clientConfig
	otel []otelhttp.Option
}

// WithKitOption wraps a kit [ClientOption] so it can be passed to
// [NewTracingHTTPClient].
func WithKitOption(opt ClientOption) TracingClientOption {
	if opt == nil {
		panic("httpx: WithKitOption requires a non-nil ClientOption")
	}
	return func(c *tracingClientConfig) { opt(&c.kit) }
}

// WithOTel wraps an [otelhttp.Option] so it can be passed to
// [NewTracingHTTPClient].
func WithOTel(opt otelhttp.Option) TracingClientOption {
	if opt == nil {
		panic("httpx: WithOTel requires a non-nil otelhttp.Option")
	}
	return func(c *tracingClientConfig) { c.otel = append(c.otel, opt) }
}

// NewTracingHTTPClient returns an *http.Client instrumented with OpenTelemetry
// spans for outbound requests. It uses the same TLS setup as NewHTTPClient.
//
// Redirects are blocked by default. Pass [WithKitOption] paired with
// [WithFollowRedirects] when a bounded redirect chain is intentional. Kit
// options ([WithIdleConnTimeout], …) are forwarded via [WithKitOption], and
// OpenTelemetry transport options via [WithOTel].
func NewTracingHTTPClient(timeout time.Duration, tlsConfig *tls.Config, opts ...TracingClientOption) *http.Client {
	if timeout <= 0 {
		panic("httpx: NewTracingHTTPClient requires a positive timeout — pass an explicit upper bound to avoid hung requests")
	}
	var cfg tracingClientConfig
	for _, opt := range opts {
		if opt == nil {
			panic("httpx: NewTracingHTTPClient option must not be nil")
		}
		opt(&cfg)
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     otelhttp.NewTransport(newKitTransportWithLabel(tlsConfig, cfg.kit, "httpx: NewTracingHTTPClient"), cfg.otel...),
		CheckRedirect: redirectPolicyOrDefault(cfg.kit.checkRedirect),
	}
}

// ServerOption customises the *http.Server returned by NewServer.
type ServerOption func(*http.Server)

// The server's timeouts; see [NewServer] for how they relate.
const (
	defaultReadHeaderTimeout = 5 * time.Second
	defaultReadTimeout       = 35 * time.Second
	defaultWriteTimeout      = 35 * time.Second
)

// WithReadTimeout overrides the default read timeout, the deadline for
// reading the whole request, headers and body, from its first byte.
//
// CONSTRAINT: ReadTimeout must be at least the per-request middleware
// timeout (typically `stack.WithTimeout`) plus ReadHeaderTimeout. A
// shorter one cuts a slow body read before the handler timeout: the
// read fails, net/http cancels the request, and the timeout middleware
// answers 408. If you raise the middleware timeout, raise this and
// [WithWriteTimeout] in lockstep. Routes that move large bodies take
// their own deadlines from `stack.WithStreamingRoutes` instead.
// Use 0 for no read deadline (ReadHeaderTimeout still bounds the headers).
func WithReadTimeout(d time.Duration) ServerOption {
	if d < 0 {
		panic("httpx: WithReadTimeout requires a non-negative duration")
	}
	return func(s *http.Server) { s.ReadTimeout = d }
}

// WithWriteTimeout overrides the default write timeout.
// Use 0 for WebSocket servers where pumps manage their own deadlines.
//
// CONSTRAINT: WriteTimeout must exceed any per-request middleware timeout
// (typically `stack.WithTimeout`) by enough margin to let the middleware
// write its 503 timeout response. The kit's `Default` stack uses 30s
// for the middleware and the server defaults to 35s, leaving 5s of
// margin. If you raise the middleware timeout, raise this and
// [WithReadTimeout] in lockstep.
func WithWriteTimeout(d time.Duration) ServerOption {
	if d < 0 {
		panic("httpx: WithWriteTimeout requires a non-negative duration")
	}
	return func(s *http.Server) { s.WriteTimeout = d }
}

// WithTLSConfig sets the server TLS configuration for mTLS. The config is
// cloned and normalized to the kit TLS floor before installation.
// When set, lifecycle.NewHTTPServer uses ListenAndServeTLS instead of ListenAndServe.
func WithTLSConfig(cfg *tls.Config) ServerOption {
	if cfg == nil {
		panic("httpx: WithTLSConfig requires a non-nil tls.Config")
	}
	owned := cloneTLSConfigWithFloor(cfg, "httpx: WithTLSConfig")
	return func(s *http.Server) {
		s.TLSConfig = cloneTLSConfigWithFloor(owned, "httpx: WithTLSConfig")
	}
}

// WithErrorLog sets the logger used by net/http for protocol errors (TLS
// handshake failures, connection-level read errors). When unset, NewServer
// routes ErrorLog through slog so client RemoteAddrs and other connection
// errors land in structured logs instead of plain stdout via the global
// "log" package.
func WithErrorLog(l *log.Logger) ServerOption {
	if l == nil {
		panic("httpx: WithErrorLog requires a non-nil logger")
	}
	return func(s *http.Server) { s.ErrorLog = l }
}

// dynamicDefaultHandler is a slog.Handler that forwards to whatever
// slog.Default() resolves to at the moment each record is handled. NewServer
// wires it into the server's ErrorLog so a slog.SetDefault performed after
// construction takes effect for connection-level error logs, instead of the
// handler being captured once at construction time.
type dynamicDefaultHandler struct{}

func (dynamicDefaultHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return slog.Default().Handler().Enabled(ctx, level)
}

func (dynamicDefaultHandler) Handle(ctx context.Context, r slog.Record) error {
	return slog.Default().Handler().Handle(ctx, r)
}

func (h dynamicDefaultHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h dynamicDefaultHandler) WithGroup(string) slog.Handler { return h }

// NewServer returns an *http.Server with safe production defaults: 5 s to
// read the headers, 35 s to read the whole request and to write the
// response, 60 s idle. The read and write timeouts are the stack's 30 s
// handler timeout plus the header read, so the handler timeout governs a
// request; see [WithReadTimeout]. Options may override individual fields.
//
// ErrorLog defaults to a slog-backed adapter so net/http's connection-level
// error messages (TLS handshake failures, peer-reset reads) flow through the
// structured logger rather than the global "log" package — without this,
// raw client RemoteAddrs leak to stdout and pollute SIEMs. The adapter
// resolves [slog.Default] per record, so a [slog.SetDefault] call made after
// NewServer (a common init ordering) still redirects connection-level errors
// to the new default handler instead of pinning the bootstrap one.
//
// When a TLS config is set (via [WithTLSConfig]), the returned server
// has [http.Server.HTTP2] configured with [defaultHTTP2MaxReadFrameSize] and
// [defaultHTTP2MaxConcurrentStreams]. Other caller-supplied HTTP/2 settings
// are preserved in an owned copy. Unless an option explicitly selects the
// protocols, TLS servers accept HTTP/1 and HTTP/2; net/http installs ALPN
// support when serving.
//
// Plaintext servers retain a nil TLSConfig so lifecycle code can distinguish
// them from TLS servers. Plaintext HTTP/2 remains an explicit opt-in through
// [http.Server.Protocols]; its HTTP/2 limits belong to the caller.
func NewServer(addr string, handler http.Handler, opts ...ServerOption) *http.Server {
	if addr == "" {
		panic("httpx: NewServer requires a non-empty addr")
	}
	if handler == nil {
		panic("httpx: NewServer requires a non-nil handler — net/http would otherwise serve http.DefaultServeMux and expose globally-registered handlers")
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadTimeout:       defaultReadTimeout,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		WriteTimeout:      defaultWriteTimeout,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1 MB
		ErrorLog:          slog.NewLogLogger(dynamicDefaultHandler{}, slog.LevelWarn),
	}
	for _, opt := range opts {
		if opt == nil {
			panic("httpx: NewServer option must not be nil")
		}
		opt(srv)
	}
	// Apply the fixed TLS HTTP/2 budgets after options without changing
	// caller-owned configuration or implicitly enabling plaintext HTTP/2.
	if srv.TLSConfig != nil {
		if srv.Protocols == nil {
			srv.Protocols = new(http.Protocols)
			srv.Protocols.SetHTTP1(true)
			srv.Protocols.SetHTTP2(true)
		}
		srv.TLSConfig = offerProtocols(srv.TLSConfig, srv.Protocols)
		var config http.HTTP2Config
		if srv.HTTP2 != nil {
			config = *srv.HTTP2
		}
		config.MaxReadFrameSize = int(defaultHTTP2MaxReadFrameSize)
		config.MaxConcurrentStreams = int(defaultHTTP2MaxConcurrentStreams)
		srv.HTTP2 = new(config)
	}
	return srv
}

// maxBodySize is the default JSON request body cap (1 MB) used by
// [DecodeJSON]. Middleware such as
// [github.com/bds421/rho-kit/httpx/middleware/maxbody.MaxBodySize] can
// only *tighten* the effective limit (stacked MaxBytesReaders honour the
// smallest cap); it cannot raise the DecodeJSON ceiling above 1 MB.
// Callers that need a larger JSON body must use [DecodeJSONWithLimit].
const maxBodySize = 1 << 20

// APIError is the standard error response envelope.
type APIError struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// WriteJSON writes a JSON response with the given status code, using the
// request-scoped logger from r.Context for write-failure reporting. If
// JSON marshalling fails, it returns a 500 with a safe error body.
//
// Error responses (4xx/5xx) automatically include Cache-Control: no-store to
// prevent CDNs or browsers from caching error states. Success responses do not
// set Cache-Control, allowing callers to set appropriate caching headers.
//
// The response is fully buffered before writing to allow correct error handling:
// if marshalling fails, a 500 can still be sent since no bytes have been written.
// For large paginated responses consider a streaming variant.
//
// Returns the first error encountered (marshal failure or socket write
// failure). The error is also logged at Warn level via the request-scoped
// logger; most handlers can ignore the return value.
//
// r may be nil in tests or for handlers that have no request to scope on;
// in that case [slog.Default] is used for write-failure logging.
func WriteJSON(w http.ResponseWriter, r *http.Request, status int, v any) error {
	logger := slog.Default()
	if r != nil {
		logger = Logger(r.Context(), logger)
	}
	// http.ResponseWriter.WriteHeader panics on out-of-range codes;
	// map to 500 so a buggy caller cannot take down the handler.
	if status < 100 || status > 999 {
		logger.Error("httpx: WriteJSON called with out-of-range status", "status", status)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	if status >= 400 {
		w.Header().Set("Cache-Control", "no-store")
	}
	buf, err := json.Marshal(v)
	if err != nil {
		logger.Warn("httpx: response marshal failed", redact.Error(err))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal error","code":"INTERNAL"}` + "\n"))
		return err
	}
	w.WriteHeader(status)
	if _, err = w.Write(buf); err != nil {
		logger.Warn("httpx: response write failed", redact.Error(err))
		return err
	}
	if _, err = w.Write([]byte("\n")); err != nil {
		logger.Warn("httpx: response write failed", redact.Error(err))
		return err
	}
	return nil
}

// WriteError writes a JSON error response with a machine-readable code
// derived from the HTTP status. Errors during the underlying write are
// logged via the request-scoped logger; the result is discarded so handlers
// that don't care about delivery can call this without ceremony.
func WriteError(w http.ResponseWriter, status int, msg string) {
	_ = WriteJSON(w, nil, status, APIError{Error: msg, Code: httpStatusToCode(status)})
}

// ParseID extracts a uint "id" path parameter from the request.
// Returns (0, false) for ID 0 since auto-increment databases never use it.
func ParseID(r *http.Request) (uint, bool) {
	if r == nil {
		return 0, false
	}
	idStr := r.PathValue("id")
	// Parse with strconv.IntSize so values that overflow the platform's uint
	// width are rejected rather than silently truncated. On 64-bit platforms
	// this is identical to width 64; on 32-bit platforms (GOARCH=arm, 386) a
	// value like 4294967297 now fails instead of wrapping to 1.
	id, err := strconv.ParseUint(idStr, 10, strconv.IntSize)
	if err != nil || id == 0 {
		return 0, false
	}
	return uint(id), true
}

// DecodeJSON reads and decodes a JSON request body with the default 1 MB
// size limit ([maxBodySize]). Returns false and writes an error response if
// decoding fails. Equivalent to [DecodeJSONWithLimit](w, r, dst, 1<<20).
//
// The request must carry exactly one JSON Content-Type header (application/json
// or a structured +json media type). This keeps the JSON boundary safe even
// when callers mount typed handlers without the full default middleware stack.
//
// Unknown fields in the JSON body are rejected (DisallowUnknownFields).
// This is intentional: strict parsing catches client-side typos early and
// prevents silent data loss. If forward-compatible parsing is needed (e.g.,
// for versioned APIs where clients may send newer fields), use a custom
// decoder without DisallowUnknownFields.
//
// Note: this replaces r.Body with an http.MaxBytesReader wrapper. Any
// subsequent reads of r.Body will go through the size-limited reader.
// Middleware MaxBytesReaders can only lower the effective cap further;
// they cannot raise it above 1 MB — use [DecodeJSONWithLimit] for a
// larger (or smaller) explicit ceiling.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	return DecodeJSONWithLimit(w, r, dst, maxBodySize)
}

// DecodeJSONWithLimit is [DecodeJSON] with an explicit body-size ceiling.
// maxBytes must be positive; non-positive values are treated as the
// default [maxBodySize] so a misconfigured caller cannot accidentally
// disable the DoS cap.
//
// Use this for endpoints that legitimately accept JSON larger than 1 MB
// (bulk imports, document payloads). Prefer keeping the default for
// ordinary request shapes.
func DecodeJSONWithLimit(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) bool {
	if maxBytes <= 0 {
		maxBytes = maxBodySize
	}
	if r == nil || r.Body == nil {
		WriteError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	if values := r.Header.Values("Content-Type"); len(values) != 1 || !IsJSONContentType(values[0]) {
		WriteError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			WriteError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		WriteError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	// Reject trailing data after the first JSON object. dec.More() only
	// detects continuation within an array/object stream, not a second
	// top-level value: bodies like `{"a":1} {"b":2}` slip past it. The
	// reliable check is to attempt one more decode and require io.EOF —
	// anything else means trailing content.
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		WriteError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

// IsJSONContentType reports whether value is a JSON media type.
//
// Accepts application/json and structured syntax suffixes such as
// application/problem+json and application/merge-patch+json. Parameters
// like charset are allowed.
func IsJSONContentType(value string) bool {
	if value == "" || !utf8.ValidString(value) || !httpguts.ValidHeaderFieldValue(value) {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false
	}
	mediaType = strings.ToLower(mediaType)
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

// statusCodeStrings maps an HTTP status code to the kit error-code
// string used in JSON problem-details bodies. The forward direction
// (apperror.Code → status) is canonicalised in
// [defaultHTTPStatus]; this is the reverse direction PLUS extra
// status codes the kit recognises but doesn't model as an apperror
// (MethodNotAllowed, RequestTimeout, PayloadTooLarge, etc).
//
// Table-driven so adding a status is one row, not an extra switch
// arm. Values stay consistent with the forward map: where an apperror
// Code exists for the status, we reuse string(apperror.Code...) so
// the two directions can't drift.
var statusCodeStrings = map[int]string{
	http.StatusBadRequest:            string(apperror.CodeValidation),
	http.StatusUnauthorized:          string(apperror.CodeAuthRequired),
	http.StatusForbidden:             string(apperror.CodeForbidden),
	http.StatusNotFound:              string(apperror.CodeNotFound),
	http.StatusMethodNotAllowed:      "METHOD_NOT_ALLOWED",
	http.StatusConflict:              string(apperror.CodeConflict),
	http.StatusRequestTimeout:        string(apperror.CodeTimeout),
	http.StatusRequestEntityTooLarge: string(apperror.CodePayloadTooLarge),
	http.StatusUnsupportedMediaType:  "UNSUPPORTED_MEDIA_TYPE",
	http.StatusUnprocessableEntity:   string(apperror.CodePermanent),
	http.StatusTooManyRequests:       string(apperror.CodeRateLimit),
	http.StatusBadGateway:            "BAD_GATEWAY",
	http.StatusServiceUnavailable:    string(apperror.CodeUnavailable),
	http.StatusInsufficientStorage:   string(apperror.CodeStorageFull),
}

func httpStatusToCode(status int) string {
	if s, ok := statusCodeStrings[status]; ok {
		return s
	}
	return "INTERNAL"
}

// offerProtocols makes a config that answers each handshake with its own
// config (GetConfigForClient, as a reloading certificate source does)
// offer the server's protocols. net/http adds them to NextProtos of its
// own copy of the server's config only, which such a handshake never
// sees: without this the server negotiates no protocol and every client
// falls back to HTTP/1.1, one request per connection. A config that names
// its protocols itself is left as it is.
func offerProtocols(cfg *tls.Config, protocols *http.Protocols) *tls.Config {
	if cfg.GetConfigForClient == nil || len(cfg.NextProtos) > 0 {
		return cfg
	}
	var offered []string
	if protocols.HTTP2() {
		offered = append(offered, "h2")
	}
	if protocols.HTTP1() {
		offered = append(offered, "http/1.1")
	}
	cfg = cfg.Clone()
	perHandshake := cfg.GetConfigForClient
	cfg.NextProtos = offered
	cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		handshake, err := perHandshake(hello)
		if err != nil || handshake == nil || len(handshake.NextProtos) > 0 {
			return handshake, err
		}
		handshake = handshake.Clone()
		handshake.NextProtos = offered
		return handshake, nil
	}
	return cfg
}
