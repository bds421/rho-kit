// asvs: V7.1.1, V7.4.1, V4.1.5
package auditlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"runtime/debug"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/trace"

	"github.com/bds421/rho-kit/core/v2/id"
	"github.com/bds421/rho-kit/core/v2/redact"
	"github.com/bds421/rho-kit/core/v2/secret"
)

// Event represents a single audit log entry.
//
// PrevHMAC and HMAC implement the tamper-evident chain documented in
// docs/audit/THREAT_MODEL.md §5.4. Both fields are populated by
// [Logger.LogE]; callers should leave them zero on input. The HMAC is
// computed over a canonical encoding of the event (see chain.go) keyed
// by the per-Logger chain key. PrevHMAC points at the previous record's
// HMAC, forming an append-only chain that [VerifyChain] (and
// [Logger.VerifyChain]) can validate.
//
// JSON: HMAC byte slices marshal to base64 by default. Callers reading
// audit records over the wire should decode accordingly.
type Event struct {
	ID        string          `json:"id"`
	Timestamp time.Time       `json:"timestamp"`
	Actor     string          `json:"actor"`                // user ID, service name, "system"
	Tenant    string          `json:"tenant,omitempty"`     // stable tenant identifier when applicable
	Action    string          `json:"action"`               // "create", "update", "delete", custom
	Resource  string          `json:"resource"`             // "users/123", "orders/456"
	Status    string          `json:"status"`               // "success", "failure", "denied"
	IPAddress string          `json:"ip_address,omitempty"` // client IP for compliance/security
	Metadata  json.RawMessage `json:"metadata,omitempty"`   // arbitrary context
	TraceID   string          `json:"trace_id,omitempty"`   // OpenTelemetry trace correlation
	// Format is the canonical encoding version. [FormatExactMetadata] binds the
	// exact metadata bytes and the version itself into the HMAC, so a store
	// cannot downgrade an event to the legacy (zero) encoding unnoticed.
	Format uint8 `json:"format,omitempty"`

	// PrevHMAC links this record to the previous chain entry. The first
	// event in a chain has a nil / all-zero PrevHMAC.
	PrevHMAC []byte `json:"prev_hmac,omitempty"`
	// HMAC is the tamper-evident tag computed at Append time. Mutation
	// of any field invalidates this tag; see [VerifyChain].
	HMAC []byte `json:"hmac,omitempty"`
}

const (
	// MaxEventIDBytes caps caller-supplied IDs. Logger-generated IDs are UUIDv7.
	MaxEventIDBytes = 36
	// MaxActorBytes caps the actor principal identifier.
	MaxActorBytes = 255
	// MaxTenantBytes caps the optional tenant identifier.
	MaxTenantBytes = 255
	// MaxActionBytes caps the action verb.
	MaxActionBytes = 255
	// MaxResourceBytes caps the resource identifier/path.
	MaxResourceBytes = 2048
	// MaxStatusBytes caps status values.
	MaxStatusBytes = 32
	// MaxIPAddressBytes caps textual IPv4/IPv6 addresses.
	MaxIPAddressBytes = 64
	// MaxTraceIDBytes caps OpenTelemetry trace IDs (32 lowercase hex chars).
	MaxTraceIDBytes = 32
	// MaxMetadataBytes caps structured metadata persisted with one event.
	MaxMetadataBytes = 64 << 10
)

const (
	StatusSuccess = "success"
	StatusFailure = "failure"
	StatusDenied  = "denied"
)

// ErrInvalidEvent marks an audit event that cannot safely be persisted.
var ErrInvalidEvent = errors.New("auditlog: invalid event")

// ErrLoggerClosed is returned by Logger operations after [Logger.Close]
// has zeroed the chain / cursor keys. Subsequent LogE / Query / VerifyChain
// calls fail fast with this error rather than appending unauthenticated
// records.
var ErrLoggerClosed = errors.New("auditlog: logger is closed")

// MaxPageLimit caps the per-page limit accepted by [Logger.List]. A
// caller mapping `?limit=1000000000` from a URL parameter would
// otherwise force the store to allocate huge slices and emit a giant
// LIMIT. Callers needing more must page using the signed cursor.
const MaxPageLimit = 10_000

// ErrLimitTooLarge is returned by [Logger.List] when the limit
// argument exceeds [MaxPageLimit].
var ErrLimitTooLarge = errors.New("auditlog: list limit exceeds MaxPageLimit")

// ErrLimitNegative is returned by [Logger.List] when the limit argument
// is negative. A negative limit's behaviour is Store-specific — the
// bundled [MemoryStore] treats limit <= 0 as a default-50 page, but a
// custom (e.g. postgres) Store might interpret it as "no limit" and
// stream the whole table into memory. Rejecting at the Logger keeps
// every Store implementation safe from caller-controlled unbounded
// scans without depending on Store-side defensive code.
var ErrLimitNegative = errors.New("auditlog: list limit must not be negative")

func cloneEvent(event Event) Event {
	if event.Metadata != nil {
		event.Metadata = append(json.RawMessage(nil), event.Metadata...)
	}
	if event.PrevHMAC != nil {
		event.PrevHMAC = append([]byte(nil), event.PrevHMAC...)
	}
	if event.HMAC != nil {
		event.HMAC = append([]byte(nil), event.HMAC...)
	}
	return event
}

func cloneEvents(events []Event) []Event {
	if events == nil {
		return nil
	}
	out := make([]Event, len(events))
	for i, event := range events {
		out[i] = cloneEvent(event)
	}
	return out
}

// ValidateEvent enforces the audit-event persistence contract shared by Logger
// and bundled stores. It rejects missing required fields, unbounded text,
// control/whitespace-bearing tokens, malformed IP/trace IDs, and oversized or
// invalid JSON metadata.
func ValidateEvent(event Event) error {
	if event.Timestamp.IsZero() {
		return fmt.Errorf("%w: timestamp must not be zero", ErrInvalidEvent)
	}
	if err := validateTokens(event); err != nil {
		return err
	}
	if err := validateStatus(event.Status); err != nil {
		return err
	}
	if event.IPAddress != "" && !validIPAddress(event.IPAddress) {
		return fmt.Errorf("%w: ip_address is invalid", ErrInvalidEvent)
	}
	if event.TraceID != "" && (len(event.TraceID) != MaxTraceIDBytes || !isLowerHex(event.TraceID)) {
		return fmt.Errorf("%w: trace_id must be 32 lowercase hex characters", ErrInvalidEvent)
	}
	if len(event.Metadata) > MaxMetadataBytes {
		return fmt.Errorf("%w: metadata exceeds maximum length", ErrInvalidEvent)
	}
	if len(event.Metadata) > 0 && !json.Valid(event.Metadata) {
		return fmt.Errorf("%w: metadata must be valid JSON", ErrInvalidEvent)
	}
	return nil
}

// validateTokens checks the event's identifying tokens; the tenant is
// optional.
func validateTokens(event Event) error {
	if err := validateRequiredToken("id", event.ID, MaxEventIDBytes); err != nil {
		return err
	}
	if err := validateRequiredToken("actor", event.Actor, MaxActorBytes); err != nil {
		return err
	}
	if event.Tenant != "" {
		if err := validateRequiredToken("tenant", event.Tenant, MaxTenantBytes); err != nil {
			return err
		}
	}
	if err := validateRequiredToken("action", event.Action, MaxActionBytes); err != nil {
		return err
	}
	return validateRequiredToken("resource", event.Resource, MaxResourceBytes)
}

func validIPAddress(s string) bool {
	if len(s) > MaxIPAddressBytes || !utf8.ValidString(s) {
		return false
	}
	_, err := netip.ParseAddr(s)
	return err == nil
}

// Store is the append-only persistence interface for audit events.
type Store interface {
	// AppendChained reads the newest event (the chain head), calls build
	// with it, and persists the resulting event atomically under a
	// per-store lock. build receives the zero Event on an empty chain; the
	// Logger chains from head.HMAC and checks which chain key sealed the
	// head, so a replica never seals with a key older than the one the
	// chain has rotated to. Logger.LogE uses this to extend the
	// tamper-evident chain without holding its own mutex across
	// user-supplied Store code.
	//
	// Implementations MUST hold their internal lock across the read-head
	// / call-build / persist sequence so two concurrent appenders cannot
	// observe the same head and produce a forked chain. The supplied
	// build function may return an error to abort the append (e.g. for
	// per-event validation); the Store must NOT persist the resulting
	// event in that case.
	AppendChained(ctx context.Context, build func(head Event) (Event, error)) error

	// Query returns events matching the filter, ordered by timestamp descending.
	// Returns the next cursor for pagination (empty string if no more results).
	// The cursor returned here is a raw store-level cursor; [Logger.List]
	// wraps it with a signed envelope before exposing it to callers.
	//
	// Ownership: each returned Event (including Metadata and HMAC slices)
	// MUST be caller-owned — deep-copied or freshly decoded so mutations by
	// the caller cannot affect store internals or other Query results.
	// [Logger.List] relies on this contract and does not re-clone.
	//
	// Query order is for user-facing list views only. It MUST NOT be
	// relied on for chain integrity: see [Store.RangeChain] for
	// append-order traversal.
	Query(ctx context.Context, filter Filter, cursor string, limit int) ([]Event, string, error)

	// RangeChain calls fn for every event in append order (oldest first),
	// regardless of timestamp. Used exclusively by [Logger.VerifyChain]
	// so chain integrity does not depend on caller-supplied
	// [Event.Timestamp] values — a service that backfills a historical
	// event with an older timestamp would otherwise break chain
	// verification under Query's timestamp ordering, even though the
	// HMAC chain is intact.
	//
	// Implementations MUST iterate in the same order events were
	// appended via [Store.AppendChained]. Postgres-backed stores
	// typically scan by a monotonic SERIAL column; the bundled
	// [MemoryStore] iterates its append slice. Returning fn's error
	// stops iteration immediately. A store that persists derived search
	// text returns [ErrChainBroken] for a row whose text fails
	// [SearchTextConsistent].
	RangeChain(ctx context.Context, fn func(Event) error) error

	// LastHMAC returns the HMAC of the most recently appended event, or an
	// empty / all-zero slice if the store is empty.
	//
	// SPI note: this method is intentionally part of the required Store
	// surface even though [Logger] never calls it on the LogE hot path
	// (LogE uses AppendChained). It exists so operator tooling, chain
	// inspectors, and custom verifiers can type against Store without a
	// separate optional interface. Moving it to an extension interface
	// would be a breaking change; treat it as a mandatory, callerless SPI
	// for third-party Stores. Implementations must be safe for concurrent
	// reads.
	LastHMAC(ctx context.Context) ([]byte, error)
}

// Filter controls which events are returned by Query.
type Filter struct {
	Actor     string
	Tenant    string
	Action    string
	Resource  string
	Since     time.Time
	Until     time.Time
	IPAddress string
	// Search keeps events whose [SearchText] contains it, ignoring case
	// (actor, action, resource, metadata values). At most
	// [MaxSearchBytes]; empty keeps every event.
	Search string
}

// Logger wraps a Store with convenience methods and automatic field
// population. Each Logger holds two HMAC keys:
//
//   - chainKey signs each event into the append-only chain. Mutation of
//     any persisted field breaks the chain and is detectable via
//     [Logger.VerifyChain] / [VerifyChain].
//   - cursorKey signs pagination cursors handed to callers. An attacker
//     cannot forge a cursor to skip events without the key.
//
// Both keys are required (≥32 bytes); [New] panics if either is missing.
// Chain serialization is delegated to [Store.AppendChained]: the Store
// holds its own per-store lock across the read-tail / compute-HMAC /
// persist callback so two concurrent appenders cannot observe the same
// PrevHMAC and produce a chain fork.
//
// Safe for concurrent use — Log / LogE / List / VerifyChain can be
// called from many goroutines. Close coordinates with in-flight LogE
// callbacks via secret.String.Use's internal lock plus an empty-key
// check inside the chained build, so an append cannot complete with a
// zeroed chainKey (see [Logger.Close]).
type Logger struct {
	store     Store
	logger    *slog.Logger
	dropped   prometheus.Counter
	dropTotal atomic.Uint64
	onDrop    func(ctx context.Context, event Event, err error)

	// chainKey wraps the HMAC key for the tamper-evident chain in
	// [secret.String] so the bytes can be zeroed at shutdown via
	// [Logger.Close] and never linger on the heap as a long-lived
	// []byte. Reveal-into-local happens inside the closure passed
	// to [computeHMACWithKey].
	chainKey    *secret.String
	chainKeyLen int
	// chainKeyID names chainKey once [WithChainKeys] set it; empty for
	// the unkeyed [WithChainKey].
	chainKeyID string
	// olderChainKeys verify records sealed before a rotation, newest first.
	olderChainKeys []namedKey
	// nextChainKeys are newer than chainKey, newest first: verified, and
	// sealed with once another replica rotated the chain head to one.
	nextChainKeys []namedKey
	cursors       signedCursor
	closed        atomic.Bool
	// retryUnknownHead is how long an append outside a transaction waits
	// to try once more after ErrChainHeadUnknown (WithUnknownHeadRetry).
	retryUnknownHead time.Duration
}

// newAuditID is the package-level hook tests swap to install a
// deterministic event ID. Production code reads through this
// indirection rather than calling [id.New] directly so chain-HMAC
// fixtures stay stable across runs.
var newAuditID = id.New

// Option configures a Logger.
type Option func(*Logger)

// WithUnknownHeadRetry makes an append that runs outside a transaction wait
// d and try once more when it fails with [ErrChainHeadUnknown], as after a
// rotation another replica records first. It covers appends [Logger.LogE]
// makes on its own and those it queued after a transaction ended; an
// append inside a transaction never waits, since it would hold the
// transaction and the chain lock. The wait ends early with the append's
// context, so with infra/sqldb/pgx set Config.AfterEndTimeout above d. An
// outermost InTx whose queued append waits returns up to
// min(d, Config.AfterEndTimeout) later.
func WithUnknownHeadRetry(d time.Duration) Option {
	return func(l *Logger) { l.retryUnknownHead = d }
}

// WithDroppedCounter registers a Prometheus counter that is incremented
// each time the underlying Store fails to persist an event. Without
// this, drops are only visible in the slog stream — operators who alert
// on counter rates miss compliance-affecting drops entirely.
func WithDroppedCounter(c prometheus.Counter) Option {
	return func(l *Logger) { l.dropped = c }
}

// WithOnDrop registers a callback invoked each time the underlying
// Store returns an error from Append. The callback runs in the calling
// goroutine; keep it fast or schedule its own goroutine. Use this to
// hand-off to a fallback sink (file, in-memory ring buffer, alerter). Its
// ctx keeps the append's values but is not canceled with it, so the
// callback can still do I/O after a deadline ran out.
func WithOnDrop(fn func(ctx context.Context, event Event, err error)) Option {
	return func(l *Logger) { l.onDrop = fn }
}

// DroppedCount returns the process-local count of drop events. Useful
// in tests; in production use the Prometheus counter from
// [WithDroppedCounter].
func (l *Logger) DroppedCount() uint64 {
	return l.dropTotal.Load()
}

// WithLogger sets the slog logger for error reporting. A nil logger is
// normalized to [slog.Default] so test wiring stays ergonomic; the audit
// logger never holds a nil slog.Logger.
func WithLogger(l *slog.Logger) Option {
	return func(a *Logger) {
		if l == nil {
			a.logger = slog.Default()
			return
		}
		a.logger = l
	}
}

// WithChainKey configures the HMAC key used to build the tamper-evident
// chain. The key must be at least [MinChainKeyLen] (32) bytes; [New]
// panics if no key (or a too-short key) is supplied. To rotate, use
// [WithChainKeys]; events sealed here verify under the [ChainKey] with the
// same bytes.
//
// Wire across processes: every replica that appends to the same store
// must share the same chainKey. Source it from KMS / config secrets;
// never let each pod mint its own random key.
func WithChainKey(key []byte) Option {
	return func(a *Logger) {
		a.chainKey = secret.New(key)
		a.chainKeyLen = len(key)
	}
}

// WithCursorKey configures the HMAC key used to sign pagination cursors
// returned by [Logger.List]. The key must be at least [MinCursorKeyLen]
// (32) bytes; [New] panics if no key (or a too-short key) is supplied.
//
// Cursors are signed so an attacker cannot guess / forge cursors to skip
// records or enumerate IDs. The cursor key is independent of the chain
// key so the two can be rotated separately.
func WithCursorKey(key []byte) Option {
	return func(a *Logger) {
		a.cursors = signedCursor{key: secret.New(key), keyLen: len(key)}
	}
}

// WithCursorKeys rotates the cursor key: newest signs every cursor, and a
// cursor signed by newest or one of older is accepted, so pagination in
// flight survives the rotation. Drop an older key once its cursors have
// expired from use. Every key must be at least [MinCursorKeyLen] bytes;
// [New] panics otherwise.
func WithCursorKeys(newest []byte, older ...[]byte) Option {
	return func(a *Logger) {
		WithCursorKey(newest)(a)
		for _, k := range older {
			if len(k) < MinCursorKeyLen {
				panic(fmt.Sprintf("auditlog: every cursor key must be at least %d bytes", MinCursorKeyLen))
			}
			a.cursors.older = append(a.cursors.older, secret.New(k))
		}
	}
}

// New creates an audit Logger backed by the given Store.
//
// Both [WithChainKey] and [WithCursorKey] are required. New panics
// (fail-fast at startup, per AGENTS.md) if either key is missing or
// shorter than 32 bytes; this prevents silently shipping an audit log
// without tamper-evidence or with forgeable cursors.
func New(store Store, opts ...Option) *Logger {
	if store == nil {
		panic("auditlog: New store must not be nil")
	}
	l := &Logger{
		store:  store,
		logger: slog.Default(),
	}
	for _, o := range opts {
		if o == nil {
			panic("auditlog: New option must not be nil")
		}
		o(l)
	}
	if l.chainKeyLen < MinChainKeyLen {
		panic(fmt.Sprintf("auditlog: chain key must be at least %d bytes — pass WithChainKey", MinChainKeyLen))
	}
	ring, _ := l.keyRing()
	seen := map[string]bool{}
	for _, k := range ring {
		if k.id != "" && seen[k.id] {
			panic(fmt.Sprintf("auditlog: chain key ID %q is listed twice", k.id))
		}
		seen[k.id] = true
	}
	if l.cursors.keyLen < MinCursorKeyLen {
		panic(fmt.Sprintf("auditlog: cursor key must be at least %d bytes — pass WithCursorKey", MinCursorKeyLen))
	}
	return l
}

// Close zeroes the chain and cursor HMAC keys held by the Logger.
// Subsequent calls to [Logger.LogE], [Logger.List], or
// [Logger.VerifyChain] return [ErrLoggerClosed]. Idempotent — calling
// Close after the Logger is already closed is a no-op.
//
// Close does not touch the underlying [Store]; close that separately
// if it owns connections / file handles.
//
// Race-safety: LogE re-reads the closed flag inside the AppendChained
// build callback AND inspects the snapshot it receives from
// chainKey.Use. If Close.Zero happens between the closed-load and the
// snapshot, the snapshot is empty; LogE treats that as
// [ErrLoggerClosed] and aborts the append, so no event signed with
// zeroed key material can ever reach the store.
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	if !l.closed.CompareAndSwap(false, true) {
		return nil
	}
	if l.chainKey != nil {
		l.chainKey.Zero()
	}
	if l.cursors.key != nil {
		l.cursors.key.Zero()
	}
	for _, keys := range [][]namedKey{l.olderChainKeys, l.nextChainKeys} {
		for _, k := range keys {
			k.key.Zero()
		}
	}
	for _, k := range l.cursors.older {
		k.Zero()
	}
	return nil
}

// Log appends an audit event. Auto-populates ID, Timestamp, and TraceID if empty.
// Errors are logged but not returned — audit logging must not break the caller.
//
// FR-083 [MED]: services that need fail-on-drop semantics (compliance
// audit trails, financial events) should use [Logger.LogE] instead.
// LogE returns the underlying store error so callers can refuse the
// originating action when persistence fails, with one exception: inside an
// infra/sqldb/pgx Pool.InTx only a success appended before the commit can
// fail the change; refusals, failures and successes deferred past the
// commit surface only as drops (log, counter, [WithOnDrop]). A service
// that must fail on those logs them outside InTx or acts in WithOnDrop.
// The fire-and-forget Log remains the right primitive for high-volume
// best-effort logging.
func (l *Logger) Log(ctx context.Context, event Event) {
	_ = l.LogE(ctx, event)
}

// LogE appends an audit event and returns the underlying store
// error. Use this when persistence is part of the request's success
// criterion — e.g. financial / compliance events that must not
// silently drop; inside Pool.InTx that holds for a success appended
// before the commit only (below). The drop hook + counter still fire on
// failure so monitoring stays in place.
//
// Chain construction (read-head / compute-HMAC / persist) is delegated
// to [Store.AppendChained] so the Logger no longer holds a global mutex
// across user-supplied Store code. Caller-supplied PrevHMAC / HMAC
// fields on the input event are ignored — they are always recomputed
// from the store's current head inside the chained build callback.
//
// The event is sealed with the sealing key after its rotation marker, or
// with a newer [WithNextChainKeys] key the head is already sealed by. A
// head no configured key sealed refuses the append with
// [ErrChainHeadUnknown].
//
// Inside a transaction whose Store is a [TxHooks] (auditlog/postgres in an
// infra/sqldb/pgx Pool.InTx), LogE queues the event and returns nil:
//
//   - A success event is appended in that transaction right before it
//     commits, as its last statement, so the chain lock is held only from
//     that append to COMMIT and the entry commits or rolls back with the
//     change. A failed append rolls the change back and is returned by the
//     InTx. It runs after all other work queued before the commit, so no
//     lock is taken while it holds the chain lock. When the head is sealed
//     by a key this Logger does not hold ([ErrChainHeadUnknown]), or the
//     Store cannot append in this transaction ([ErrCannotJoin], such as a
//     Postgres transaction that is not READ COMMITTED), it does not wait or
//     fail inside the transaction: the entry is appended right after the
//     change commits instead (not at all on a rollback), with
//     [WithUnknownHeadRetry], so in that case it is written after the
//     change, not with it. A COMMIT that fails, also one whose outcome is
//     unknown because the connection was lost, drops such an entry, though
//     the change may have committed.
//   - Any other status is appended right after the transaction ends, on
//     commit and on rollback alike, so a change that rolls back still
//     leaves its refusal or failure on record, and no second connection is
//     taken while the transaction holds one.
//
// A before-commit append that fails rolls the change back and is returned
// by the InTx. An after-end append that fails is logged and counted as a
// drop ([WithDroppedCounter], [WithOnDrop]) but not returned: InTx answers
// with the transaction's own outcome, so a committed change is not
// reported as failed and retried. A crash between the end of the transaction and an after-end
// append loses that entry.
//
// Outside such a transaction a success event appends inside the
// transaction [Join] put into ctx, when the Store supports it, and must
// then be its last statement; any other status appends on its own, and
// once a joined append took the chain lock it fails at once with
// [ErrChainHeld] rather than wait for the lock.
func (l *Logger) LogE(ctx context.Context, event Event) error {
	if l.closed.Load() {
		return ErrLoggerClosed
	}
	if event.Action == RotationAction {
		return fmt.Errorf("%w: action %q is reserved for rotation markers", ErrInvalidEvent, RotationAction)
	}
	if hooks, ok := l.store.(TxHooks); ok {
		prepared, err := l.prepareEvent(ctx, event)
		if err != nil {
			return err
		}
		if l.queue(ctx, hooks, prepared) {
			return nil
		}
	}
	ctx, err := detached(ctx, event)
	if err != nil {
		return l.reportAppend(ctx, event, err)
	}
	event, err = l.prepareEvent(ctx, event)
	if err != nil {
		return err
	}
	if _, joined := Joined(ctx); joined {
		return l.reportAppend(ctx, event, l.appendChain(ctx, event))
	}
	return l.appendOutside(ctx, event)
}

// queue hands a prepared event to the transaction ctx carries, reporting
// whether it took it.
func (l *Logger) queue(ctx context.Context, hooks TxHooks, event Event) bool {
	afterEnd := func(onlyCommitted bool) func(context.Context, bool) error {
		return func(ctx context.Context, committed bool) error {
			if onlyCommitted && !committed {
				return nil
			}
			// The transaction has ended: a failed append is reported as a
			// drop (log, counter, WithOnDrop) and not returned, so InTx
			// answers with the transaction's own outcome and a committed
			// change is not taken for a failed one.
			_ = l.appendOutside(withoutJoin(ctx), event)
			return nil
		}
	}
	if event.Status != StatusSuccess {
		return hooks.AfterEnd(ctx, afterEnd(false))
	}
	return hooks.BeforeCommit(ctx, func(txCtx context.Context) error {
		err := l.appendChain(txCtx, event)
		// Neither waiting for a key nor a transaction the store cannot
		// append in is a reason to fail the change.
		deferrable := errors.Is(err, ErrChainHeadUnknown) || errors.Is(err, ErrCannotJoin)
		if deferrable && hooks.AfterEnd(txCtx, afterEnd(true)) {
			return nil
		}
		return l.reportAppend(txCtx, event, err)
	})
}

// appendOutside appends outside any transaction, once more after
// WithUnknownHeadRetry when the head is sealed by a key it does not hold.
func (l *Logger) appendOutside(ctx context.Context, event Event) error {
	err := l.appendChain(ctx, event)
	if errors.Is(err, ErrChainHeadUnknown) && l.retryUnknownHead > 0 {
		wait := time.NewTimer(l.retryUnknownHead)
		select {
		case <-wait.C:
			err = l.appendChain(ctx, event)
		case <-ctx.Done():
			wait.Stop()
			err = errors.Join(err, ctx.Err())
		}
	}
	return l.reportAppend(ctx, event, err)
}

// appendChain appends a prepared event, recording a rotation marker first
// when the chain key is due to rotate.
func (l *Logger) appendChain(ctx context.Context, event Event) error {
	err := l.appendSealed(ctx, event, false)
	for attempt := 1; errors.Is(err, errRotationDue) && attempt < maxRotationAttempts; attempt++ {
		var marker Event
		if marker, err = l.prepareEvent(ctx, l.rotationMarker()); err == nil {
			if err = l.recordRotation(ctx, marker); err == nil {
				err = l.appendSealed(ctx, event, false)
			}
		}
	}
	if errors.Is(err, errRotationDue) {
		err = fmt.Errorf("auditlog: the chain head kept moving to an older chain key: %w", ErrChainBroken)
	}
	return err
}

// prepareEvent fills and normalizes the fields the HMAC covers.
func (l *Logger) prepareEvent(ctx context.Context, event Event) (Event, error) {
	if event.ID == "" {
		event.ID = newAuditID()
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}
	// The HMAC must cover the exact timestamp every supported Store can return.
	// PostgreSQL timestamptz is microsecond-precision; normalize before signing
	// so a persisted event verifies after a database round trip. This does not
	// change canonicalEvent's byte layout, only the accepted stored precision.
	event.Timestamp = event.Timestamp.UTC().Truncate(time.Microsecond)
	// JSONB stores re-serialize metadata (key order, whitespace, number
	// formatting). Canonicalize before signing so the bytes covered by the
	// HMAC match what scanEvent reads back from Postgres.
	if len(event.Metadata) > 0 {
		canonical, err := canonicalizeJSONMetadata(event.Metadata)
		if err != nil {
			return Event{}, fmt.Errorf("auditlog: metadata: %w", err)
		}
		event.Metadata = canonical
	}
	event.Format = FormatExactMetadata
	if event.TraceID == "" {
		event.TraceID = extractTraceID(ctx)
	}
	event = cloneEvent(event)
	// Discard any caller-supplied chain fields; the Logger is the sole
	// authority on chain HMACs.
	event.PrevHMAC = nil
	event.HMAC = nil
	return event, nil
}

// appendSealed chains event onto the store's head. Build errors, including
// the internal rotation sentinels, come back unwrapped; store errors are
// wrapped.
func (l *Logger) appendSealed(ctx context.Context, event Event, marker bool) error {
	var buildErr error
	err := l.store.AppendChained(ctx, func(head Event) (Event, error) {
		sealed, err := l.seal(event, head, marker)
		buildErr = err
		return sealed, err
	})
	switch {
	case err == nil:
		return nil
	case buildErr != nil:
		return buildErr
	default:
		return fmt.Errorf("auditlog: append event: %w", err)
	}
}

func (l *Logger) seal(event Event, head Event, marker bool) (Event, error) {
	// Re-check the closed flag inside the chained callback so a
	// concurrent Close that wipes chainKey cannot race a HMAC
	// computation over zeroed key material.
	if l.closed.Load() {
		return Event{}, ErrLoggerClosed
	}
	key, err := l.sealingKey(head, marker)
	if err != nil {
		return Event{}, err
	}
	event.PrevHMAC = nil
	if len(head.HMAC) > 0 {
		event.PrevHMAC = append([]byte(nil), head.HMAC...)
	}
	var mac []byte
	key.key.Use(func(k []byte) {
		// If Close.Zero ran between the closed-load above and this
		// snapshot, k is empty: never persist an event signed with
		// nil/zero key material, which would silently break VerifyChain
		// at shutdown boundaries (H2-003).
		if len(k) > 0 {
			mac = computeKeyedHMAC(k, key.id, event)
		}
	})
	if mac == nil {
		return Event{}, ErrLoggerClosed
	}
	event.HMAC = mac
	if err := ValidateEvent(event); err != nil {
		return Event{}, err
	}
	return event, nil
}

// reportAppend logs and counts a failed append as a drop and returns err.
func (l *Logger) reportAppend(ctx context.Context, event Event, err error) error {
	if err == nil {
		return nil
	}
	l.logger.Error("auditlog: failed to append event",
		redact.Error(err),
		redact.String("event_id", event.ID),
		redact.String("action", event.Action),
	)
	l.recordDrop(ctx, event, err)
	return err
}

func (l *Logger) recordDrop(ctx context.Context, event Event, err error) {
	l.dropTotal.Add(1)
	if l.dropped != nil {
		l.dropped.Inc()
	}
	// Not canceled with the append: a drop after a deadline, such as an
	// after-end append's, must still let the handler do I/O.
	l.callOnDrop(context.WithoutCancel(ctx), event, err)
}

func (l *Logger) callOnDrop(ctx context.Context, event Event, err error) {
	if l.onDrop == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			logger := l.logger
			if logger == nil {
				logger = slog.Default()
			}
			attrs := []any{
				redact.Panic(r),
				"stack", string(debug.Stack()),
			}
			if isSafeLogToken(event.ID, MaxEventIDBytes) {
				attrs = append(attrs, redact.String("event_id", event.ID))
			}
			logger.Error("auditlog: OnDrop callback panicked",
				attrs...,
			)
		}
	}()
	l.onDrop(ctx, event, err)
}

// LogAction is a convenience method for logging simple events without metadata.
func (l *Logger) LogAction(ctx context.Context, actor, action, resource, status string) {
	l.Log(ctx, Event{
		Actor:    actor,
		Action:   action,
		Resource: resource,
		Status:   status,
	})
}

// Query returns events matching the filter using HMAC-signed cursors.
//
// The cursor argument must be either empty (first page) or a value produced
// by a previous Query call against this logger. Forged, truncated, or
// foreign-signed cursors are rejected before the underlying Store is
// consulted; the returned error wraps [ErrInvalidCursor] so callers can
// distinguish tamper attempts from Store I/O failures.
//
// The returned next-page cursor is itself signed with the Logger's cursor
// key, so an attacker who captures a cursor cannot mint adjacent ones to
// skip records or enumerate IDs.
func (l *Logger) List(ctx context.Context, filter Filter, cursor string, limit int) ([]Event, string, error) {
	if l.closed.Load() {
		return nil, "", ErrLoggerClosed
	}
	if limit < 0 {
		return nil, "", ErrLimitNegative
	}
	if limit > MaxPageLimit {
		return nil, "", ErrLimitTooLarge
	}
	if len(filter.Search) > MaxSearchBytes {
		return nil, "", ErrSearchTooLong
	}
	rawCursor, err := l.cursors.decodeCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	events, next, err := l.store.Query(ctx, filter, rawCursor, limit)
	if err != nil {
		return nil, "", err
	}
	signed := l.cursors.encodeCursor(next)
	// Store.Query returns caller-owned copies (see Store interface);
	// do not re-clone here — that doubled allocations on every page.
	return events, signed, nil
}

// VerifyChain re-reads every event from the underlying store and
// validates the tamper-evident HMAC chain end-to-end. It returns nil
// for an empty store (degenerate-valid chain).
//
// VerifyChain streams the store via [Store.RangeChain], which yields
// events in append order (oldest first) regardless of timestamp.
// Memory is bounded to one event in flight. At each step it confirms:
//
//  1. The recomputed HMAC over the canonical encoding of the event
//     (using event.PrevHMAC + event-without-HMAC) equals event.HMAC.
//  2. The chain link is intact: event[i].PrevHMAC must equal
//     event[i-1].HMAC for i > 0.
//  3. The first (oldest) event has an empty or zero PrevHMAC — i.e.
//     the chain has a valid genesis.
//
// Using append order (not timestamp order) means a service that
// backfills a historical entry, or one whose clock skews backwards,
// still has a verifiable chain — the previous timestamp-ordered
// implementation could reject a valid chain in either case.
//
// VerifyChain returns a wrapped [ErrChainBroken] at the first tamper
// site it detects, or any underlying Store I/O error. Successful
// return means every record's HMAC matches its content AND every
// record's PrevHMAC links to the previous record's HMAC.
func (l *Logger) VerifyChain(ctx context.Context) error {
	return l.VerifyChainFrom(ctx, nil)
}

// VerifyChainFrom is the retention-aware sibling of [Logger.VerifyChain].
// It streams the store and validates the same tamper-evident HMAC chain,
// but anchors the head to a caller-supplied watermark instead of
// requiring a genesis (empty/zero) PrevHMAC on the first (oldest) event.
//
// A watermark is the HMAC of the last event removed from the head of the
// chain by a retention sweep ([RetentionRecord.Watermark]). After the first
// retention run the surviving oldest event's PrevHMAC points at a
// now-deleted record, which [Logger.VerifyChain] rejects as
// [ErrChainBroken] forever; passing that deleted record's HMAC here lets
// verification accept the truncated head.
//
// Watermark semantics mirror the standalone [VerifyChainFrom]:
//
//   - An empty or nil watermark requires a genesis head — i.e.
//     VerifyChainFrom(ctx, nil) is identical to [Logger.VerifyChain](ctx).
//   - A non-empty watermark requires the first event's PrevHMAC to equal
//     it (constant-time). Per-event HMAC recomputation and the internal
//     link checks are unchanged, so tamper-evidence is not weakened.
//
// Returns [ErrLoggerClosed] if the logger has been closed.
func (l *Logger) VerifyChainFrom(ctx context.Context, watermark []byte) error {
	_, err := l.Verify(ctx, Verification{Watermark: watermark})
	return err
}

// Verify streams the store in append order through the checks of
// [VerifyChainKeys] with every configured chain key, and returns the head
// to keep as the next [Verification.Anchor]. Returns [ErrLoggerClosed] if
// the logger has been closed.
func (l *Logger) Verify(ctx context.Context, v Verification) (Head, error) {
	keys, sealing, err := l.chainKeysForVerify()
	if err != nil {
		return Head{}, err
	}
	defer clearKeys(keys)
	return verifyStore(ctx, l.store, keys, sealing, v)
}

// chainKeysForVerify reveals every chain key for one verification; the
// caller clears them with clearKeys.
func (l *Logger) chainKeysForVerify() ([]ChainKey, int, error) {
	if l.closed.Load() {
		return nil, 0, ErrLoggerClosed
	}
	keys, sealing := l.revealChainKeys()
	for _, k := range keys {
		if len(k.Key) == 0 {
			clearKeys(keys)
			return nil, 0, ErrLoggerClosed
		}
	}
	return keys, sealing, nil
}

func clearKeys(keys []ChainKey) {
	for _, k := range keys {
		clear(k.Key)
	}
}

// revealChainKeys copies every chain key out of its [secret.String] in
// [Logger.keyRing] order; the caller clears the copies when done.
func (l *Logger) revealChainKeys() (keys []ChainKey, sealing int) {
	ring, sealing := l.keyRing()
	keys = make([]ChainKey, 0, len(ring))
	for _, k := range ring {
		revealed := ChainKey{ID: k.id}
		k.key.Use(func(b []byte) { revealed.Key = append([]byte(nil), b...) })
		keys = append(keys, revealed)
	}
	return keys, sealing
}

// extractTraceID returns the OpenTelemetry trace ID from the context, or "".
func extractTraceID(ctx context.Context) string {
	sc := trace.SpanFromContext(ctx).SpanContext()
	if sc.HasTraceID() {
		return sc.TraceID().String()
	}
	return ""
}

func validateRequiredToken(kind, value string, maxBytes int) error {
	if value == "" {
		return fmt.Errorf("%w: %s must not be empty", ErrInvalidEvent, kind)
	}
	if !isSafeLogToken(value, maxBytes) {
		return fmt.Errorf("%w: %s contains invalid characters or exceeds maximum length", ErrInvalidEvent, kind)
	}
	return nil
}

func validateStatus(status string) error {
	if status == "" {
		return fmt.Errorf("%w: status must not be empty", ErrInvalidEvent)
	}
	if len(status) > MaxStatusBytes || !isSafeLogToken(status, MaxStatusBytes) {
		return fmt.Errorf("%w: status is invalid", ErrInvalidEvent)
	}
	switch status {
	case StatusSuccess, StatusFailure, StatusDenied:
		return nil
	default:
		return fmt.Errorf("%w: status must be one of success, failure, denied", ErrInvalidEvent)
	}
}

func isSafeLogToken(value string, maxBytes int) bool {
	if value == "" || len(value) > maxBytes || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func isLowerHex(value string) bool {
	for _, r := range value {
		switch {
		case '0' <= r && r <= '9':
		case 'a' <= r && r <= 'f':
		default:
			return false
		}
	}
	return true
}

// FormatExactMetadata is the canonical encoding written by this version.
const FormatExactMetadata uint8 = 2
