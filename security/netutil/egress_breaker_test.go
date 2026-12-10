package netutil

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/resilience/v2/circuitbreaker"
)

// statusServer answers every call with the status in status and counts
// the calls it got.
func statusServer(t *testing.T, status *atomic.Int32, calls *atomic.Int32) string {
	t.Helper()
	return serve(t, false, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(int(status.Load()))
	}).URL
}

func statusOf(t *testing.T, c *http.Client, target string) (int, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, http.NoBody)
	require.NoError(t, err)
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func TestEgressBreaker_PausesAHostThatKeepsFailing(t *testing.T) {
	t.Parallel()
	var status, calls atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	failing := statusServer(t, &status, &calls)
	healthy := serve(t, false, answer("ok")).URL
	c := NewEgressClient(allowHosts(hostOf(t, failing), hostOf(t, healthy)),
		WithEgressBreaker(EgressBreaker{Threshold: 2, Cooldown: time.Hour}))

	for range 2 {
		got, err := statusOf(t, c, failing)
		require.NoError(t, err, "a failing answer still reaches the caller")
		assert.Equal(t, http.StatusServiceUnavailable, got)
	}
	_, err := statusOf(t, c, failing)
	require.ErrorIs(t, err, ErrEgressHostDown)
	require.ErrorIs(t, err, circuitbreaker.ErrCircuitOpen)
	assert.Equal(t, int32(2), calls.Load(), "the paused call was not sent")

	got, err := statusOf(t, c, healthy)
	require.NoError(t, err, "another host is not paused")
	assert.Equal(t, http.StatusOK, got)
}

func TestEgressBreaker_ATooManyRequestsOrAFinalAnswerIsNoFailure(t *testing.T) {
	t.Parallel()
	var status, calls atomic.Int32
	target := statusServer(t, &status, &calls)
	c := NewEgressClient(allowHosts(hostOf(t, target)), WithEgressBreaker(EgressBreaker{Threshold: 1, Cooldown: time.Hour}))
	for _, s := range []int{http.StatusTooManyRequests, http.StatusNotFound, http.StatusOK, http.StatusTooManyRequests} {
		status.Store(int32(s))
		got, err := statusOf(t, c, target)
		require.NoError(t, err, s)
		assert.Equal(t, s, got)
	}
	status.Store(http.StatusRequestTimeout)
	_, err := statusOf(t, c, target)
	require.NoError(t, err)
	_, err = statusOf(t, c, target)
	require.ErrorIs(t, err, ErrEgressHostDown, "a 408 is a failure")
}

func TestEgressBreaker_ARefusedOrCanceledCallSaysNothingOfTheHost(t *testing.T) {
	t.Parallel()
	keyAsked := ""
	c := NewEgressClient(WithEgressBreaker(EgressBreaker{Threshold: 1, Cooldown: time.Hour, Key: func(*http.Request) string {
		keyAsked = "seen"
		return "the one key"
	}}))
	target := serve(t, false, answer("ok")).URL // loopback, not allowed
	for range 3 {
		_, err := statusOf(t, c, target)
		require.ErrorIs(t, err, ErrEgressRefused)
	}
	assert.Empty(t, keyAsked, "a call the egress rules refuse never reaches a breaker")

	dialRefused := NewEgressClient(WithEgressBreaker(EgressBreaker{Threshold: 1, Cooldown: time.Hour}))
	for range 3 {
		_, err := statusOf(t, dialRefused, "https://127.0.0.1:1/")
		require.ErrorIs(t, err, ErrEgressRefused, "refused at connect time, never paused")
	}

	var status, calls atomic.Int32
	status.Store(http.StatusOK)
	ok := statusServer(t, &status, &calls)
	cc := NewEgressClient(allowHosts(hostOf(t, ok)), WithEgressBreaker(EgressBreaker{Threshold: 1, Cooldown: time.Hour}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ok, http.NoBody)
	require.NoError(t, err)
	_, err = cc.Do(req) //nolint:bodyclose // no response on a canceled call
	require.ErrorIs(t, err, context.Canceled)
	got, err := statusOf(t, cc, ok)
	require.NoError(t, err, "a canceled call does not pause the host")
	assert.Equal(t, http.StatusOK, got)
}

func TestEgressBreaker_NoAnswerIsAFailure(t *testing.T) {
	t.Parallel()
	srv := serve(t, false, answer("ok"))
	target := srv.URL
	srv.Close()
	c := NewEgressClient(allowHosts(hostOf(t, target)), WithEgressBreaker(EgressBreaker{Threshold: 1, Cooldown: time.Hour}))
	_, err := statusOf(t, c, target)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrEgressHostDown)
	_, err = statusOf(t, c, target)
	require.ErrorIs(t, err, ErrEgressHostDown)
}

func TestEgressBreaker_KeysByTheCallersKey(t *testing.T) {
	t.Parallel()
	type ownerKey struct{}
	var status, calls atomic.Int32
	status.Store(http.StatusInternalServerError)
	target := statusServer(t, &status, &calls)
	c := NewEgressClient(allowHosts(hostOf(t, target)), WithEgressBreaker(EgressBreaker{
		Threshold: 1, Cooldown: time.Hour,
		Key: func(req *http.Request) string {
			owner, _ := req.Context().Value(ownerKey{}).(string)
			if owner == "" {
				return ""
			}
			return owner + " " + req.URL.String()
		},
	}))
	callAs := func(owner string) error {
		ctx := context.WithValue(t.Context(), ownerKey{}, owner)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
		require.NoError(t, err)
		resp, err := c.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	require.NoError(t, callAs("a"))
	require.ErrorIs(t, callAs("a"), ErrEgressHostDown)
	require.NoError(t, callAs("b"), "another owner on the same host is not paused")
	for range 3 {
		require.NoError(t, callAs(""), "an empty key goes without a breaker")
	}
}

func TestEgressBreaker_DefaultKeyIsHostAndPort(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"https://API.Example.com/x":     "api.example.com:443",
		"http://api.example.com/x":      "api.example.com:80",
		"https://api.example.com:8443/": "api.example.com:8443",
		"https://[2001:db8::1]/":        "[2001:db8::1]:443",
	} {
		req, err := http.NewRequest(http.MethodGet, raw, http.NoBody)
		require.NoError(t, err)
		assert.Equal(t, want, egressHostKey(req), raw)
	}
}

func TestWithEgressBreaker_DefaultsAndPanics(t *testing.T) {
	t.Parallel()
	c := collectEgress([]EgressOption{WithEgressBreaker(EgressBreaker{})})
	assert.Equal(t, DefaultEgressBreakerThreshold, c.breaker.Threshold)
	assert.Equal(t, DefaultEgressBreakerCooldown, c.breaker.Cooldown)
	assert.Equal(t, DefaultEgressBreakerMaxHosts, c.breaker.MaxHosts)
	assert.NotNil(t, c.breaker.Key)
	assert.Panics(t, func() { WithEgressBreaker(EgressBreaker{Threshold: -1}) })
	assert.Panics(t, func() { WithEgressBreaker(EgressBreaker{Cooldown: -1}) })
	assert.Panics(t, func() { WithEgressBreaker(EgressBreaker{MaxHosts: -1}) })
	assert.Panics(t, func() { WithEgressBreaker(EgressBreaker{Slow: -1}) })
	assert.Nil(t, collectEgress(nil).newEgressBreakers(), "no breaker without the option")
	assert.False(t, errors.Is(ErrEgressRefused, ErrEgressHostDown))
}

// Each redirect hop reaches the breaker of its own host: a host that
// answers 302 succeeded, the host it sends the call to failed.
func TestEgressBreaker_ARedirectCountsForEachHostOnItsOwn(t *testing.T) {
	t.Parallel()
	var status, failingCalls atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	failing := statusServer(t, &status, &failingCalls)
	var redirectCalls atomic.Int32
	redirecting := serve(t, false, func(w http.ResponseWriter, r *http.Request) {
		redirectCalls.Add(1)
		if r.URL.Path == "/direct" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, failing, http.StatusFound)
	}).URL
	c := NewEgressClient(allowHosts(hostOf(t, redirecting), hostOf(t, failing)),
		WithEgressBreaker(EgressBreaker{Threshold: 2, Cooldown: time.Hour}))

	for range 2 {
		got, err := statusOf(t, c, redirecting)
		require.NoError(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, got)
	}
	_, err := statusOf(t, c, redirecting)
	require.ErrorIs(t, err, ErrEgressHostDown, "the redirect target is paused")
	assert.Equal(t, int32(2), failingCalls.Load(), "the paused hop was not sent")
	assert.Equal(t, int32(3), redirectCalls.Load(), "the redirecting host still gets every call")

	got, err := statusOf(t, c, redirecting+"/direct")
	require.NoError(t, err, "the host that answered 302 is not paused")
	assert.Equal(t, http.StatusOK, got)
}

func TestEgressBreaker_ASlowAnswerIsAFailureWithSlow(t *testing.T) {
	t.Parallel()
	var status, calls atomic.Int32
	status.Store(http.StatusOK)
	target := statusServer(t, &status, &calls)
	fast := NewEgressClient(allowHosts(hostOf(t, target)),
		WithEgressBreaker(EgressBreaker{Threshold: 1, Cooldown: time.Hour, Slow: time.Hour}))
	for range 2 {
		_, err := statusOf(t, fast, target)
		require.NoError(t, err, "an answer within Slow is no failure")
	}

	// Every answer takes longer than a nanosecond.
	slow := NewEgressClient(allowHosts(hostOf(t, target)),
		WithEgressBreaker(EgressBreaker{Threshold: 1, Cooldown: time.Hour, Slow: time.Nanosecond}))
	got, err := statusOf(t, slow, target)
	require.NoError(t, err, "a slow answer still reaches the caller")
	assert.Equal(t, http.StatusOK, got)
	_, err = statusOf(t, slow, target)
	require.ErrorIs(t, err, ErrEgressHostDown)
}
