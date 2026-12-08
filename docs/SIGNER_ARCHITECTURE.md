# Signer Architecture and Custody Model

How a Canton signing key is created, held and used by this middleware, across the three signer
implementations it supports, and what each one is trusted for.

Canton exposes one signing interface, the Interactive Submission API. Everything above it is
interchangeable, so this document describes one seam and three things that plug into it. They differ only
in where the private key lives and who holds the authority to use it. One of the three ships and is the
default. One is implemented and tested, and off unless a deployment turns it on. One is a specification with no
implementation. The status of each is stated where it is described rather than left to be inferred.

This document extends the component view in `docs/ARCHITECTURE.md` and the key-material section of
`docs/SECURITY_AND_PRIVACY_MODEL.md`, which remains the reference for the privacy model and the data
access rules. Where the two overlap, this one is more specific and more recent.

---

## 1. The signer seam

**Canton's Interactive Submission API is the seam.** `PrepareSubmission` returns a
`PreparedTransactionHash` plus an opaque `PreparedTransaction` protobuf that the caller hands back
unmodified. `ExecuteSubmission` takes that message together with a `PartySignatures` block naming the
acting party, a DER signature, the signing key's fingerprint, and
`SIGNING_ALGORITHM_SPEC_EC_DSA_SHA_256` (`pkg/cantonsdk/token/client.go`). The signature is over sha256 of
the prepared hash, applied by the signer: `SignDER` hashes its argument and delegates to `SignHashDER`
(`pkg/keys/canton_keys.go`). Party allocation has the same shape, with `GenerateExternalPartyTopology`
returning a multi-hash and `AllocateExternalPartyWithSignature` taking a DER signature over it
(`pkg/cantonsdk/identity/client.go`). Whoever can produce that signature under the party's registered key
can execute, so everything above the line is swappable.

**The in-tree abstraction is two methods wide.** `token.Signer` is `SignDER(message []byte) ([]byte, error)`
and `Fingerprint() (string, error)` (`pkg/cantonsdk/token/types.go`); `identity.ExternalPartyKey` is
`SignDER` alone (`pkg/cantonsdk/identity/client.go`). Nothing in either interface mentions custody.

**The custodial seam as actually implemented.** `token.KeyResolver` is
`func(partyID string) (Signer, error)` (`pkg/cantonsdk/token/types.go`), and the API server builds exactly
one closure for it during wiring in `openCantonClient` (`pkg/app/api/server.go`). It calls
`GetUserKeyByCantonPartyID`, decrypts with the master-key cipher, returns an error when the stored column
is empty, and otherwise returns a `keys.CantonKeyPair`. What it does not do matters as much. It takes no
`context.Context` parameter and closes over the server's startup context, so the lookup is not bound to the
request. It takes no caller identity, no session, and no `key_mode`. Any party id whose row carries an
encrypted key yields a usable signer. Authorization lives entirely above the resolver: the transfer service
resolves the sender's party from the authenticated EVM address, rejects `key_mode` mismatches, and on the
external path refuses a signature whose `SignedBy` does not equal the user's registered fingerprint
(`pkg/transfer/service.go`).

| Seam point | Varies by implementation | Fixed by Canton |
|---|---|---|
| Where the private key lives | Postgres ciphertext (custodial), Snap entropy in MetaMask, cloud KMS (PROPOSED) | The key type in the party's topology; secp256k1 for every party this middleware allocates (2.4) |
| Who holds signing authority | Operator, end user, operator-provisioned HSM (PROPOSED) | The party's registered topology key |
| How the signature is obtained | In-process `SignDER`, wallet JSON-RPC round trip, `kms:Sign` (PROPOSED) | The algorithm of that key; for secp256k1, DER, EC_DSA_SHA_256 over sha256(hash) |
| Call shape | One server call, or a prepare and execute pair | `PreparedTransaction` returned opaque and replayed unmodified |

**Status, stated plainly.** The custodial signer ships and is the default `key_mode`
(`pkg/user/user.go`). The external, user-held path ships too: `/api/v2/transfer/prepare` and
`/execute`, the accept and withdraw pairs, and `/register/prepare-topology` are all registered
unconditionally (`pkg/transfer/http.go`, `pkg/user/service/http.go`). Neither path is behind a feature
flag; selection is per user, by `key_mode`, at registration. The KMS-backed custodial signer and the
unified `pkg/signer` interface are design only (2.3). No
`pkg/signer` package exists: `git ls-files pkg/signer` returns nothing, and the tree contains no
`SignDigest` method and no KMS client.

---

## 2. Three signer implementations

### 2.1 Custodial (shipping)

**Registration generates the key server side.** `RegisterWeb3User` in `pkg/user/service/service.go` verifies
the EIP-191 signature, checks the operator whitelist, then calls `keys.GenerateCantonKeyPair`. That function
reads from `crypto/rand` (`pkg/keys/canton_keys.go`). Each user therefore gets an independent random
secp256k1 key, not one derived from their address.

```
POST /register (signature, message)
      │
      ▼
 verify EIP-191 ──> whitelist ──> GenerateCantonKeyPair (crypto/rand)
                                        │
                                        ├─> SPKI DER ──> AllocateExternalParty ──> Canton topology
                                        │
                                        └─> AES-256-GCM(masterKey) ──> users.canton_private_key_encrypted
```

**One master key for every user, not per-user keys.** `encryptPrivateKey` requires a 32-byte key and wraps
each private key as base64 of `nonce || ciphertext || tag` (`pkg/keys/canton_keys.go`). The key comes from
the environment variable named by `key_management.master_key_env`, which defaults to `CANTON_MASTER_KEY`
(`pkg/config/config.go`), is decoded once at startup, and is held in process memory for the life of the
server (`pkg/app/api/server.go`). Every user row is sealed under that single value.

**There is no envelope encryption, no HSM, and no rotation mechanism.** The master key is raw AES key
material in an environment variable, not a wrapping key over per-user data keys. No key version or key id
column exists on the users table, and no re-encryption command exists in `cmd/`. Rotating the master key
today would mean decrypting and re-encrypting every row with code that has not been written. A database
dump plus that one environment value is complete compromise of every custodial user.

**One config field promises more than the code delivers.** `key_management.key_derivation` is declared,
defaulted to `generate`, and validated as `oneof=generate derive` (`pkg/config/config.go`), but nothing
reads it. `keys.DeriveCantonKeyPair`, the HKDF path over an EVM address and a server seed, is defined and
unit tested and never called from production code. Shipping behavior is random generation whatever the
config says.

**The registration signature does not authorize custody.** The EIP-191 message proves control of the EVM
address and nothing else. Its contents are chosen by the dapp and say nothing about key generation,
encryption, or who may sign. Custody is decided by which registration path the client takes, not by
anything the user signed. A user cannot tell from the signed payload that a key is about to be created for
them and held on the operator's behalf.

**Signing.** A key resolver closure fetches the encrypted key by Canton party id, decrypts it with
`cipher.Decrypt`, and rebuilds a `CantonKeyPair` (`pkg/app/api/server.go`, `pkg/userstore/pg.go`). The
resulting signer calls `SignDER` on the `PrepareSubmission` hash, which sha256-hashes it and delegates to
`SignHashDER`, the same two steps the Snap reproduces. `/api/v2/transfer/custodial`
does prepare, sign, and execute in one request with no user interaction.

**A third custody posture exists and should be named: key transport.** The Canton native path,
`RegisterCantonNativeUser` in `pkg/user/service/service.go`, returns a freshly generated secp256k1 private
key to the caller in the `private_key` field of `RegisterResponse` (`pkg/user/user.go`), documented there as
"Returned for Canton native users (for MetaMask import)". The same path accepts an inbound
`canton_private_key`: `selectKeyToStore` decodes a hex 32-byte key from the request and stores that instead
of the generated one, so the middleware will sign with a key the user transmitted over HTTP. On this path
the Canton signature check can also be disabled outright by `skip_canton_sig_verify` (`pkg/config/config.go`).
Neither raw key direction is Snap related and neither is covered by the custodial or non-custodial labels.

### 2.2 Snap (implemented, flag-gated off)

**The key is re-derived on every call and never persisted.** `deriveCantonKey`
(`canton-snap/packages/snap/src/keyDerivation.ts`) asks for `snap_getEntropy` with
`{version: 1, salt: "canton-network-key-<keyIndex>"}` and no `source` field, then takes sha256 of that
entropy with rejection sampling for a valid secp256k1 scalar. Nothing is written to snap state except an
origin allowlist for silent fingerprint reads (`state.ts`). Because the platform scopes `snap_getEntropy` by
snap ID rather than by calling origin, every consented origin reaches the same Canton identity, and a
`local:` install is a different identity from the `npm:` one.

```
MetaMask vault ──> snap_getEntropy{salt:"canton-network-key-N"}
                        │
                        ▼
                 sha256 + rejection sample ──> privKey ──> compressed pubkey ──> SPKI DER ──> 1220… fingerprint
                        │
 middleware /transfer/prepare ──> hash ──> sha256(hash) ──> snap_dialog ──> ECDSA low-S ──> DER sig ──> /execute
```

**Permissions requested** (`git show origin/main:packages/snap/snap.manifest.json`):

| Permission | What it grants |
|---|---|
| `snap_getEntropy` | Snap-scoped deterministic entropy, unlinkable from the user's BIP-44 wallet keys. The sole key source. |
| `snap_dialog` | The confirmation prompt shown before every export, transaction signature, and topology signature. |
| `snap_manageState` | Encrypted snap-local storage. Used only for the per-origin, per-keyIndex fingerprint allowlist. |
| `endowment:rpc` with `dapps: true` | Lets web pages call the snap's four `canton_*` methods. |

No `endowment:network-access` is requested, so the snap cannot reach the middleware or any other host
itself. Signing methods additionally refuse non-HTTPS callers other than loopback (`origin.ts`), and every
signature requires a dialog approval in `index.ts`.

**The flow is off unless a deployment turns it on.** `VITE_ENABLE_NON_CUSTODIAL` gates the registration
choice screen, the install and sign pages, and the snap hook. Since canton-snap#133 the dApp image reads it
at container start, with the middleware URL and the network, so the same image serves either setting. The
entrypoint refuses to start on any value other than `true`, `false` or unset, and unset means custodial
only. Before #133 the value was folded into the bundle at build time, so no deployed image could turn the
flow on. The server side is not gated: `/register/prepare-topology` and the
`key_mode: external` branch of `/register` are always live, as are the prepare and execute transfer
endpoints that a snap-signed client uses.

### 2.3 Institutional (design only)

**It does not exist in this repository.** There is no `pkg/signer` package (`ls pkg/signer` fails). `go.mod`
contains no match for `aws`, `kms`, `vault`, or `hsm`. No migration under `pkg/migrations` mentions a KMS key
id or any key reference column, and no source file references `ECDSA_SHA_256` or `ECC_SECG_P256K1`. The only
custody abstraction that ships is `keys.KeyCipher`, which presupposes that raw key material is recoverable
in process.

```
NOT IMPLEMENTED

 API ──> Signer interface ──> LocalSigner  ──> AES keystore (today's behavior)
                          └─> KMSSigner    ──> kms:Sign(DIGEST, ECDSA_SHA_256) ──> DER sig
                                                users.kms_key_id replaces canton_private_key_encrypted
```

**The intended shape** is a `Signer` interface
returning a DER signature from a key reference and a digest, with `LocalSigner` wrapping the current
keystore for migration and `KMSSigner` calling AWS KMS with `MessageType=DIGEST` and low-S normalization
applied afterward. Provisioning would replace `canton_private_key_encrypted` with a `kms_key_id`, and the
backend would be selected by config at the point where the cipher is built today. None of this is code.
Treat it as the design that discharges the rotation and blast radius problems named in 2.1, not as a
capability any operator can turn on. A smaller step, KMS-backed encryption of the existing custodial key
blobs, is tracked in [#390](https://github.com/ChainSafe/canton-middleware/issues/390).

**Two ways an institution could connect.** The first needs no change: the institution's own system calls the
prepare and execute endpoints as an external-mode user, gets the signature from its custody provider, and the
middleware sees only a DER signature (6.3). The second puts the provider behind the API server, so the
institution makes one call and the server obtains the signature. That is the custody-partner flow, and like
the rest of this section it is design only:

```mermaid
sequenceDiagram
    autonumber
    participant C as Institution client
    participant A as API server
    participant P as Custody provider API
    participant L as Canton participant
    C->>A: Transfer request (authenticated)
    A->>A: Resolve party, key_mode and the provider key reference
    A->>L: PrepareSubmission
    L-->>A: PreparedTransaction and its hash
    A->>A: Per-key policy (5.1), audit record (5.2)
    A->>P: Sign request: key reference, sha256(hash), transfer details
    P->>P: Provider policy engine and approvals
    alt Approved
        P-->>A: Signature, normalized to low-S DER
        A->>L: ExecuteSubmission, SignedBy = the key's fingerprint
        L-->>A: Update id
        A-->>C: Completed, with the update id
    else Refused, or the prepared transfer expired
        P-->>A: Refusal
        A-->>C: Refused, and nothing is submitted
    end
```

The provider generates the key and exports only the public half, from which the API server builds the
party's topology at registration, as it does for the Snap (3.2). The provider signs the topology hash the
same way it signs transfers. Two limits carry over from the other paths. The transfer details the provider's
policy engine sees come from the API server, and the provider can't check them against the digest unless it
decodes the prepared transaction itself, the same gap as 4.4. And an approval slower than the prepared
transfer's validity window means preparing again, which is why latency is an evaluation criterion (7.3).

### 2.4 Deviations from the proposal

The grant proposal ([#453](https://github.com/canton-foundation/canton-dev-fund/pull/453)) described Ed25519
signing and a BIP-44 derivation path. The implementation differs in two ways, and one custody checklist item
changes with them. The amendment to the proposal makes the same corrections.

**secp256k1, not Ed25519.** Canton would have accepted Ed25519: the Ledger API's `SigningKeySpec` lists
Curve25519, P-256, P-384 and secp256k1 (`pkg/cantonsdk/lapi/v2/crypto.pb.go`). This middleware uses secp256k1
with `EC_DSA_SHA_256` and DER signatures on every path. That gives one key type and one signing routine,
shared by the custodial signer, the Snap, the Go SDK and the cross-language test vectors.

**`snap_getEntropy`, not `m/44'/60'/1'/0/0`.** The Snap derives its key from Snap-scoped entropy (2.2), which
can't be linked to the user's wallet accounts. Restoring the same secret recovery phrase still recovers the
same Canton party.

**The custody checklist asks for the party's key type.** The proposal's "Ed25519 support" item becomes
"support for the party's signing key type" in the amendment, which is secp256k1 today (7.3).

---

## 3. Key derivation and identity

**The Snap holds no key.** It re-derives one on every call and discards it. The chain is four steps,
each of them a pure function of the step before (`packages/snap/src/keyDerivation.ts`,
`packages/snap/src/spki.ts`, `packages/snap/src/fingerprint.ts`):

```
MetaMask wallet seed
  │  snap_getEntropy { version: 1, salt: "canton-network-key-<keyIndex>" }    (no `source` field)
  ▼
32 bytes of snap-scoped entropy
  │  sha256, rejection-sampled against the secp256k1 order (re-hash with a counter byte)
  ▼
secp256k1 private key ──► 33-byte compressed public key
  │  X.509 SubjectPublicKeyInfo DER: ecPublicKey + secp256k1 OIDs, uncompressed point (88 bytes)
  ▼
spkiDer
  │  multihash(sha256(uint32_be(12) || spkiDer)), 12 = TopologyTransactionSignature
  ▼
Canton key fingerprint: "1220" + 64 hex
```

**The MetaMask boundary sits after the first step.** The platform owns the seed and the entropy
derivation, and returns entropy that is deterministic per snap and salt and unlinkable from the user's
BIP-44 account keys. Everything below that line is this Snap's own arithmetic, written against `@noble`
primitives so it can be audited and cross-checked against the Go SDK. The private key exists only inside
the Snap's execution environment, is never persisted to Snap state, and is never returned by any handler.

**Entropy is scoped to the snap ID, not to the calling origin.** The platform derives the entropy path
from a keccak over the snap ID. Two consequences, and neither is obvious. Every origin a user consents to
addresses the same Canton identity, so a dApp cannot get a per-site key and a key leak is not contained
to one site. And a `local:http://localhost:4040` install is a different snap ID from
`npm:@chainsafe/canton-snap`, so it derives a different key, a different fingerprint, and ultimately a
different Canton party. A party allocated during local development cannot be reached from the published
Snap. The derivation module says so in its own header comment, and `packages/snap/test/index.test.js`
asserts the origin half of it under "recovery after wallet restore".

**Recovery follows from the same property.** Because the key is a pure function of the wallet seed and a
fixed salt, restoring MetaMask from the secret recovery phrase restores the Canton identity, with no Snap
backup, no exported key, and no server-side escrow. This is now tested rather than assumed.
`packages/snap/test/index.test.js` installs the Snap twice from one recovery phrase in the MetaMask
simulator and asserts the fingerprint matches and has the shape `1220` plus 64 hex, and asserts that a
different phrase yields a different identity. `packages/snap/test/derivation.test.ts` pins the salt
template literally, asserts that no `source` field is sent, and pins the compressed key, SPKI DER and
fingerprint for known entropy as golden values. Those pins are the recovery guarantee in executable form:
changing any of them orphans every party already allocated against the old derivation.

### 3.1 Three things called fingerprint

Three distinct values in this system are called "fingerprint", two of them live in the same database row
and one of them is called `fingerprint` in the public API while not being the Canton one.

| | Canton key fingerprint | EVM mapping id | Party id suffix |
|---|---|---|---|
| Computed from | `multihash(sha256(uint32_be(12) ‖ spkiDer))` | `keccak256(20-byte EVM address)` | assigned by Canton at allocation |
| Shape | `1220` + 64 hex, no `0x` | `0x` + 64 hex | the part after `::` in `hint::fingerprint` |
| Source | `pkg/keys/canton_keys.go`, `packages/snap/src/fingerprint.ts` | `auth.ComputeFingerprint` in `pkg/auth/evm.go` | participant node |
| In the API | `public_key_fingerprint` on prepare-topology, `signed_by` on transfer execute, `SignedBy` on every Canton signature | `fingerprint` on the register response, the key of `FingerprintMapping` on the ledger | `canton_party` |
| Stored as | `canton_public_key_fingerprint` | `fingerprint` | `canton_party_id` |

**The party id suffix carries the Canton key fingerprint, which is why the two are easy to merge.**
`auth.ExtractFingerprintFromPartyID` (`pkg/auth/canton.go`) splits on `::` and returns the suffix, which
is the full multihash-prefixed Canton key fingerprint and not the EVM mapping id. It carries a branch that
strips a leading `1220`, but that branch requires a suffix longer than 68 characters and a real one is
exactly 68, so it never fires for a party id Canton actually emits. Callers receive the multihash.
Party hints are `user_` plus the first 8 hex characters of the EVM address, which makes a party id look
address-derived when it is not.

**Confusing them fails in three places.** A transfer submitted with the EVM mapping id in `signed_by` is
rejected by `pkg/transfer/service.go`, which compares it against the user's stored
`CantonPublicKeyFingerprint`. A `FingerprintMapping` keyed on a Canton key fingerprint is invisible to
`GetFingerprintMapping` lookups that pass the keccak mapping id, which is how `TransferByFingerprint` and
the bridge resolve an address to a party (`pkg/cantonsdk/token/client.go`, `pkg/cantonsdk/bridge/client.go`).
And a Canton signature whose `SignedBy` is not the exact multihash of the registered key is rejected by the
participant, not by us. One existing inconsistency is worth naming: `RegisterCantonNativeUser`
(`pkg/user/service/service.go`) writes the party's key fingerprint into the same mapping field that the
other two registration paths fill with the keccak mapping id, so mappings created by that path are not
reachable by an EVM-address lookup.

### 3.2 Binding party to key at registration

**The server never trusts a client-asserted fingerprint.** Non-custodial registration is two calls.
On prepare-topology the client submits a hex compressed public key, which `compressedKeyToSPKI`
(`pkg/user/service/service.go`) decompresses and re-encodes to SPKI DER with
`keys.MarshalSPKIPublicKey`; the client's own fingerprint is not part of the request. That SPKI is handed
to the participant's `GenerateExternalPartyTopology`, and the fingerprint returned to the client as
`public_key_fingerprint` is the participant's `PublicKeyFingerprint`, computed by Canton from the key
bytes. The middleware can compute the same value independently through `CantonKeyPair.Fingerprint()`, and
the Snap computes it a third time; all three agree by construction, and the Go and TypeScript
implementations are cross-checked by vector tests.

**The second call closes the loop.** The cached SPKI is compared byte for byte against the key resubmitted
with the signature, the user's DER signature over the topology multi-hash is passed to
`AllocateExternalParty` with `SignedBy` set to that fingerprint, and the ledger accepts the allocation only
if the signature verifies under the key named in the topology. The resulting party id and the fingerprint
are then stored together on the user row, which is what every later authorization check reads.

---

## 4. Signing flows

### 4.1 Registration and topology

Non-custodial registration is a two round trip handshake. It carries two signatures from two different
keys: an EIP-191 signature from the user's EVM key, which proves who is registering, and an ECDSA
signature from the Snap's Canton key, which authorises the party's own onboarding topology.

```
dApp (browser)        Canton Snap            API server             Canton participant
      |                    |                      |                         |
      | canton_getPublicKey (keyIndex 0)          |                         |
      |------------------->| dialog, derive       |                         |
      |<-------------------| compressedPubKey, spkiDer, fingerprint         |
      |                    |                      |                         |
      | personal_sign("register:<unix>")          |                         |
      |                    |                      |                         |
      | POST /register/prepare-topology           |                         |
      |   X-Signature, X-Message, canton_public_key                         |
      |------------------------------------------>| verify EIP-191,         |
      |                    |                      | not registered,         |
      |                    |                      | whitelist, 33b -> SPKI  |
      |                    |                      |------------------------>| GenerateExternal-
      |                    |                      |<------------------------| PartyTopology
      |<------------------------------------------| topology_hash,          |
      |                    |                      | registration_token      |
      | canton_signTopology(topology_hash)        |                         |
      |------------------->| dialog, sha256(multiHash), ECDSA DER           |
      |<-------------------| derSignature         |                         |
      |                    |                      |                         |
      | POST /register {key_mode: external, registration_token,             |
      |   canton_public_key, topology_signature, signature, message}        |
      |------------------------------------------>| GetAndDelete token,     |
      |                    |                      | SPKI bytes.Equal check  |
      |                    |                      |------------------------>| AllocateExternalParty
      |                    |                      |<------------------------| party id
      |                    |                      |-- CreateFingerprintMapping -->
      |<------------------------------------------| party, fingerprint      |
```

**The Snap generates the key material and the server never sees the private half.**
`canton_getPublicKey` derives the key, shows a confirmation dialog naming the origin, the key index and
the Canton fingerprint, and returns the compressed secp256k1 public key, its SPKI DER encoding and the
fingerprint (`packages/snap/src/index.ts` in canton-snap). The dApp forwards only the 33 byte compressed
key as `canton_public_key` (`packages/dapp/src/hooks/useRegistration.ts`).

**The server generates the topology.** `PrepareExternalRegistration` (`pkg/user/service/service.go`)
verifies the EIP-191 signature, rejects an address that is already registered, checks the whitelist,
decompresses the 33 byte key back to SPKI DER (`compressedKeyToSPKI`), and calls Canton's
`GenerateExternalPartyTopology` with a party hint built from the first eight hex characters of the EVM
address. The resulting topology transactions, multi-hash and key fingerprint are held in an in-process
cache under a UUID registration token with a five minute TTL (`pkg/user/service/topology_cache.go`). The
response carries `topology_hash`, `public_key_fingerprint` and `registration_token`, and nothing else.

**What the user signs in step two is the topology multi-hash.** `canton_signTopology` requires exactly 34
bytes with the `0x1220` SHA-256 multihash prefix (`packages/snap/src/validation.ts`), sha256 hashes it to
match Canton's `EC_DSA_SHA_256`, and produces a low-S DER signature. The dialog warns that topology
transactions can register an identity, rotate keys or change party membership.

**What the server enforces on register.** `registerExternalWeb3User` re-checks that the address is still
unregistered, consumes the registration token atomically through `GetAndDelete` so a token is single use
(a missing token is a 404 and an expired one a 410), re-derives SPKI from the resubmitted
`canton_public_key` and compares it byte for byte against the key cached in step one, rejecting a mismatch
with "canton_public_key does not match the key from prepare-topology". It then calls
`AllocateExternalPartyWithSignature` (`pkg/cantonsdk/identity/client.go`), which attaches the DER
signature with `SignedBy` set to the topology fingerprint. The middleware does not verify that signature
itself. Canton does, when it validates the onboarding transactions. The user row is written by
`user.NewExternal`, which records the Canton key fingerprint and leaves the encrypted key column empty.

**The EIP-191 signature on both registration endpoints is not timestamp checked.** Both call
`auth.VerifyEIP191Signature` and neither calls `ValidateTimedMessage`, so the message is any string the
client chooses. Replay is bounded by the already-registered conflict and the whitelist rather than by
message freshness.

### 4.2 Transfer

```
dApp (browser)        Canton Snap            API server             Canton participant
      |                    |                      |                         |
      | personal_sign("transfer:<unix>")          |                         |
      | POST /api/v2/transfer/prepare             |                         |
      |------------------------------------------>| recover address,        |
      |                    |                      | key_mode=external,      |
      |                    |                      | recipient + token guards|
      |                    |                      |------------------------>| PrepareSubmission
      |                    |                      |<------------------------| prepared tx + hash
      |                    |                      | cache PreparedTransfer  |
      |<------------------------------------------| transfer_id,            |
      |                    |                      | transaction_hash,       |
      |                    |                      | party_id, expires_at    |
      | canton_signHash(transaction_hash, metadata)                         |
      |------------------->| origin gate, dialog, sha256(hash), ECDSA DER   |
      |<-------------------| derSignature, fingerprint                      |
      |                    |                      |                         |
      | personal_sign("transfer:<unix>")  (a second, fresh auth signature)  |
      | POST /api/v2/transfer/execute             |                         |
      |   {transfer_id, signature, signed_by}     |                         |
      |------------------------------------------>| fingerprint binding,    |
      |                    |                      | GetAndDelete prepared tx|
      |                    |                      |------------------------>| ExecuteSubmission-
      |                    |                      |<------------------------| AndWait
      |<------------------------------------------| {"status":"completed"}  |
```

**Prepare does all the policy work.** `TransferService.Prepare` (`pkg/transfer/service.go`) rejects an
unsupported token symbol, validates `validity_seconds` as positive and small enough that the conversion to
a `time.Duration` cannot overflow, loads the sender by recovered EVM address and refuses anything that is
not `key_mode=external`, and requires exactly one of `to` or `to_party_id`. A raw party id additionally
goes through the sender whitelist and `checkRecipientParty`, which allows an unregistered recipient only
for tokens marked `external_transfer` in token config and only when the participant's topology knows the
party. Self transfers and transfers to the issuer party are refused. Only then does it call Canton's
`PrepareSubmission`, cache the prepared transaction, and return the hash hex encoded with an `0x` prefix.

**Execute binds the signature to the registered key.** `TransferService.Execute` looks the sender up by
the authenticated EVM address and compares the submitted `signed_by` against the fingerprint stored at
registration: `if sender.CantonPublicKeyFingerprint != req.SignedBy`, it returns 403 "signature fingerprint
does not match registered key". That is the whole of the server side binding. It is an equality check
against the user row, not a cryptographic verification. The prepared transaction is then pulled from the
cache with `GetAndDelete`, so a `transfer_id` is single use (404 if unknown, 410 if expired), and the DER
bytes are submitted through `ExecuteSubmissionAndWait` with `SignatureFormat_SIGNATURE_FORMAT_DER` and
`SigningAlgorithmSpec_SIGNING_ALGORITHM_SPEC_EC_DSA_SHA_256` (`pkg/cantonsdk/token/client.go`). Canton
performs the actual signature verification against the key in the party's topology, and a
`InvalidArgument` or `PermissionDenied` rejection is mapped back to a 403.

**Accept and withdraw follow the same shape.** `POST /api/v2/transfer/incoming/{contractID}/prepare` and
`.../execute`, and the withdraw pair under `/outgoing/{contractID}/`, reuse the same prepare, sign, execute
sequence and the same cache (`pkg/transfer/http.go`). Custodial users get single call variants instead,
where the middleware signs server side.

### 4.3 Authentication on the transfer endpoints

**These endpoints do not take a bearer token.** `authenticateEVM` (`pkg/transfer/http.go`) reads
`X-Signature` and `X-Message`, requires both, validates the message's age, recovers the address with
`auth.VerifyEIP191Signature` and returns it checksummed. The EIP-191 prefix applied during verification is
the standard `personal_sign` one (`pkg/auth/evm.go`). The message convention is `{prefix}:{unix_seconds}`,
and the dApp sends prefixes such as `transfer`, `prepare-accept`, `execute-accept`, `prepare-withdraw`,
`execute-withdraw` and `withdraw-custodial` (`packages/dapp/src/lib/transfer.ts`). The maximum age is five
minutes, from `messageMaxAge` in the same file. The read endpoints are different: they are wrapped in the
`readAuth` middleware. That is JWT middleware when the `auth` configuration block is present and a
passthrough when it is absent. All three shipped api-server configurations supply the block, so a
deployment built from them is access-controlled. The caveat is the failure mode rather than the shipped
default: omitting the block does not fail startup, it logs a warning and leaves the handlers resolving the
caller from an unverified address query parameter. Section 9 records it.

**The prefix is not validated.** `auth.ValidateTimedMessage` takes the substring after the last colon,
parses it as a Unix timestamp and checks that it is within `maxAge`. Nothing inspects the text before the
colon, so the prefixes are documentation for humans and not an enforced binding. A header pair signed for
`transfer` is accepted verbatim by the withdraw and accept endpoints, and so is any string at all that ends
in a fresh timestamp.

**The signed message is also not bound to the request body.** It covers a prefix and a timestamp, not the
amount, the recipient, the `transfer_id` or the token. One captured `X-Signature` and `X-Message` pair
therefore authorises any call to any of these endpoints as that address until the timestamp ages out. The
consequences, and what still limits them, are in the threat model section.

### 4.4 What the Snap actually signs

**An opaque 32 byte hash.** `canton_signHash` validates only that the parameter is 32 bytes of hex
(`packages/snap/src/validation.ts`) and gates the origin to HTTPS or a loopback host
(`packages/snap/src/origin.ts`). It has no Daml interpreter, no view of the prepared transaction, and no
network permission with which to fetch one, so it cannot independently derive what that hash commits to.

**The human readable details in the dialog come from the dApp.** The operation, token symbol, amount,
recipient and sender are free text `metadata` parameters, length capped at 200 characters each, rendered
beside the hash. The dialog says so in as many words: "Transaction details (reported by the dApp; the snap
cannot yet verify these against the hash):". When no metadata is supplied the dialog instead shows
"⚠ RAW HASH SIGNING — the dApp did not provide any transaction context. Approve only if you trust this
dApp." (`packages/snap/src/dialogs.ts`).

**A compromised or malicious dApp can therefore show one transfer and have the user sign another.** The
prepared transaction envelope path that would let the Snap recompute the hash from a canonical encoding is
not shipped. `validation.ts` records the reason: the envelope check is "temporarily removed" pending
envelope emission from canton-middleware. This is the single largest residual weakness in the signing path
and it is treated as such in the threat model section.

---

## 5. Authorization policy

**Authentication says who is calling. Authorization says what that caller may do with which key.** The
seam described in section 1 deliberately knows nothing about either, so both live above it, and the
policy is thinner than the architecture allows for.

**What is enforced per request today.** Four checks, in this order, on the external transfer path:

| Check | Where | What it prevents |
|---|---|---|
| EIP-191 signature over a timestamped message | `pkg/auth/evm.go` | A caller acting as an address they do not control |
| `key_mode` must be `external` | `pkg/transfer/service.go` | A custodial user driving the non-custodial flow, and the reverse |
| `signed_by` must equal the fingerprint stored at registration | `pkg/transfer/service.go` | A signature from a key the party never registered |
| The prepared transfer's party must equal the caller's party | `pkg/transfer/service.go` | Consuming or destroying another user's prepared transfer |

**The key resolver has no policy at all.** It takes a party id and returns a signer. It receives no caller
identity, no session, and no `key_mode`, so every custodial key in the database is reachable from it given
only a party id. That is sound exactly as long as every caller above it resolves the party from an
authenticated identity rather than from request input, which is the invariant the four checks above
maintain. It is an invariant held by convention rather than by the type system, and a future endpoint that
takes a party id from the request body would break it silently. A resolver that took a caller identity
alongside the party id would make the invariant structural.

**Per-key policy is the dimension that does not exist yet.** The grant's institutional path implies
policies attached to a key rather than to a user: value limits, allowed counterparties, time windows,
dual control above a threshold. Nothing in the tree expresses any of that. A custodial key signs whatever
the service layer asks it to sign, without limit. For the institutional path this is not optional, because
it is usually the custody provider's own policy engine that enforces it, and the middleware has to be able
to express the policy in the provider's terms and to fail closed when the provider refuses.

**Where that policy should live.** Not in the signer, which should stay two methods wide, and not scattered
across handlers. The natural home is a policy check between the service layer and the resolver, evaluated
against the prepared transaction rather than the raw request, because the prepared transaction is the only
representation that both the operator and the ledger agree on. That is a design position, not an
implementation: no such layer exists today.

### 5.1 Per-key policy (design)

**Nothing in this subsection is implemented.** A policy belongs to a key rather than to a user, and it is
evaluated against the prepared transaction before any signer is asked for a signature.

| Rule | Evaluated against | Paths |
|---|---|---|
| Value limit per transaction, per instrument | The amount in the prepared transaction | Custodial, institutional |
| Rolling daily limit | This key's executed transfers in the last 24 hours | Custodial, institutional |
| Allowed counterparties | The recipient party | All |
| Allowed instruments | The instrument id | All |
| Time window | Server time at prepare | Institutional |
| Dual control above a threshold | The amount | Institutional, through the provider's approvals |
| Frozen | A per-user flag the operator sets | All |

**How each path applies it.**

- **Custodial.** The check sits between the service layer and the key resolver, so a refusal means no
  signature is ever produced.
- **Snap.** The user's approval in MetaMask is the signing decision, but the server can still refuse at
  prepare, before the user is asked, and at execute, if the key has been frozen in between.
- **Institutional.** The middleware checks the same rules first, and the provider then applies its own policy.
  A refusal on either side ends the request, and the middleware never retries a refused request another way.

**It fails closed.** If a rule can't be evaluated, because the policy store is unavailable or the instrument is
unknown, the request is refused.

**The freeze rule closes a gap that exists today.** The operator can't fully stop a compromised party: the
allowlist gates registration, transfers to a raw party id and custodial sends, but not an external user's
transfers to other registered users, and user rows have no disable flag (8.4). As long as only the operator holds
Ledger API credentials for the participant, the API server is the only route by which a user's transaction
reaches the ledger, so a freeze checked at prepare and execute would stop that party.

### 5.2 Signing audit log (design)

**What exists today is operational logging.** The transfer service's logging wrapper (`pkg/transfer/log.go`)
writes an Info line when each prepare, execute, accept, withdraw and custodial send starts and ends:

- on prepare, the sender's EVM address, the recipient, the amount and the token, then the transfer id and the
  party;
- on execute, the transfer id, `signed_by` and the outcome, with the signature itself redacted.

The custodial accept worker logs each offer it accepts (`pkg/custodial/accept_worker.go`). These lines go to
standard output with the rest of the server's logs, and they're kept for as long as the operator's log
pipeline keeps them. They don't record the transaction hash, the calling origin or a policy result, and
nothing makes them tamper-evident, so they aren't an audit log.

**The design.** The API server writes one record per signing request, before the signature is used:

| Field | Content |
|---|---|
| Party | The party id, the key fingerprint and the `key_mode` |
| Transaction | The `PrepareSubmission` hash and the transfer id |
| Origin | The authenticated EVM address, the endpoint and a request id, plus the browser's `Origin` header where present |
| Decision | Signed, refused by policy, refused by the user or the provider, or expired |
| Policy result | Which rules ran, and which one refused |
| Timestamps | At prepare and at the decision, with the Canton update id on success |

**Who records the decision.**

- **Custodial.** The server is the signer, so it records the decision itself.
- **Snap.** The decision happens in MetaMask, and the Snap has no network access with which to report it. The
  server records the prepare, then the execute or the expiry. An expired prepare means the user declined or
  abandoned the request, and the server can't tell which.
- **Institutional.** The server records its side, and the provider keeps its own log of approvals. The request
  id joins the two.

**Storage.** An append-only table in the API server's PostgreSQL. The server's database role can insert into
it but not update or delete, and each record carries the hash of the one before it, so a removed or edited
record breaks the chain. If the record can't be written, the request is refused.

**Retention.** A proposed default of five years, configurable so an operator can match its own record-keeping
obligations.
The API server never deletes records itself.

**Who can read it.** The operator's security and compliance staff, through a read-only database role. No API
endpoint exposes it. The records link EVM addresses to parties, which the privacy model keeps private
(`docs/SECURITY_AND_PRIVACY_MODEL.md`).


---

## 6. Threat model

The three custody modes are three separate signing surfaces. They share the transaction-building code and
nothing else, so a compromise of one does not propagate to the others, and each has to be reasoned about
on its own terms.

### 6.1 Custodial signing

**The master key is the entire boundary.** Custodial private keys are stored AES-256-GCM encrypted in the
`users` table, and the key that decrypts them is a single 32-byte value read from one environment variable
at startup (`CANTON_MASTER_KEY` by default, `pkg/config/config.go`). One key covers every custodial user in
the deployment, and `encryptPrivateKey` in `pkg/keys/canton_keys.go` passes no additional authenticated
data, so a ciphertext is not cryptographically bound to the row it sits in. An attacker with write access to
the database and no key at all can move user A's encrypted blob onto user B's row and the decrypt will
succeed.

**Signing has no per-request authorization inside the process.** The key resolver wired in
`pkg/app/api/server.go` takes a Canton party id and returns a signer. Any code path that reaches it with a
custodial party id gets a signature. Authorization lives in the HTTP layer above, so a request-forgery or
deserialization bug anywhere in the API server is directly a signing bug.

**Custodial users do not consent to inbound transfers.** `pkg/custodial/accept_worker.go` polls the indexer
and accepts every pending `TransferOffer` addressed to a custodial party, with no user in the loop.

| Threat | Attacker | Impact | Status today |
|---|---|---|---|
| Master key disclosure (env dump, core dump, config leak) | Anyone who reads process environment or deploy config | Every custodial key decrypts; total loss of all custodial assets | Not mitigated. Single key, no HSM, no per-user wrapping |
| Database read without the master key | DB-level attacker, backup theft | Ciphertext only; no signing capability | Mitigated by AES-256-GCM |
| Database write without the master key | DB-level attacker | Key blobs swappable between rows because GCM is used with no AAD | Not mitigated |
| Compromise of the API process | RCE, supply chain, malicious operator | Signer available for any custodial party on demand | Not mitigated. Accepted trust assumption of the mode |
| Unwanted inbound asset delivery | Any party that can address an offer | Auto-accepted by the worker | Not mitigated, by design |

### 6.2 Snap signing

**The Snap signs a 32-byte hash and cannot verify what it represents.** Its own dialog says so. From
`packages/snap/src/dialogs.ts` on `origin/main`, the transaction dialog renders the literal string
`"Transaction details (reported by the dApp; the snap cannot yet verify these against the hash):"` above the
operation, token, amount, recipient and sender fields. Every one of those fields arrives as a dApp-supplied
string in `params.metadata`, length-capped at 200 characters by `validateMetadata` in
`packages/snap/src/validation.ts` and otherwise unchecked. So a malicious or compromised dApp can present a
1 DEMO transfer to a familiar recipient while handing over the hash of a transfer of the user's entire
balance to an attacker party, and the user who approves signs the second one. This is the most serious
weakness in the non-custodial path.

**With no metadata the dialog degrades to an explicit warning** rather than a silent signature. The else
branch renders `"⚠ RAW HASH SIGNING — the dApp did not provide any transaction context. Approve only if you
trust this dApp."` That is the correct failure mode, but it is a warning, not a check.

**The fix is specified and not shipped.** The header comment in `packages/snap/src/validation.ts` records
that the prepared-transaction envelope path, in which the Snap recomputes the canonical SHA-256 multihash
from the transaction body itself, is temporarily removed pending envelope emission from canton-middleware.
Until the middleware emits that envelope, there is no version of this Snap that can close the gap.

**Keys are scoped to the snap ID, not to the calling origin.** `snap_getEntropy` is keyed by the installed
snap's ID, so every origin the user has ever consented to addresses the same Canton identity at a given
`keyIndex`. There is no per-site identity separation. A corollary that matters in testing is that a `local:`
install and an `npm:` install are different snap IDs and therefore different parties.

**When the Snap prompts, and when it does not.** `canton_getPublicKey`, `canton_signHash` and
`canton_signTopology` prompt on every single call with no caching of any kind (`packages/snap/src/index.ts`).
Only `canton_getFingerprint` caches consent, and it caches per `(origin, keyIndex)` pair in
`packages/snap/src/state.ts`. The dialog discloses this: `"This dApp wants to read this Canton identity.
Approving will let this dApp read it silently from now on for this same key index. Other key indices will
still require a fresh prompt."` The store holds at most 200 origins and 32 key indices per origin. Both caps
evict FIFO, and the global cap evicts the oldest origin outright when a new one is approved. Eviction only
causes a re-prompt, so it fails safe. There is no RPC method to revoke a granted consent. Reinstalling the
Snap is the only way to clear the store.

**Origin gating covers the signing methods only.** `assertSigningOrigin` in `packages/snap/src/origin.ts`
rejects anything that is not HTTPS or an IANA loopback host, and it is called from `handleSignHash` and
`handleSignTopology` and from nowhere else. A plain-HTTP non-loopback page can therefore still reach
`canton_getPublicKey` and `canton_getFingerprint`, both of which are dialog-gated and disclose public
material only.

| Threat | Attacker | Impact | Status today |
|---|---|---|---|
| Metadata lies about the hash | Malicious or XSS-compromised dApp | User approves a transfer of attacker's choosing | Not mitigated. Disclosed in the dialog; envelope verification is pending |
| Raw hash with no context | Any dApp | Blind signature | Warned, not blocked |
| Cross-origin identity linkage | Any two consented origins | Both see the same Canton party | Not mitigated. Platform behavior of `snap_getEntropy` |
| Silent fingerprint enumeration across key indices | A consented origin | Limited to the exact `(origin, keyIndex)` pairs approved | Mitigated by per-keyIndex consent |
| Stale consent after a site is compromised | Attacker who takes over a previously trusted origin | Silent fingerprint reads resume | Not mitigated. No revoke method |
| Key exfiltration from the Snap | Malicious bundle | None over the network | Mitigated. `snap.manifest.json` requests no `endowment:network-access` |
| Malicious version published to npm | Attacker with a maintainer's npm account | Code that signs as every user who installs it | Partly mitigated. Releases come only from the release workflow, with provenance, so a version without it stands out. npm refuses token publishes only if the package's publishing setting disallows them |
| Malicious change merged before a release | Compromised maintainer account, or a missed review | The same | Partly mitigated. `main` is protected and asks for an approving review; the publish job has no separate approval |
| Bundle swapped after the build | Attacker between the build and the install | MetaMask refuses the install | Mitigated. MetaMask checks the bundle against the manifest's `shasum`, and the bundle reproduces from the tag |
| An update that adds permissions | Any of the above | Network access alongside the key | Mitigated. MetaMask asks the user to approve an update's new permissions |

**Supply chain.** The Snap runs inside MetaMask with the user's Canton key, so whoever can change the code users
install can sign as them. The ways in are npm, the maintainers' accounts and the release workflow. What stands
in the way:

- **Trusted publishing.** From 1.0.0, versions are published by the `release-please.yml` workflow of
  `ChainSafe/canton-snap` through npm's OIDC trusted publishing, with no npm token to steal. Each carries an SLSA
  provenance attestation naming the commit and the workflow run, which `npm audit signatures` verifies.
- **The workflow builds what was reviewed.** It runs only for a release-please release, checks out the release
  tag, checks that the tag, `package.json` and `snap.manifest.json` agree on the version, and runs lint and both
  test suites before it publishes.
- **The bundle reproduces.** Built from the `snap-v1.0.1` tag with Node 22.20.0, `dist/bundle.js` is
  byte-identical to the npm 1.0.1 tarball (the release job builds on Node 20). The build writes the manifest
  `shasum` that npm carries; the manifest committed at the tag had a stale one, which canton-snap#135 corrects.
  The comparison is manual: CI doesn't compare against npm.
- **MetaMask checks the bundle and the permissions.** It refuses a bundle whose hash doesn't match the
  manifest, and it shows an update's new permissions for approval before the update runs.

**What isn't covered.** The publish job has no approval step of its own, so a merged release PR publishes
without a second sign-off. And the dApp asks for `^1.0.1` (canton-snap#132), so a new 1.x release reaches new
installs without a dApp change. The registry listing in M6 adds a gate: stock MetaMask installs only the
versions MetaMask's registry has approved.

### 6.3 Institutional signing

**No institutional signing integration exists in this repository.** Grepping `pkg/` for `institutional` and
for any key mode other than the two defined in `pkg/user/user.go`, `custodial` and `external`, returns
nothing. What exists is the `Signer` interface in `pkg/cantonsdk/token/types.go`, two methods wide, and the
`key_mode: external` prepare and execute HTTP flow, which accepts a DER signature produced anywhere. An
institutional deployment is therefore an external-mode user whose signature comes from an HSM or a custody
provider instead of a browser, and the middleware cannot distinguish the two.

| Threat | Attacker | Impact | Status today |
|---|---|---|---|
| Hash substitution between middleware and custody provider | Attacker on the integration path | Institution signs the wrong transaction | Not mitigated here. Inherits 6.2's opaque-hash problem with no dialog at all |
| Provider-side key compromise | Custody provider insider | Full authority over that party | Out of scope. Belongs to the provider's own model |
| Policy enforcement at the provider | n/a | Nothing in this middleware expresses or checks a provider policy | Not implemented |

### 6.4 Threats common to every surface

**A prepared transfer is bound to the party that prepared it.** The cache's owner-aware retrieval in
`pkg/transfer/cache.go` evaluates ownership under its own lock and refuses a foreign transfer id without
removing the entry, so `Execute` returns 403 and the rightful owner is unaffected. Before that existed,
retrieval deleted first and the caller checked afterwards. Any authenticated caller who learned another
user's transfer id could therefore destroy it: never steal it, because Canton verifies the signature
against the sending party's key, but consume it before the signature was ever checked. Doing the check
under the lock also means a refused probe cannot reset the entry's deadline, which a restore-after-delete
shape would have allowed.

**The topology hash encoding the Snap requires is not guaranteed by anything upstream.**
`parseTopologyHash` demands exactly 34 bytes prefixed with `0x1220`, the SHA-256 multihash prefix. On the
middleware side, `ExternalPartyTopology.MultiHash` is a bare `[]byte` copied verbatim from the Ledger API's
`GenerateExternalPartyTopologyResponse.multi_hash` (`pkg/cantonsdk/identity/client.go`), and no code in this
repository asserts its length or its prefix before handing it to a client. The two sides agree today because
Canton happens to emit that encoding. If it ever changes, or if a participant emits a bare digest, the Snap
rejects a hash the middleware considers valid and external-party registration breaks with an error that
points at the wrong component. This is a latent interop risk, not an exploit.

**Canton signature verification at registration can be switched off.** `skip_canton_sig_verify` in
`pkg/config/config.go` defaults to false, and the mainnet defaults file pins it to false, but the Docker
defaults file reads it from an environment variable. An operator who sets it lets any caller register
against a Canton party id they do not control.

---

## 7. Custody evaluation

Two of the three models below are implemented. The institutional column is a specification: there is no
`pkg/kms`, no provider SDK in `go.mod`, and no occurrence of KMS or of any provider name from the grant's
evaluation set anywhere in the Go tree. It appears because the interface it will implement already exists.

| | Custodial | Snap (non-custodial) | Institutional |
|---|---|---|---|
| Who holds the key | The operator. Generated server side at registration by `keys.GenerateCantonKeyPair`, AES-256-GCM encrypted under a master key read from the environment, stored in `users.canton_private_key_encrypted` | The user. Re-derived inside MetaMask from `snap_getEntropy` on every call, never persisted, never transmitted | The custody provider, or a cloud KMS under the operator's account |
| Who can sign | The operator, unilaterally, with no user involvement | Only the user, per transaction, behind a MetaMask dialog | The provider, within whatever per-key policy the operator configures there |
| What a server compromise yields | The database alone yields ciphertext. The API process together with the master key yields signing authority over every custodial user's assets | A signature on a transaction of the attacker's choosing, for any user who approves once. The prompt is not a stop: until the Snap verifies the prepared envelope it cannot bind the hash it signs to the details it renders, so a substituted hash is approved as if it were the real one | The ability to request signatures. What that is worth depends on the provider-side policy, not on this middleware |
| Recovery | Operator restores from a database backup. The user holds nothing to restore from | Restore the same MetaMask secret recovery phrase and install the same snap ID | The provider's own key recovery procedure |
| Status | Shipped | Implemented in canton-snap | Not implemented |

### 7.1 Migration between modes

**A registered user cannot change custody mode, and the Canton key cannot be rotated.** The store interface
in `pkg/user/service` exposes `CreateUser`, two getters, `UserExists` and `DeleteUser`, with no update of
any kind, and `pkg/userstore` matches it; `evm_address` is unique, so re-registering the same address is
rejected as a conflict. `pkg/cantonsdk/identity` writes topology in its three allocation methods,
`AllocateExternalParty` and `AllocateExternalPartyWithSignature`, both of which onboard a new party. There
is no rotate, no add-key and no topology-update method on the client.

**So migration means a new identity.** A custodial user who later wants self-custody registers a different
EVM address in external mode and gets a different Canton party. Holdings do not follow: they have to be
moved as ordinary CIP-56 transfers, and the old party keeps whatever else it was a stakeholder on. The Snap
has the same property internally: canton-snap's README states there is no migration path between snap IDs.
Custody is a one-way decision at signup rather than a setting, and integrators should present it that way.

### 7.2 The `key_mode` field

**Two values, defined in `pkg/user/user.go`** as `KeyModeCustodial` ("custodial") and `KeyModeExternal`
("external"). The column is `notnull default 'custodial'`.

**The field is not serialized consistently, and the asymmetry is load-bearing.** On `RegisterRequest` and
`RegisterResponse` it carries `omitzero`. The custodial registration path returns a response that never
sets it, so the field is absent from the body, while the external path sets it explicitly. On the `User`
model returned by `GET /profile` the tag is a plain `json:"key_mode"`, so there it is always present. A
caller must read an absent `key_mode` on `/register` as custodial, and must not write one parser that
requires the field on both surfaces. The transfer endpoints then enforce the distinction rather than infer
it: a custodial user calling a prepare/execute route is rejected with "prepare/execute API requires
key_mode=external", an external user calling a server-signed route with "this endpoint requires
key_mode=custodial". The mode does not select which flow is faster. It selects which flows are reachable.

### 7.3 Institutional evaluation framework

**The first filter is technical, and it eliminates most Ethereum-oriented providers.** The parties this
middleware allocates sign with `SIGNING_ALGORITHM_SPEC_EC_DSA_SHA_256` over `SIGNING_KEY_SPEC_EC_SECP256K1`,
submitted as `SIGNATURE_FORMAT_DER` (2.4). The contract is `SignDER(message []byte) ([]byte, error)` in
`pkg/cantonsdk/token/types.go`, and what it signs is sha256 of the hash returned by `PrepareSubmission`.
Nothing in that path is an EVM transaction, so a provider that only signs Ethereum-style transactions, with
its own hashing over an RLP or typed envelope, cannot serve this interface. Raw secp256k1 digest signing
with a DER or recoverable (r, s) output is the entry condition, checked before anything else.

**The remaining criteria** are applied only to providers that pass that filter:

| Area | Criterion | Why it matters here |
|---|---|---|
| Technical | A party can be allocated against a provider-generated key, with only the public key exported, as SPKI or a raw point | Registration needs only the public half (3.2) |
| Technical | Per-key policy expressive enough for 5.1, with a refusal returned as an error | The middleware fails closed on a refusal |
| Operational | Signing latency, approvals included, inside the prepared transfer's validity window | A slower signature means preparing again |
| Operational | An exportable audit log carrying the middleware's request id | Joins the provider's record to the middleware's (5.2) |
| Jurisdiction | Where the provider is licensed and supervised, where its keys and signing infrastructure sit, and which law governs the contract | Decides which institutions can use it, and whether custody stays inside their jurisdiction |
| Compliance | Independent attestation (SOC 2 Type II or ISO 27001), regulatory status as a custodian, insurance of keys in custody, and incident-notification terms | What an institution's own compliance review asks for |
| Commercial | Pricing (per key, per signature or by assets held), minimums and onboarding fees, contract term, service levels, and exit terms, including whether the key can leave with the institution | Running cost per party, and lock-in, since a party can't be re-keyed through this middleware (7.1) |

**The gate is the grant's, reproduced unchanged.** Track A, preferred, is a partnership integration against
an established custody provider, evaluation set Fireblocks, BitGo, Anchorage Digital and Copper plus any
further providers identified. Track B is the fallback if no partnership is reached on commercially or
technically acceptable terms within the first four weeks of the workstream, and is an in-house KMS-backed
signer against AWS KMS as primary target, abstracted so a second provider can be added without rework. The
trigger is week four, the criterion is acceptable terms, the default outcome is Track B. Both tracks end at
the same signer interface, so the choice never reaches orchestration code.

| | Track A: provider partnership | Track B: in-house KMS signer |
|---|---|---|
| Chosen when | By week four, a provider passes the technical filter and the jurisdiction and compliance criteria, and agrees terms | Week four ends without that |
| Must also show | A party allocated on DevNet against a provider key, and one transfer signed through the provider | AWS KMS signs with an `ECC_SECG_P256K1` key in `DIGEST` mode, and the signature, normalized to low-S, verifies on DevNet |
| Ends at | The signer interface (2.3) | The signer interface (2.3) |

**No custody provider has been engaged.** The workstream has not started, and no integration code exists (2.3).

---

## 8. Runbooks

Four procedures for the risks above. The commands assume the Kubernetes manifests in
`deployments/kubernetes`, in namespace `$NS`.

### 8.1 Master key rotation and compromise

**What it protects.** `CANTON_MASTER_KEY` decrypts every custodial user's Canton key (2.1). On Kubernetes it
comes from the `canton-middleware-api-secrets` Secret, under the variable named by
`key_management.master_key_env`. Keep a copy outside the cluster: if it is lost, every custodial key is lost
with it.

**Routine rotation isn't possible yet.** There is no key-version column and no re-encryption command (2.1), so
changing the value makes every stored key undecryptable. Rotation needs a tool that decrypts each custodial row
with the old key and re-encrypts it with the new one in a single transaction, recording a key version per row
so the server accepts both keys during the switch. Until that tool exists, don't change the value.

**Suspected compromise.**

1. **Decide the scope.** The master key decrypts nothing without the database, and the database alone yields
   only ciphertext (6.1). If both may be exposed, a backup included, treat every custodial key as compromised.
2. **Stop signing.** `kubectl -n $NS scale deploy/canton-middleware-api --replicas=0` stops the `/eth`
   transfers, the custodial endpoints and the accept worker. It also stops Snap users' transfers, which go
   through the same server.
3. **Rotate the rest of the Secret.** An exposure of one value usually exposes the whole Secret, so also rotate
   the Ledger API client secret, the JWT signing key, the admin API key and the database credentials, and
   restrict access to the database and its backups. Keep the API server's logs (5.2) for the investigation.
4. **Move custodial users to new keys.** A party's key can't be changed through this middleware, and an EVM
   address registers only once (7.1). Each affected user needs a new party under a new master key, which today
   also means a new address or removing the old user row, and the API server has to run again, under controlled
   access, to sign the transfers that move their holdings. No tooling exists for this, so it is a migration
   specific to the incident (9).

### 8.2 Keeping `skip_canton_sig_verify` off

**What it does.** When it's on, the Canton-native registration path (`POST /register` with a
`canton_party_id`) skips the check that the caller controls the party, so anyone can register against any party
id (6.4). Keeping it off also means Canton-native registration can't succeed at all, because its signature check
can't pass for a genuine party (9).

**Where it can come from.** It defaults to `false`. The mainnet defaults file pins it to `false`, and the
Kubernetes config doesn't set it. The Docker defaults read it from `SKIP_CANTON_SIG_VERIFY`, which the local
bootstrap scripts and the e2e devstack set to `true`, so an environment copied from them carries it over.

**Check it on every deploy and config change.** Nothing else flags it: when it's on, the server logs nothing at
startup, and only a Debug line per Canton-native registration, which the shipped Info log level doesn't show.

```sh
kubectl -n $NS exec deploy/canton-middleware-api -- grep skip_canton_sig_verify /app/config.yaml
```

Expected: no match, or `false`. The Kubernetes config doesn't read `SKIP_CANTON_SIG_VERIFY`; a deployment built on
the Docker defaults does, so check that variable there too.

**If it was on in production.** Set it to `false` and restart the API server. Then treat every Canton-native
registration made while it was on as unverified. The registration service logs each one at Info level, but there
is no working check that a registrant controls the party (9).

### 8.3 Snap release and rollback

**Release.** canton-snap uses release-please. Merging its release PR tags `snap-vX.Y.Z`, and the publish job
builds that tag and publishes it through trusted publishing (6.2). After each release, check it:

- `npm audit signatures`, after installing the new version with `--ignore-scripts` in an empty directory,
  reports a verified registry signature and a verified attestation;
- a build of the tag reproduces `dist/bundle.js`: its sha256 matches the bundle in
  `npm pack @chainsafe/canton-snap@X.Y.Z` (Node 22.20.0 reproduced 1.0.1).

**Rollback.** MetaMask updates an installed Snap only to a newer version, so a bad version is replaced, not
reverted:

1. **Stop new installs.** Within 72 hours of publishing, `npm unpublish @chainsafe/canton-snap@X.Y.Z`. Later,
   npm allows that only for a package with no dependents, under 300 downloads a week and a single owner.
   Otherwise, `npm deprecate @chainsafe/canton-snap@X.Y.Z "<reason>; use <fixed version>"`, which only warns.
   An unpublished version number can't be reused.
2. **Publish the fix** as the next version, through the normal release.
3. **Raise the dApp's Snap version** to the fixed one. `^1.0.1` today (canton-snap#132). Every user who has the
   bad version is then asked to update the next time they open the dApp.
4. **Reinstalling is safe after a faulty version.** A user can remove the Snap and install it again. It holds no
   keys, so the same Snap ID re-derives the same party (3), and only the per-site fingerprint consents are lost.
5. **After the M6 listing,** also ask MetaMask to remove the bad version from its Snaps registry and add the
   fixed one.

**A malicious version is different.** If it could have read the key and sent it anywhere, for instance by
adding network access, reinstalling doesn't help: the same recovery phrase derives the same key. Every user who
ran that version follows 8.4.

### 8.4 External-party key compromise

**What it means.** For a Snap user, the MetaMask secret recovery phrase is exposed, or a malicious Snap version
may have leaked the Canton key (8.3). The phrase also controls the EVM address the API server authenticates
(4.3), so whoever holds it can both call the endpoints and sign.
For an institutional user, it means the provider's key or its approval path is compromised.

**What the operator can and can't do.** A party's key can't be rotated (7.1), and there is no freeze (5.1). What
the operator can do is remove the address from the allowlist:

```sh
curl -X DELETE -H "Authorization: Bearer $ADMIN_API_KEY" https://<api-host>/admin/whitelist/<address>
```

For an external user, that stops new transfers from the address to a raw party id, which is the way out to a
party the attacker holds elsewhere. It doesn't stop transfers to other registered users of this node, which
aren't checked against the allowlist, or the execute of a transfer already prepared, until that expires. It
works only where the admin API is enabled and `skip_whitelist_check` is off.

**What the user does.**

1. Create a new wallet with a new secret recovery phrase.
2. Have the operator allowlist the new address, then register it through the dApp. The Snap derives a new key
   from the new phrase, so registration creates a new party.
3. Transfer every holding from the old party to the new address, signing with the old key, as soon as possible.

## 9. Known limitations

**The Snap cannot bind what it displays to what it signs.** This is the most important limitation in this
document and it is disclosed in the Snap's own dialog. Until the prepared transaction is parsed and
verified inside the Snap, an approving user is trusting the dApp's rendering. Section 6.2 sets out the
attack. The fix is envelope verification in the Snap, which is not implemented.

**The non-custodial path is off unless a deployment enables it.** The server routes ship unconditionally,
but the dApp shows the Snap flow only where `VITE_ENABLE_NON_CUSTODIAL` is `true` (2.2), and the Snap installs
only in MetaMask Flask until the registry listing in M6.

**An operator can't freeze a party.** Removing an address from the allowlist stops its transfers to raw party
ids, but not its transfers to other registered users, and a party's key can't be rotated (8.4). The freeze rule
in 5.1 would close this.

**The institutional path has no implementation.** No signer package, no KMS dependency, no key-reference
column. Section 7 describes criteria and a process, not a system.

**Read-endpoint authorization fails open when it is not configured.** The three shipped api-server
configurations all supply an `auth` block, so read endpoints on a deployment built from them are behind
JWT sessions. An operator who omits the block does not get a startup failure. They get a warning in the
log and a passthrough middleware, after which the handlers resolve the caller from an unverified address
query parameter and any caller can read any registered address's transfer history. Security that depends
on remembering a configuration block is weaker than security that refuses to start without it. The `/eth`
JSON-RPC facade is separately unauthenticated by design and documented as such in
`docs/SECURITY_AND_PRIVACY_MODEL.md`.

**Canton-native registration cannot verify a real party.** `auth.VerifyCantonSignature` computes the
expected fingerprint as the hex SHA-256 of the compressed public key and compares it against the party id
suffix, which is a multihash over a purpose-prefixed SPKI encoding. The two are different values of
different lengths, and the function's multihash-stripping branch does not fire because it requires a
suffix longer than 68 characters while a real one is exactly 68. The comparison therefore cannot succeed
for any genuine Canton party, which makes `skip_canton_sig_verify` effectively mandatory on that path. With
it set there is no proof of party control on that endpoint at all. This is a defect, not a design choice,
and it is tracked separately from this document.

**Key material cannot be rotated or erased through any API.** There is no update path on the user store and
no key-rotation method on the identity client, so the custody decision made at registration is final for
the life of the party. Section 7 covers the consequence for migration between modes.

**There is no envelope authenticity on custodial key blobs.** AES-256-GCM is used without associated data,
so a ciphertext is not bound to the row that holds it. The practical exposure is described in section 6.1
and the mitigation is to include the party id as associated data, which is a schema-compatible change.
