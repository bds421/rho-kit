# Storage — File Storage & Serving

Packages: `infra/storage`, `infra/storage/s3backend`, `infra/storage/azurebackend`, `infra/storage/gcsbackend`, `infra/storage/sftpbackend`, `infra/storage/localbackend`, `infra/storage/membackend`, `infra/storage/encryption`, `infra/storage/storagehttp`, `infra/storage/storagehttp/uploadsec`, `infra/storage/storagehttp/uploadsec/clamav`

Snippet status: Go blocks in this recipe are illustrative fragments unless
explicitly introduced as generated or executable code. Buildable golden-path
evidence lives in `cmd/kit-new` scaffold tests and `examples/agentic-service`.

## When to Use

Use the `infra/storage` package whenever a service needs to store, retrieve, or serve files. Choose the backend based on your infrastructure. Use `Manager` for multi-disk setups. Compose wrappers (encryption, hooks) for production; retries and circuit breaking go around the call (`resilience/retry`, `resilience/circuitbreaker`).

## Backend Decision Tree

| Scenario | Backend |
|---|---|
| AWS / S3-compatible (MinIO, LocalStack) | `s3backend` |
| Azure Blob Storage | `azurebackend` |
| Google Cloud Storage | `gcsbackend` |
| Legacy SFTP server | `sftpbackend` |
| Local development only | `localbackend` |
| Unit tests | `membackend` |

### Optional capability matrix

Not every backend implements every optional `storage.*` interface. Type-assert
before use; missing capabilities return `ok == false` rather than an error.

| Capability | s3 | gcs | azure | sftp | local | mem |
|---|---|---|---|---|---|---|
| `storage.Storage` (Put/Get/Delete/Exists) | yes | yes | yes | yes | yes | yes |
| `storage.Lister` | yes | **no** | **no** | yes | yes | yes |
| `storage.Copier` | yes | yes | yes | no* | yes | yes |
| `storage.PresignedStore` | yes | no | no | no | no | no |
| `storage.PublicURLer` | yes | yes | yes | no | no | no |
| `storage.ExactVersionStore` | versioning* | yes | versioning* | no | immutable* | immutable* |
| Multipart upload (`AsMultipartUploader`) | yes | no | no | no | no | no |
| Ranged reads (`AsRangeReader`, `GetRange`) | yes | no | no | no | yes | yes |

* SFTP may implement server-side copy when the remote supports it; check the
package docs. GCS and Azure deliberately omit `Lister` today — there is no
silent fallback. If you need listing across providers, gate behind a compile-
time/backend check or wrap only backends that implement `storage.Lister`.

Atomic Put note: `localbackend` stages writes as `.tmp-<suffix>` basenames;
`sftpbackend` stages as `<key>.tmp-<16hex>`. `ValidateKey` rejects caller keys
whose path segment starts with `.tmp-`. Both backends filter their staging-name
patterns out of `List` so in-flight or crash-orphaned temps never surface as
objects. A temp that a crashed `localbackend` Put or Copy left behind is removed
by `Backend.RemoveStaleTemporaries(ctx, olderThan)`: it removes regular `.tmp-*`
files under the root older than `olderThan`, follows no symlink and returns the
count. Run it periodically with `olderThan` well above the longest write.

S3, GCS, Azure Blob Storage, and SFTP backends expose matching Prometheus
operation-duration and operation-error metrics with `storage_instance` and
`operation` labels. (`storage_instance` avoids colliding with Prometheus's
reserved `instance` scrape-target label.) Use `WithRegisterer(reg)` for test isolation or custom registries; the
production dashboards live under `observability/dashboards/grafana/` as the
storage overview plus one provider dashboard per backend.

Credential rotation:

- S3: prefer `UseDefaultCredentials` for AWS default-chain providers
  (IAM role, web identity, ECS/EKS/EC2 metadata, SSO, process provider) or
  `CredentialProvider` for an explicit rotating AWS SDK provider.
- Azure Blob: prefer `NewWithTokenCredential` with managed identity, workload
  identity, or another `azcore.TokenCredential`; account-key construction
  remains available through `New`.
- GCS: leave `CredentialsFile` empty for ADC/workload identity, or pass
  advanced rotating credentials via `GCSConfig.ClientOptions`.
- SFTP: use `PasswordProvider` for rotating passwords; providers receive a
  bounded context via `PasswordProviderTimeout` or the package default. Key
  files are read when a new SSH connection opens, so projected key updates
  apply after reconnect.

## Quick Start (S3)

```go
cfg, err := s3backend.LoadConfig("MYAPP", cfg.Environment)
if err != nil { return err }

backend, err := s3backend.New(cfg)
if err != nil { return err }

app.New(...).
    With(appstorage.Module(backend)).
    Router(func(infra app.Infrastructure) http.Handler {
        // appstorage.Backend(infra) is ready
    })
```

## The Storage Interface

```go
type Storage interface {
    Put(ctx context.Context, key string, r io.Reader, meta ObjectMeta) error
    Get(ctx context.Context, key string) (io.ReadCloser, ObjectMeta, error)
    Delete(ctx context.Context, key string) error
    Exists(ctx context.Context, key string) (bool, error)
}
```

Optional capabilities via type assertion:
```go
if ps, ok := backend.(storage.PresignedStore); ok {
    url, _ := ps.PresignGetURL(ctx, key, 15*time.Minute) // S3 only
}
```

Large non-seekable streams can use the portable multipart capability. Each
part is bounded to `s3backend.MaxMultipartPartBytes`, spooled independently,
and sent with SHA-256; callers remain responsible for splitting the source and
for their whole-object digest or validation policy:

```go
uploader, ok := storage.AsMultipartUploader(backend)
if !ok { return errors.New("multipart storage required") }

upload, err := uploader.InitUpload(ctx, key, meta)
// Upload contiguous parts numbered from 1, then pass every returned PartInfo
// to CompleteUpload. AbortUpload is safe to retry after uncertain failure.
```

Use `storage.AsMultipartUploadLister` for bounded stale-session collection.
The encryption decorator intentionally remains opaque because raw provider
parts would bypass its client-side encryption; use S3 server-side encryption
or a dedicated encrypted multipart adapter instead. Backends configured with
whole-object upload validators reject multipart initialization because those
validators cannot honestly validate independent parts.

Ranged reads: `storage.AsRangeReader(s)` finds `GetRange(ctx, key,
storage.Range{Offset, Length, IfMatch})`, which returns at most `Length` bytes
from `Offset` (fewer at the end; `meta.Size` is the whole object's, `meta.ETag`
and `meta.LastModified` name the version where the backend has them: S3's
ETag, a digest of device, inode, size and modification time on local disk,
none in memory; an offset at or past the end fails with
`storage.ErrInvalidRange`, an `IfMatch` of another version with
`storage.ErrObjectChanged`, sent as If-Match on S3).
`storage.WithHooks` implements it itself, so a ranged read validates the key
and fires `AfterGet` like `Get`, once per backend read: a `ReaderAt` fires it
per block, and under the encryption wrapper each `GetRange` reads twice
(header, segments) with the ciphertext's meta, so put the hooks outside the
encryption layer. `storage.OpenReaderAt(ctx, s, key)` turns it into an
`io.ReaderAt` with `Size()` for formats with random access, such as a zip kept
as one object: it reads `storage.ReaderAtBlockSize` (1 MiB) at a time, keeps
the last four blocks, reads the first and last block at open, and pins the
version it opened (size, ETag, last modification), so an object replaced while
it is read, even by one of the same size, fails with `storage.ErrObjectChanged`
instead of mixing versions. A store without ranged reads fails with
`storage.ErrRangeUnavailable`.

```go
ra, err := storage.OpenReaderAt(ctx, store, "imports/archive.zip")
if err != nil { return err }
zr, err := zip.NewReader(ra, ra.Size())
```

Shared helpers such as `storage.DeleteMany` and `storage.CopyMany` validate
keys before touching a backend and reject batches above
`storage.MaxBatchKeys`. `DeleteMany` always deletes sequentially via
`Storage.Delete` (the optional `BatchDeleter` interface was removed) so
hooks and decorators always observe per-key deletes.
`storage.Migrate` streams objects one at a time and caps retained per-key
errors at `storage.MaxMigrationErrors`; the `Failed` counter and progress
callback still report every failure.

### Exact object generations

Use the optional `storage.ExactVersionStore` capability when a durable plan
must later read or delete the same physical object generation without risking
a newer object at the same key:

```go
exact, ok := storage.AsExactVersionStore(backend)
if !ok {
    return storage.ErrExactVersionUnavailable
}

object, _, err := exact.CurrentVersion(ctx, key)
if err != nil { return err }

// Persist object.Key and the opaque object.Version with the deletion plan.
// DeleteVersion is idempotent when that exact generation is already absent.
// Success includes a generation-pinned absence verification.
return exact.DeleteVersion(ctx, object)
```

The opaque version maps to S3 `VersionId`, GCS generation, Azure version ID,
or a generated identity in immutable local/memory mode. S3 bucket
versioning and Azure blob versioning must be enabled; otherwise
`CurrentVersion` fails closed with `storage.ErrExactVersionUnavailable`.
GCS generations are available natively.

The ordinary local and memory constructors remain mutable and therefore do
not expose the capability. Use `localbackend.NewImmutable` only when one
process has exclusive write ownership of the root, or
`membackend.NewImmutable` in tests. These modes reject overwriting a present
key and serialize writes with exact deletion. Local immutable mode is for
single-process development and Docker deployments, not shared/network
filesystems.

Client-side encryption and storage hooks preserve exact-version semantics. Discover the outer capability with
`storage.AsExactVersionStore` so an opaque decorator cannot be bypassed.

## Multi-Disk Manager

```go
s3, _ := s3backend.New(s3Cfg)
local, _ := localbackend.New(localCfg)

app.New(...).
    With(appstorage.Module(s3,
        appstorage.WithNamed("s3", s3),
        appstorage.WithNamed("local", local),
    )).
    Router(func(infra app.Infrastructure) http.Handler {
        mgr := appstorage.Manager(infra)
        // Panics if "s3" is not registered — use when the disk is a startup-time guarantee:
        mgr.MustBackend("s3").Put(ctx, key, r, meta)

        // Or check at call time:
        s3, err := mgr.Backend("s3")
        if err != nil { return err }
        s3.Put(ctx, key, r, meta)

        mgr.Default().Get(ctx, key) // first registered = default
    })
```

## Composition Pattern (Production Stack)

Wrappers compose transparently — each implements `Storage` and forwards
optional interfaces. Retries and circuit breaking around a backend call are
`resilience/retry` and `resilience/circuitbreaker` at the call site (see
[resilience.md](resilience.md)); there is no storage-specific wrapper for them.

```go
base, _ := s3backend.New(cfg)
enc := encryption.New(base, encryption.StaticKey(key32))
hooked := storage.WithHooks(enc, storage.Hooks{
    AfterPut:    func(ctx context.Context, key string, meta storage.ObjectMeta) { /* CDN invalidation */ },
    AfterDelete: func(ctx context.Context, key string) { /* cache purge */ },
})

app.New(...).With(appstorage.Module(hooked))
```

Decorators validate keys, list prefixes, and list pagination options before
running hooks. Hook
callbacks receive cloned `ObjectMeta`, so callbacks can observe metadata but
cannot silently mutate the storage operation.

## Upload Validators

Stream-based storage validators run before the backend stores bytes:

```go
storage.AllowedMIMETypes("image/jpeg", "image/png", "image/*") // sniffs first 3072 bytes
storage.MaxFileSize(10 << 20)                                   // 10 MiB
storage.ImageDimensions(100, 100, 4000, 4000)                  // min/max width/height
```

Malware scanning uses `uploadsec` plus the split ClamAV adapter. The
ClamAV storage validator spools to a bounded temp file, scans with
`clamd` before storage, and returns a replay reader only after a clean
verdict:

```go
scanner := clamav.New("127.0.0.1:3310")

validators := []storage.Validator{
    storage.AllowedMIMETypes("image/jpeg", "image/png"),
    scanner.StorageValidator(clamav.WithMaxSpoolBytes(20 << 20)),
    storage.ImageDimensions(100, 100, 4000, 4000),
}
```

Custom validators receive the same `context.Context` passed to `Put` or
`storagehttp.ParseAndStore`, so scanners and other I/O validators must honor
cancellation and deadlines:

```go
validator := storage.Validator(func(ctx context.Context, r io.Reader, meta *storage.ObjectMeta) (io.Reader, error) {
    select {
    case <-ctx.Done():
        return nil, ctx.Err()
    default:
        return r, nil
    }
})
```

`errors.Is(err, uploadsec.ErrMalwareDetected)` identifies a positive
malware finding. `errors.Is(err, uploadsec.ErrScannerUnavailable)`
means fail closed and retry later; do not store the file.

Custom storage backends that run configured validators with
`storage.ApplyValidators(ctx, r, &meta, validators)` must pass the caller's
context and defer `storage.CloseValidatedReader(validated)` after a successful
validation chain. Some validators return cleanup-owning replay readers, such as
bounded temp files used by malware scanners, and they must be closed even when
later metadata validation or provider upload steps fail. Do not close a
caller-owned `Put` reader when no validators ran.

## HTTP Upload & Serve

```go
// Upload (streams multipart directly to backend):
result, err := storagehttp.ParseAndStore(ctx, r, backend, storagehttp.UploadOptions{
    FormField:  "file",
    KeyFunc:    storagehttp.UUIDKeyFunc("avatars"), // "avatars/<uuid>.jpg"
    Validators: []storage.Validator{
        storage.AllowedMIMETypes("image/*"),
        scanner.StorageValidator(clamav.WithMaxSpoolBytes(5 << 20)),
    },
    MaxFileSize: 5 << 20,
})
// result.Key, result.ContentType, result.Size
// storage.ErrValidation → 422, other errors → 500

// Serve (conditional GET, ETag, Range support for local files):
err := storagehttp.ServeFile(w, r, backend, key, storagehttp.ServeOptions{
    ContentDisposition: "inline",
    CacheControl:       "public, max-age=3600",
})
// storage.ErrObjectNotFound → 404
```

## Environment Variables

The S3 conformance tests run against a SeaweedFS container under the
`integration` and `s3` build tags. Set `RHO_KIT_TEST_AWS_S3_REGION` and
`RHO_KIT_TEST_AWS_S3_BUCKET` (and optionally
`RHO_KIT_TEST_AWS_S3_PREFIX`) to run the same multipart contract against an
existing AWS bucket via the default credential chain.

### S3
| Variable | Required | Notes |
|---|---|---|
| `STORAGE_S3_REGION` | Yes | e.g. `eu-central-1` |
| `STORAGE_S3_BUCKET` | Yes | |
| `STORAGE_S3_ENDPOINT` | No | HTTPS endpoint override for MinIO/LocalStack/CDN |
| `STORAGE_S3_URL_TEMPLATE` | No | HTTPS public URL template for `PublicURLer`, supports `{bucket}` and `{region}` |
| `STORAGE_S3_FORCE_PATH_STYLE` | No | Required for MinIO/LocalStack |
| `STORAGE_S3_ALLOW_INSECURE_ENDPOINT` | No | Set `true` only for local `http://` emulators |
| `STORAGE_S3_SSE` | No | Default `AES256`; set `aws:kms` with `STORAGE_S3_SSE_KMS_KEY_ID`, or `none` to send no SSE header (bucket policy, objects encrypted before upload, or an S3 service without SSE-S3) |
| `STORAGE_S3_SSE_KMS_KEY_ID` | Conditional | Required when `STORAGE_S3_SSE=aws:kms` |
| `STORAGE_S3_USE_DEFAULT_CREDENTIALS` | No | Use AWS SDK default credential chain; mutually exclusive with static keys |
| `{PREFIX}_S3_ACCESS_KEY_ID` | Conditional | Required only when not using default credentials or `CredentialProvider` |
| `{PREFIX}_S3_SECRET_ACCESS_KEY` | Conditional | Supports `_FILE` suffix; required only for static-key mode |

`Put` bodies that cannot seek (an HTTP upload, a validated or encrypted body):

- With `ObjectMeta.Size` set, the body streams with an unsigned payload, as the
  SDK does over HTTPS anyway. Over an insecure `http://` endpoint it is then
  neither signed nor checked in transit: acceptable for local emulators only.
- Without a size, S3 still needs a Content-Length, so the body is spooled to a
  file first, in `s3backend.WithSpoolDir(dir)` (default `os.TempDir()`) and at
  most `s3backend.WithMaxSpoolBytes(n)` (default 5 GiB, one PutObject's limit;
  a longer body fails with `storage.ErrValidation` before uploading). Memory
  stays flat, but the disk holds the whole object until the upload ends: on a
  tmpfs `/tmp` that is RAM again, so point the spool at a disk. A body that is
  not encrypted before it reaches the backend lands on local disk in plaintext
  for that time. Set `Size` when it is known to avoid the spool.

### Azure
| Variable | Required | Notes |
|---|---|---|
| `STORAGE_AZURE_ACCOUNT_NAME` | Yes | |
| `{PREFIX}_AZURE_ACCOUNT_KEY` | Conditional | Supports `_FILE` suffix; required only for account-key `New`, not `NewWithTokenCredential` |
| `STORAGE_AZURE_CONTAINER_NAME` | Yes | |
| `STORAGE_AZURE_ENDPOINT` | No | HTTPS endpoint override for Azurite/sovereign clouds |
| `STORAGE_AZURE_ALLOW_INSECURE_ENDPOINT` | No | Set `true` only for local `http://` emulators |

### GCS
| Variable | Required | Notes |
|---|---|---|
| `STORAGE_GCS_BUCKET` | Yes | |
| `STORAGE_GCS_PROJECT_ID` | Yes | |
| `STORAGE_GCS_CREDENTIALS_FILE` | No | Omit for ADC/workload identity; advanced client options can be passed in code |
| `STORAGE_GCS_ENDPOINT` | No | HTTPS endpoint override for fake-gcs-server/custom endpoints |
| `STORAGE_GCS_ALLOW_INSECURE_ENDPOINT` | No | Set `true` only for local `http://` emulators |

### SFTP
| Variable | Required | Notes |
|---|---|---|
| `STORAGE_SFTP_HOST` | Yes | |
| `STORAGE_SFTP_PORT` | No | Default `22` |
| `STORAGE_SFTP_USER` | Yes | |
| `{PREFIX}_SFTP_PASSWORD` | Conditional | Mutually exclusive with key and `PasswordProvider` |
| `STORAGE_SFTP_KEY_FILE` | Conditional | SSH private key path |
| `STORAGE_SFTP_KNOWN_HOSTS_FILE` | Yes | OpenSSH known_hosts file |
| `STORAGE_SFTP_ROOT_PATH` | No | Default `/` |

SFTP storage refuses symlinked root paths, symlinked path components, and
symlink objects during listing. Use a real directory as `STORAGE_SFTP_ROOT_PATH`
and store only regular object paths under it. Host-key verification is required.

### Local
| Variable | Required | Notes |
|---|---|---|
| `STORAGE_LOCAL_ROOT` | Yes | Base directory |

Local storage rejects symlinked root directories, symlinked path components,
and symlink objects. Treat the root as a private test/development directory, not
a shared user-writable tree.

## Encryption Notes

- `encryption.StaticKey(key)` — the 32-byte main key; each object is sealed under
  its own key derived from it (HKDF-SHA256 with a random salt, the storage key as
  info).
- Streaming, any size: Tink's AES-GCM-HKDF streaming AEAD (STREAM) in 64 KiB
  segments. `Put` encrypts while the backend reads, `Get` decrypts while the
  caller reads; each holds about two segments of memory. Set `ObjectMeta.Size`
  on `Put` when known: the backend gets the exact ciphertext size, and content of
  another length fails the `Put`; `s3backend` spools a body of unknown size to a
  file (see the S3 notes above), since S3 needs its length.
- Truncated, reordered, changed or moved objects fail with
  `encryption.ErrInvalidCiphertext`. `Get` authenticates the first segment before
  it returns; later damage is a `Read` error after the segments before it, and
  `io.EOF` only follows the authenticated last segment, so treat any read error
  as a failed transfer.
- `GetRange` reads part of an object over a backend with ranged reads: the
  header, then only the segments the range falls in, each authenticated before
  its bytes are returned (the first before `GetRange` returns). A changed,
  moved, reordered or cut-off segment fails with `ErrInvalidCiphertext`; an
  offset past the end authenticates the last segment before it fails with
  `storage.ErrInvalidRange`, and `storage.OpenReaderAt` reads the last block at
  open, so its `Size` is authenticated. Its `meta.ETag` names the version by the
  header, which every `Put` draws anew, on every backend: `IfMatch` is checked
  against it, so a `ReaderAt` never decrypts a later block under another
  version's header. Over a backend without ranged reads it fails with
  `storage.ErrRangeUnavailable`.
- `Get`'s reader does not seek, so `storagehttp.ServeFile` streams encrypted
  objects without Range support, with `Content-Length`, and aborts the
  connection (HTTP/2: the stream) when decryption fails after the first bytes.
- Objects written by rho-kit v2.50.0 or earlier (one AES-GCM message per object)
  do not decrypt; re-encrypt them with the old release's `Get` and this
  release's `Put`.
- `encryption.WithoutKey(backend)` deletes and lists an encrypted store's objects
  (plaintext sizes, exact-version metadata and `DeleteVersion` too) without the
  key; `Put`, `Get`, `Copy` and `GetVersion` fail with `encryption.ErrNoKey`, so a
  role that only purges holds no key that reads every object.
- Object-storage encryption `KeyProvider` implementations are app-supplied.
  Envelope encryption ships AWS KMS, Azure Key Vault, Google Cloud KMS, and
  HashiCorp Vault Transit KEK adapters under `crypto/envelope/awskms`,
  `crypto/envelope/azurekeyvault`, `crypto/envelope/gcpkms`, and
  `crypto/envelope/vaulttransit`. Other managed-key providers are not shipped.

## Retry Notes

- A retry around `Put` (`resilience/retry` at the call site) can replay it only with a reader that implements `io.Seeker` (e.g. `*bytes.Reader`, `*os.File`); rewind it before each attempt.
- A non-seekable reader cannot be replayed: do not retry its `Put`.

## Anti-Patterns

- **Never** use raw client filenames as storage keys — use `storagehttp.UUIDKeyFunc`.
- **Never** retry inside the encryption layer — retry the call to the encrypted store, so each attempt encrypts afresh.
- **Never** skip validators on user uploads — always validate MIME type and size.
- **Never** treat scanner outages as clean uploads — fail closed on `uploadsec.ErrScannerUnavailable`.
- **Never** use `localbackend` in production multi-instance deployments.

## Testing

```go
// Unit tests: use membackend
backend := membackend.New()

// Compliance suite: verify any backend implementation
storagetest.BackendSuite(t, myBackend)
storagetest.ListerSuite(t, myBackend, myBackend)

// Local backend helper:
backend := storagetest.NewLocalBackend(t) // auto-cleaned via t.TempDir()
```
