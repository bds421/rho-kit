// Package idempotency provides HTTP middleware for request deduplication.
//
// Requests are identified by the Idempotency-Key header. When a duplicate key
// is detected, the previously cached response is replayed without re-executing
// the handler. A processing lock prevents concurrent duplicate execution.
//
// The middleware requires a [github.com/bds421/rho-kit/data/v2/idempotency.Store]
// implementation for persistence. Use
// [github.com/bds421/rho-kit/data/v2/idempotency.NewMemoryStore] for single-
// instance testing and
// [github.com/bds421/rho-kit/data/idempotency/redisstore/v2.New] or
// [github.com/bds421/rho-kit/data/idempotency/pgstore/v2.New] for production
// multi-instance deployments. Never use an in-memory store behind a multi-
// replica service.
//
// The middleware refuses a request itself, without running the handler, when
// its key is missing or invalid, the user or a fingerprinted header is not
// usable, the body cannot be read or is too large, the key is in flight or
// was used for another body, or the store fails. Each refusal is written with
// the kit's error envelope; [WithRefusal] hands it to the service with its
// [Reason] instead.
//
// asvs: V11.1.2
package idempotency
