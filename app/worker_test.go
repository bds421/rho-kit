package app

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bds421/rho-kit/runtime/v2/lifecycle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// publicMiddlewareModule records whether the Builder asked it for public
// middleware, which a worker must never install.
type publicMiddlewareModule struct {
	BaseModule
	asked atomic.Bool
}

func (m *publicMiddlewareModule) PublicMiddleware() []PhasedMiddleware {
	m.asked.Store(true)
	return []PhasedMiddleware{{Phase: PhaseAuth, Func: func(next http.Handler) http.Handler { return next }}}
}

func TestValidate_WithoutPublicServer(t *testing.T) {
	t.Run("needs no TLS, rate limit or server port", func(t *testing.T) {
		b := New("worker", "v0.1.0", BaseConfig{Internal: InternalConfig{Port: 9090}}).WithoutPublicServer()
		require.NoError(t, b.Validate())
	})
	t.Run("still validates the internal port", func(t *testing.T) {
		b := New("worker", "v0.1.0", BaseConfig{}).WithoutPublicServer()
		require.Error(t, b.Validate())
	})
	t.Run("still enforces internal loopback", func(t *testing.T) {
		b := New("worker", "v0.1.0", BaseConfig{Internal: InternalConfig{Host: "0.0.0.0", Port: 9090}}).WithoutPublicServer()
		err := b.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Internal.Host is not loopback")
	})
	t.Run("rejects Router", func(t *testing.T) {
		b := New("worker", "v0.1.0", validBaseConfig()).WithoutPublicServer().
			Router(func(Infrastructure) http.Handler { return http.NotFoundHandler() })
		err := b.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Router is not allowed with WithoutPublicServer")
	})
	t.Run("rejects rate-limit modules", func(t *testing.T) {
		b := New("worker", "v0.1.0", validBaseConfig()).WithoutPublicServer().
			With(fakeRateLimitDeclarer{BaseModule: NewBaseModule("fake-rl")})
		err := b.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "rate-limit modules are not allowed")
	})
	t.Run("default still requires public-server declarations", func(t *testing.T) {
		b := New("svc", "v0.1.0", validBaseConfig())
		err := b.Validate()
		require.Error(t, err)
		assert.True(t, strings.Contains(err.Error(), "TLS must be configured"))
	})
}

func TestBuilder_WithoutPublicServerRunsInternalServerOnly(t *testing.T) {
	srvPort := freePort(t)
	intPort := freePort(t)
	mw := &publicMiddlewareModule{BaseModule: NewBaseModule("public-mw")}
	var bgStarted atomic.Bool

	b := New("worker", "v0.0.1", BaseConfig{
		Server:   ServerConfig{Host: "127.0.0.1", Port: srvPort},
		Internal: InternalConfig{Host: "127.0.0.1", Port: intPort},
	}).
		WithoutPublicServer().
		With(mw).
		Background("consumer", func(ctx context.Context) error {
			bgStarted.Store(true)
			<-ctx.Done()
			return nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- b.RunContext(ctx) }()

	waitForHTTP(t, fmt.Sprintf("http://127.0.0.1:%d/ready", intPort), 3*time.Second)
	assert.Eventually(t, bgStarted.Load, time.Second, 10*time.Millisecond)
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", srvPort), 200*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Fatal("public port must not be bound without a public server")
	}
	assert.False(t, mw.asked.Load(), "public middleware must not be installed")

	cancel()
	select {
	case runErr := <-errCh:
		require.NoError(t, runErr)
	case <-time.After(10 * time.Second):
		t.Fatal("RunContext did not return after cancellation")
	}
}

// A Background task that finishes with nil leaves the service running; the
// Runner would otherwise treat its return as a shutdown.
func TestBuilder_BackgroundThatFinishesKeepsServiceRunning(t *testing.T) {
	cfg, _, intURL := lifecycleAddrs(t)
	early, late := make(chan struct{}), make(chan struct{})
	b := New("once-test", "v0.0.1", cfg).
		With(allowPlaintextOnly()).
		WithoutRateLimit().
		Background("once-early", func(context.Context) error { close(early); return nil }).
		Router(func(infra Infrastructure) http.Handler {
			infra.Background("once-late", func(context.Context) error { close(late); return nil })
			return http.NotFoundHandler()
		})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- b.RunContext(ctx) }()
	<-early
	<-late
	waitForHTTP(t, intURL+"/ready", 3*time.Second)
	select {
	case err := <-errCh:
		t.Fatalf("service stopped after its one-shot tasks finished: %v", err)
	default:
	}

	cancel()
	require.NoError(t, <-errCh)
}

func TestBgSpec_UntilShutdown(t *testing.T) {
	t.Run("nil waits for the shutdown", func(t *testing.T) {
		ran := make(chan struct{})
		run := bgSpec{name: "once", fn: func(context.Context) error { close(ran); return nil }}.untilShutdown()
		ctx, cancel := context.WithCancel(t.Context())
		returned := make(chan error, 1)
		go func() { returned <- run(ctx) }()
		<-ran
		select {
		case err := <-returned:
			t.Fatalf("task returned before the shutdown: %v", err)
		default:
		}
		cancel()
		require.NoError(t, <-returned)
	})
	t.Run("an error returns at once", func(t *testing.T) {
		boom := fmt.Errorf("boom")
		run := bgSpec{name: "fail", fn: func(context.Context) error { return boom }}.untilShutdown()
		require.ErrorIs(t, run(t.Context()), boom)
	})
}

// BackgroundWith hands its options to the runner with the task; a nil
// option fails at the call, not when the service starts.
func TestInfrastructure_BackgroundWithKeepsItsOptions(t *testing.T) {
	reg := &routerRegistration{}
	infra := (&appRun{b: New("svc", "v0.0.1", BaseConfig{})}).infrastructure(reg)
	infra.BackgroundWith("jobs", func(context.Context) error { return nil }, lifecycle.StopBudget(time.Minute))
	infra.Background("plain", func(context.Context) error { return nil })
	assert.Panics(t, func() { infra.BackgroundWith("nil", func(context.Context) error { return nil }, nil) })

	bgs := reg.freeze()
	require.Len(t, bgs, 2)
	assert.Equal(t, "jobs", bgs[0].name)
	assert.Len(t, bgs[0].opts, 1)
	assert.Empty(t, bgs[1].opts)
	assert.Panics(t, func() { infra.BackgroundWith("late", func(context.Context) error { return nil }) })
}

// resourceModule publishes one resource, as an adapter module does.
type resourceModule struct {
	BaseModule
	value string
}

func (m *resourceModule) Populate(infra *Infrastructure) { infra.SetResource("test.resource", m.value) }

// A worker role wires its background task on a module's resource through
// Worker, where a service with a public server has its Router.
func TestBuilder_WorkerWiresTheRoleOnTheInfrastructure(t *testing.T) {
	intPort := freePort(t)
	got := make(chan any, 1)
	b := New("worker", "v0.0.1", BaseConfig{
		Internal: InternalConfig{Host: "127.0.0.1", Port: intPort},
	}).
		WithoutPublicServer().
		With(&resourceModule{BaseModule: NewBaseModule("resource"), value: "pool"}).
		Worker(func(infra Infrastructure) {
			value, _ := infra.Resource("test.resource")
			infra.BackgroundWith("jobs", func(ctx context.Context) error {
				got <- value
				<-ctx.Done()
				return nil
			}, lifecycle.StopBudget(time.Minute))
		})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- b.RunContext(ctx) }()
	assert.Equal(t, "pool", <-got)
	cancel()
	require.NoError(t, <-errCh)
}

func TestBuilder_WorkerNeedsWithoutPublicServer(t *testing.T) {
	cfg, _, _ := lifecycleAddrs(t)
	err := New("svc", "v0.0.1", cfg).With(allowPlaintextOnly()).WithoutRateLimit().
		Worker(func(Infrastructure) {}).Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "WithoutPublicServer")
	assert.Panics(t, func() { New("svc", "v0.0.1", cfg).Worker(nil) })
}
