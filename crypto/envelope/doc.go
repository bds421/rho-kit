// Package envelope implements envelope encryption: a fresh AES-256-GCM
// DEK is generated per Encrypt call, wrapped under a KEK (the
// key-encryption-key — typically a KMS-managed master key), and emitted
// alongside the ciphertext as a self-describing blob.
//
// Compared to one static key over every value (crypto/encrypt), envelope
// encryption gives:
//
//   - Online rotation. Re-key by swapping the KEK; new writes use the
//     new key version, old reads still work via the embedded key-version
//     metadata. [Encryptor.Rewrap] re-keys an existing blob without
//     touching plaintext or AAD, [KeyID] tells which key a blob is under,
//     and [RewrapColumn] moves a stored column of them under the current key.
//   - KMS integration. The KEK is pluggable behind the [KEK] interface.
//     This package ships kekstatic for tests/dev and kekhpke, an
//     asymmetric KEK whose sealer holds only a public key; cloud KMS providers
//     (AWS KMS, GCP KMS, Vault transit) live in their own subpackages
//     so consumers only pull the SDK they use. [Box] seals values for one
//     purpose, each bound to what it belongs to.
//   - Per-record DEKs. A single key compromise reveals only the records
//     written under that DEK, not the entire dataset.
//
// Blob format (network byte order, version 3 — current):
//
//		+--------+----+----+--------+----+-------+----+--------+
//		| magic  | v  | kL | keyID  | wL | wDEK  | n  | ct+tag |
//		|  3B    | 1B | 2B |  …     | 2B |  …    | 12B|   …    |
//		+--------+----+----+--------+----+-------+----+--------+
//
//	  - magic: "ENV" (3 bytes) — quick-reject for non-envelope blobs.
//	  - v: version, currently 3.
//	  - kL + keyID: KEK identifier (string), length-prefixed (uint16 BE).
//	  - wL + wDEK: wrapped DEK bytes, length-prefixed (uint16 BE).
//	  - n: AES-GCM nonce (12 bytes).
//	  - ct+tag: AES-256-GCM(plaintext, AAD := domainSep || varint(len(callerAAD)) || callerAAD).
//
// Version 3 is the only one that reads: a blob of any other version,
// such as v2 with its uint8 kL and `callerAAD || domainSep` body AAD,
// fails with ErrUnsupportedVer. Seal a value anew (Decrypt, then
// Encrypt) while a release that still reads its version is deployed.
//
// AAD binding: the AAD passed to the body GCM is the domain separator
// followed by a varint length-prefixed caller AAD, so no two caller
// AADs share a MAC pre-image. The wrap
// header (keyID, wDEK) is NOT included in the body AAD — this is what
// makes [Encryptor.Rewrap] work without re-encrypting the plaintext.
// Tampering with the wrap header is detected by the KEK's own AEAD tag
// on the wrapped DEK: an attacker who swaps wDEK either gets rejected
// by the KEK or recovers a wrong DEK that fails the body's GCM-Open.
// Tampering with keyID is detected the same way (unknown keyID
// rejected by KEK, or wrong DEK fails body open).
//
// KMS EncryptionContext vs caller AAD: KMS-backed KEK adapters
// (awskms, azurekeyvault, gcpkms, vaulttransit) treat the
// adapter-level EncryptionContext as a constant audit attribute
// reported by the cloud provider's KMS logs — it is NOT bound to the
// caller's per-row AAD. The per-envelope body GCM AAD binds the
// domain separator + length-prefixed caller AAD (not keyID; wrap-
// header keyID tampering is detected via unknown-keyID rejection or
// a wrong DEK failing body open — see above). A ciphertext
// copy-pasted into a different row fails authentication regardless
// of how the KEK adapter is configured. Operators reading KMS logs
// will therefore see a single static EncryptionContext value for all
// envelopes — that is expected; do not over-load EncryptionContext
// with per-row identifiers.
package envelope
