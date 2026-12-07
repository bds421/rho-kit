// Package inflight bounds how many requests a server works on at once.
//
// Rate limits bound how often each client may call; nothing in them
// bounds the requests in flight when many clients call at once, and a
// server past its capacity then accumulates requests (and goroutines,
// connections and memory) until it falls over. [Middleware] admits a
// request while a slot of a [bulkhead.Bulkhead] is free, lets it wait
// for one at most the bulkhead's MaxQueueWait, and answers the rest with
// 503 Service Unavailable and Retry-After, so overload sheds load instead
// of piling it up. The bulkhead's WithMaxQueue caps the waiters too.
//
// The limit is for short request/response calls. Long-lived requests
// (WebSocket connections, uploads and downloads, server-sent events)
// would hold a slot for minutes and starve the short ones: keep them
// out. stack.WithInFlightLimit does that: it counts only the requests
// under the stack's buffering timeout.
//
// Metrics are the bulkhead's ([bulkhead.WithMetrics]):
// bulkhead_in_flight{name} is the requests in flight,
// bulkhead_acquisitions_total{name,outcome="full"} the ones refused.
package inflight
