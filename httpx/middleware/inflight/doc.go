// Package inflight bounds how many requests a server works on at once.
//
// Rate limits bound how often each client may call; nothing in them
// bounds the requests in flight when many clients call at once, and a
// server past its capacity then accumulates requests (and goroutines,
// connections and memory) until it falls over. [Middleware] admits a
// request while a slot of a [bulkhead.Bulkhead] is free, lets it wait
// for one at most the bulkhead's MaxQueueWait, and answers the rest with
// 503 Service Unavailable and Retry-After, so overload sheds load instead
// of piling it up. A bulkhead that waits must cap its waiters
// (WithMaxQueue).
//
// A slot should bound work, not a client's pace. Middleware reads the
// whole body before it takes a slot ([WithMaxBody], [WithBodyBudget],
// [WithBodyBudgetPerAddress]), so a client that sends its body slowly
// holds none and one client address cannot spend the memory for all;
// the stack's body deadline (stack.WithBodyDeadline) bounds how slowly
// it may send. Mount the
// middleware after the rate limit, so a client over its limit is refused
// before it waits for a slot: app/http.WithInFlightLimit puts it there.
// Long-lived requests (WebSocket connections, uploads and downloads,
// server-sent events) would hold a slot for minutes and starve the short
// ones: exempt them ([WithExempt]; app/http exempts every request
// stack.IsOrdinary does not name).
//
// Metrics are the bulkhead's ([bulkhead.WithMetrics]):
// bulkhead_in_flight{name} is the requests in flight,
// bulkhead_acquisitions_total{name,outcome="full"} the ones refused.
package inflight
