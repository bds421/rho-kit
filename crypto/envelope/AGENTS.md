# AGENTS.md — `crypto/envelope`

## When to use this package

- The service stores or transmits data that must be encrypted at rest with key rotation support (database columns, S3 objects, file storage).
- Envelope encryption is the right pattern: a per-blob DEK (AES-256-GCM), wrapped with a KEK that lives in an external KMS.

## When to use something else

- **Encrypting bytes under one key:** `crypto/encrypt` (`NewGCM`); a stored object of any size: `infra/storage/encryption` (streaming); envelope encryption is per value.
- **TLS / wire encryption:** stdlib `crypto/tls`. Envelope encryption is for data at rest, not in flight.
- **Hashing / MAC:** `golang.org/x/crypto/blake2b` or stdlib `crypto/hmac`.

## Key APIs

- `envelope.NewEncryptor(kek)` — binds a `KEK` for the lifetime of the returned `*Encryptor`. The KEK is fixed at construction, not passed per call.
- `(*Encryptor).Encrypt(ctx, plaintext, aad)` — generates a fresh DEK, encrypts plaintext, wraps the DEK with the bound KEK. Returns a length-prefixed v3 blob.
- `(*Encryptor).Decrypt(ctx, blob, aad)` — parses the blob, unwraps the DEK, verifies AAD, and decrypts.
- `(*Encryptor).Rewrap(ctx, blob)` — re-wraps the embedded DEK under the current KEK version for online rotation without touching the plaintext (no AAD needed).
- `envelope.RewrapColumn(ctx, column, kek, opts...)` — moves every value of a stored `Column` under the KEK's current key after a rotation: reads in batches (`WithRewrapBatch`, default 500), skips values already under the current key (`KeyID`), replaces each only where the row still holds the value read, and returns a `RewrapCount` (re-wrapped, current, changed by a writer, failed). Idempotent and resumable; a value it cannot re-wrap does not stop the others. `crypto/envelope/pgcolumn` is the PostgreSQL `Column` (`New(querier, Spec{Schema, Table, Key, Value, Where})`, `Where` the program's SQL condition for a column whose rows are under different KEKs, every name quoted as an identifier).
- `KEK` interface — implemented by the KMS-specific sub-packages.
- `envelope.WithOlder(current, older...)` — wraps with `current`, unwraps with the first KEK that opens a wrap: moves values from one kind of KEK to another with `RewrapColumn`.
- `crypto/envelope/kekhpke` — an asymmetric KEK (HPKE over `crypto/hpke` keys: X-Wing, or X25519 PEM keys from openssl): `NewSealer(id, publicKey)` only wraps, `NewKEK(id, privateKey)` wraps and unwraps, for a process that seals what only another opens.
- `envelope.NewBox(kek, purpose)` — seals values for one purpose, each bound to what it belongs to (`Seal(ctx, plain, binding...)`, `Open`); the caller AAD length-prefixes the purpose and each binding element (values sealed with the pre-v2.37.0 `purpose/binding...` AAD no longer open). `SealJSON` / `OpenJSON` seal a typed value as JSON.

## KMS adapters

- `crypto/envelope/awskms` — AWS KMS.
- `crypto/envelope/azurekeyvault` — Azure Key Vault keys API.
- `crypto/envelope/gcpkms` — Google Cloud KMS. Borrows the CRC32C integrity check from the GCP SDK.
- `crypto/envelope/vaulttransit` — HashiCorp Vault Transit secrets engine.

Each adapter is a separate go.mod so the heavy SDK only lands in services that use it.

Every adapter's tests call `kektest.Conform(t, kek)` (`crypto/envelope/kektest`): the contract the envelope layer relies on (round trip, no deterministic wrap, no aliasing, unknown IDs and changed, truncated or empty wraps refused, concurrent wraps), so a new wrapper is held to the same rules.

## Common mistakes

- **Reusing AAD across blobs** — AAD is bound to the ciphertext; mixing AADs is a confused-deputy class of bug. Use a stable, blob-specific AAD (e.g. `"users/v1/" + userID`).
- **Storing the AAD inside the blob** — the v3 length-prefixed format stores ciphertext + wrapped DEK; AAD is supplied at decrypt time. If you can't reconstruct the AAD without the blob, you've defeated the binding.
- **Keeping pre-v3 blobs or pre-v2.37.0 Box values** — they no longer open (`ErrUnsupportedVer`, `ErrAuthFailed`). Seal each anew (open, then seal) with crypto v2.38.0 first.
- **Not understanding wrapping-version selection** — Azure Key Vault and
  Vault Transit can pin wrapping with `Config.KeyVersion`; otherwise the
  provider's current primary version is used. GCP KMS requires the parent
  CryptoKey path and returns the selected version-qualified resource from
  Wrap. Unwrapping always authorizes the key ID embedded in the blob.

## Observability

- Each managed adapter exposes `NewMetrics(WithRegisterer(reg))` and
  `WithMetrics(metrics)`, recording bounded provider request-error counters
  by operation and provider status/error code. The envelope layer itself
  emits no Prometheus collectors.
