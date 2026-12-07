# Canton Middleware Architecture

This document describes how MetaMask, the API Server, the Relayer, and the Canton Ledger work together to enable ERC-20 compatible token operations on Canton Network.

---

## System Overview

```
┌─────────────────────────────────────────────────────────────────────────────┐
│                              USER LAYER                                      │
│                                                                              │
│    ┌──────────────────┐                      ┌──────────────────┐           │
│    │  🦊 MetaMask     │                      │  Native Canton   │           │
│    │  (EVM Wallet)    │                      │  User / CLI      │           │
│    └────────┬─────────┘                      └────────┬─────────┘           │
│             │ eth_sendRawTransaction                  │ eth_sendRawTransaction│
│             │ eth_call, eth_getBalance                │ (via /eth endpoint) │
└─────────────┼─────────────────────────────────────────┼─────────────────────┘
              │                                         │
              ▼                                         │
┌─────────────────────────────────────────────────────────────────────────────┐
│                           MIDDLEWARE LAYER                                   │
│                                                                              │
│  ┌─────────────────────────────┐      ┌─────────────────────────┐           │
│  │      API SERVER             │      │        RELAYER          │           │
│  │      (Port 8081)            │      │    (Background Service) │           │
│  │                             │      │                         │           │
│  │  • /eth - JSON-RPC facade   │      │  • Ethereum → Canton    │           │
│  │  • /register - User signup  │      │  • Canton → Ethereum    │           │
│  │  • /health - Status check   │      │  • Event processing     │           │
│  │                             │      │                         │           │
│  │  Custodial key management:  │      │  Bridges PROMPT token   │           │
│  │  Holds Canton keys for all  │      │  between chains         │           │
│  │  registered users           │      │                         │           │
│  └──────────────┬──────────────┘      └──────────────┬──────────┘           │
│                 │                                    │                       │
│  ┌──────────────┴──────────────┐                     │                       │
│  │          Indexer            │                     │                       │
│  │        (Port 8082)          │                     │                       │
│  │                             │                     │                       │
│  │  Streams the Ledger API     │                     │                       │
│  │  Materialises balances and  │                     │                       │
│  │  total supply               │                     │                       │
│  │  Internal API, not public   │                     │                       │
│  └──────────────┬──────────────┘                     │                       │
│                 │                                    │                       │
│                 └─────────────┬───────────────────────┘                      │
│                               │                                              │
│                    ┌──────────▼──────────┐                                   │
│                    │     PostgreSQL      │                                   │
│                    │     (Port 5432)     │                                   │
│                    │                     │                                   │
│                    │  • User registry    │                                   │
│                    │  • Indexed balances │                                   │
│                    │  • Transfer state   │                                   │
│                    │  • Chain offsets    │                                   │
│                    └──────────┬──────────┘                                   │
└───────────────────────────────┼──────────────────────────────────────────────┘
                                │
              gRPC + OAuth2     │
                                ▼
┌─────────────────────────────────────────────────────────────────────────────┐
│                         CANTON LEDGER                                        │
│                        (Source of Truth)                                     │
│                                                                              │
│  ┌───────────────────────────────────────────────────────────────────────┐  │
│  │                      DAML Smart Contracts (CIP-56)                     │  │
│  │                                                                        │  │
│  │  ┌──────────────────┐  ┌──────────────────┐  ┌──────────────────┐     │  │
│  │  │ FingerprintMapping│  │   CIP56Holding   │  │    TokenMeta     │     │  │
│  │  │                  │  │                  │  │                  │     │  │
│  │  │ Links EVM addr   │  │ Actual token     │  │ DEMO: Native     │     │  │
│  │  │ to Canton Party  │  │ balances per     │  │ PROMPT: Bridged  │     │  │
│  │  │                  │  │ user per token   │  │                  │     │  │
│  │  └──────────────────┘  └──────────────────┘  └──────────────────┘     │  │
│  └───────────────────────────────────────────────────────────────────────┘  │
│                                                                              │
│  Ports: 5011 (gRPC), 5013 (HTTP)                                            │
└─────────────────────────────────────────────────────────────────────────────┘
                                ▲
                                │ Bridge Events (PROMPT only)
                                │
┌─────────────────────────────────────────────────────────────────────────────┐
│                    ETHEREUM (Anvil Local / Sepolia Testnet)                  │
│                                                                              │
│  ┌──────────────────────────┐    ┌──────────────────────────┐               │
│  │    Bridge Contract       │◄───│    PROMPT Token          │               │
│  │                          │    │    (ERC-20)              │               │
│  │  • depositToCanton()     │    │                          │               │
│  │  • withdrawFromCanton()  │    │  Local: 0x5FbDB231...    │               │
│  │                          │    │                          │               │
│  │  Local: 0xe7f1725E...    │    │                          │               │
│  └──────────────────────────┘    └──────────────────────────┘               │
│                                                                              │
│  Port: 8545 (Anvil)                                                         │
└─────────────────────────────────────────────────────────────────────────────┘
```

---

## Components

### API Server

The API Server provides an **Ethereum JSON-RPC compatible interface** that allows MetaMask and other EVM wallets to interact with Canton tokens.

| Endpoint | Purpose |
|----------|---------|
| `/eth` | JSON-RPC facade (eth_call, eth_sendRawTransaction, etc.) |
| `/register` | User registration with EIP-191 signature |
| `/health` | Health check endpoint |

**Key responsibilities:**
- Translate ERC-20 calls to CIP-56 DAML operations
- Manage custodial Canton keys for all registered users
- Cache balances in PostgreSQL for fast queries
- Expose an operator-run tool to reconcile the database cache against the Canton ledger

### Relayer

The Relayer bridges PROMPT tokens between Ethereum and Canton.

**Bidirectional processing:**
- **Ethereum → Canton**: Watches for `depositToCanton()` events, mints CIP-56 tokens
- **Canton → Ethereum**: Watches for withdrawal requests, releases ERC-20 tokens

**Design principles:**
- At-least-once delivery with idempotency
- Crash recovery via persisted offsets
- Database-backed deduplication

### Indexer

A standalone Go service (`cmd/indexer`) that subscribes to the Canton Ledger API and materialises CIP-56
contract state into PostgreSQL.

- Streams Holding creations and archivals, TransferFactory choices and bridge events from the Ledger API
- Aggregates UTXO-style holdings deterministically into per-party balances, and into total supply for the
  tokens this deployment issues
- Serves balance, supply and event queries over an internal HTTP API consumed by the API server. These
  routes are unauthenticated and intended for trusted callers on a restricted network only; a public,
  JWT-protected read API is future work. The indexer is not exposed publicly
- Deployed per node, scoped to the visibility of the participant it connects to, so each operator indexes
  only what their participant can see
- Published as a multi-architecture image at `ghcr.io/chainsafe/canton-indexer`

The public read surface is the API server's Ethereum JSON-RPC facade at `/eth`, not the indexer itself.
When configured with `token_provider.mode: indexer`, the API server serves ERC-20 reads such as
`balanceOf` and `totalSupply` from the indexer rather than querying the ledger directly, so external
callers get indexer-backed answers through the standard `eth_call` surface.

Total supply is the exception for a token issued on another participant, such as USDCx. A participant
sees only the holdings of its own parties, so neither the indexer nor the ledger can give this
deployment that token's supply, and summing the holdings it does see would publish its users' aggregate
position as if it were the supply. For an instrument admin listed under `canton.token.external_tokens`,
`totalSupply` is instead the figure the admin publishes through the token-standard metadata API of its
registry (`GET {registry_url}/api/token-standard/v0/registrars/{admin}/registry/metadata/v1/instruments/{id}`),
cached for an hour. Once a figure has been read it is served even if the registry can't be reached;
until then `totalSupply` is an error rather than zero.

### PostgreSQL Database

Serves as a **distributed indexer** and cache:
- User registry (EVM address ↔ Canton Party mapping)
- Balance cache for fast MetaMask queries
- Transfer state tracking for idempotency
- Chain offsets for crash recovery

### Canton Ledger

The **source of truth** for all token balances.

**DAML Contracts:**
- `FingerprintMapping` - Links EVM addresses to Canton parties
- `CIP56Holding` - Actual token balances (one contract per user per token)
- `TokenMeta` - Token configuration (DEMO native, PROMPT bridged)

---

## Token Types

| Token | Type | Virtual Address | Description |
|-------|------|-----------------|-------------|
| **DEMO** | Native Canton | `0xDE30000000000000000000000000000000000001` | Created directly on Canton |
| **PROMPT** | Bridged ERC-20 | `0x5FbDB2315678afecb367f032d93F642f64180aa3` | Bridged from Ethereum |

---

## Data Flows

### Flow 1: MetaMask Transfer (DEMO or PROMPT)

User sends tokens to another user via MetaMask.

```
┌──────────┐     ┌───────────┐     ┌──────────┐     ┌────────┐
│ MetaMask │     │API Server │     │PostgreSQL│     │ Canton │
└────┬─────┘     └─────┬─────┘     └────┬─────┘     └───┬────┘
     │                 │                │               │
     │ eth_sendRawTx   │                │               │
     │ (ERC-20 transfer)               │               │
     │────────────────>│                │               │
     │                 │                │               │
     │                 │ Decode tx, verify whitelist    │
     │                 │ Get sender/recipient parties   │
     │                 │────────────────>│               │
     │                 │                │               │
     │                 │ TransferAsUserByFingerprint    │
     │                 │───────────────────────────────>│
     │                 │                │               │
     │                 │                │  CIP56 Transfer
     │                 │                │  (exercises choice)
     │                 │                │               │
     │                 │<──────────────────────────────│
     │                 │                │               │
     │                 │ Update balance cache           │
     │                 │────────────────>│               │
     │                 │                │               │
     │  tx receipt     │                │               │
     │<────────────────│                │               │
     │                 │                │               │
```

### Flow 2: Bridge Deposit (Ethereum → Canton)

User deposits PROMPT tokens from Ethereum to Canton. Canton's `Decimal` holds 10 decimal places, so the
relayer mints the deposited amount truncated to 10 decimals. A remainder below 1e-10 PROMPT is not minted
and stays in the bridge contract.

```
┌──────────┐     ┌──────────┐     ┌─────────┐     ┌──────────┐     ┌────────┐
│   User   │     │ Ethereum │     │ Relayer │     │PostgreSQL│     │ Canton │
└────┬─────┘     └────┬─────┘     └────┬────┘     └────┬─────┘     └───┬────┘
     │                │                │               │               │
     │ depositToCanton()               │               │               │
     │───────────────>│                │               │               │
     │                │                │               │               │
     │                │ Emit Deposit event             │               │
     │                │───────────────>│               │               │
     │                │                │               │               │
     │                │                │ Check if processed            │
     │                │                │───────────────>│               │
     │                │                │               │               │
     │                │                │ Create pending transfer       │
     │                │                │───────────────>│               │
     │                │                │               │               │
     │                │                │ BridgeMint (CIP56)            │
     │                │                │──────────────────────────────>│
     │                │                │               │               │
     │                │                │               │  Create Holding
     │                │                │               │               │
     │                │                │<─────────────────────────────│
     │                │                │               │               │
     │                │                │ Update status = completed     │
     │                │                │───────────────>│               │
     │                │                │               │               │
```

### Flow 2b: Bridge Withdrawal (Canton → Ethereum)

PROMPT held on Canton is burned and released from the bridge contract on Ethereum. **Withdrawals are
started by the bridge operator, not by the user.** `InitiateWithdrawal` and `ProcessWithdrawal` are
`controller issuer`, and the issuer is the sole signatory on `CIP56Holding`, so only the operator can burn.
No API endpoint starts a withdrawal; operators use `scripts/bridge/initiate-withdrawal.go`.

1. The operator exercises `InitiateWithdrawal` on `WayfinderBridgeConfig` with the user's holding, the
   amount and the EVM destination. This creates a `WithdrawalRequest`.
2. The operator exercises `ProcessWithdrawal` on it. In one transaction this burns the amount through
   `TokenConfig.IssuerBurn` (a `TokenTransferEvent` of type burn) and creates a `WithdrawalEvent` with
   status `Pending`.
3. The relayer's Canton source streams the `WithdrawalEvent` and records a transfer.
4. The relayer calls `withdrawFromCanton(token, recipient, amount, nonce, cantonTxHash)` on the bridge
   contract, which releases the locked PROMPT to the EVM destination.
5. The relayer exercises `CompleteWithdrawal` on the `WithdrawalEvent` with the release transaction hash,
   setting its status to `Completed`.

The deposit direction is the reverse: the user calls `depositToCanton`, the relayer sees the
`DepositToCanton` event, and `ProcessDepositAndMint` mints the holding (Flow 2).

### Flow 3: Ledger to Indexer to API

How token state reaches a reader. This is the path behind every `balanceOf` answer, and every
`totalSupply` answer for a token this deployment issues; the supply of a token issued elsewhere comes
from its issuer's registry (see Indexer above).

```
┌────────┐        ┌─────────┐        ┌──────────┐        ┌───────────┐      ┌────────┐
│ Canton │        │ Indexer │        │PostgreSQL│        │API Server │      │ Caller │
└───┬────┘        └────┬────┘        └────┬─────┘        └─────┬─────┘      └───┬────┘
    │  Ledger API      │                  │                    │                │
    │  stream (gRPC)   │                  │                    │                │
    │─────────────────>│                  │                    │                │
    │  Holding created │                  │                    │                │
    │  / archived      │                  │                    │                │
    │                  │ apply delta,     │                    │                │
    │                  │ advance offset   │                    │                │
    │                  │ (one tx)         │                    │                │
    │                  │─────────────────>│                    │                │
    │                  │                  │                    │                │
    │                  │                  │                    │   eth_call     │
    │                  │                  │                    │<───────────────│
    │                  │   GET balance    │                    │                │
    │                  │<────────────────────────────────────  │                │
    │                  │   balance        │                    │                │
    │                  │────────────────────────────────────>  │                │
    │                  │                  │                    │  ABI-encoded   │
    │                  │                  │                    │───────────────>│
```

Notes:

- The indexer is event-driven. Each holding creation or archival is applied as it arrives, and the event
  insert, balance delta and offset advance commit in one transaction, so a crash resumes from the last
  persisted offset without double-counting.
- Scoping is enforced by the participant node. The indexer sees only contracts its parties are stakeholders
  on, which is why each operator runs their own.
- The caller's entry point is the API server's `/eth` facade. The indexer's own HTTP API is internal.

### Flow 4: Balance Reconciliation (operator-run)

An operator rebuilds the API server's database cache from the Canton ledger. This is a maintenance tool,
not a background loop; see Reconciliation under Relayer Design Principles.

```
┌───────────┐     ┌──────────┐     ┌────────┐
│API Server │     │PostgreSQL│     │ Canton │
└─────┬─────┘     └────┬─────┘     └───┬────┘
      │                │               │
      │ GetAllCIP56Holdings            │
      │───────────────────────────────>│
      │                │               │
      │<──────────────────────────────│
      │  [list of all holdings]        │
      │                │               │
      │ Group by party, sum by token   │
      │                │               │
      │ For each registered user:      │
      │ UpdateBalanceByCantonPartyID   │
      │───────────────>│               │
      │                │               │
      │ Repeat...      │               │
      │───────────────>│               │
      │                │               │
```

---

## Relayer Processor Pattern

The Relayer uses a generic **Processor** pattern for bidirectional event handling:

```mermaid
sequenceDiagram
    participant Engine
    participant Processor
    participant Source
    participant Store as Database
    participant Destination

    Engine->>Processor: Start(offset)
    Processor->>Source: StreamEvents(offset)
    
    loop For each event
        Source-->>Processor: Event
        Processor->>Store: Check if processed
        alt Not yet processed
            Processor->>Store: CreateTransfer(Pending)
            Processor->>Destination: SubmitTransfer(event)
            Destination-->>Processor: txHash
            Processor->>Store: UpdateStatus(Completed)
        end
    end
```

**Two processor instances:**
1. **Canton → Ethereum**: `CantonSource` + `EthereumDestination`
2. **Ethereum → Canton**: `EthereumSource` + `CantonDestination`

---

## External Party Model

All users are allocated as **external parties** on Canton. This is a key architectural decision that removes the ~200 internal party limit and enables interoperability with wallets like Canton Loop.

| Party Type | Key Management | Submission Method | Limit |
|------------|---------------|-------------------|-------|
| **Internal** | Participant node holds keys | `CommandService.SubmitAndWait` | ~200 per participant |
| **External** (used) | API server holds keys custodially | Interactive Submission API | No practical limit |

### Interactive Submission API

All token transfers use the Interactive Submission flow:

```
1. PrepareSubmission  →  Canton returns transaction hash to sign
2. Sign hash          →  API server signs with user's custodial secp256k1 key
3. ExecuteSubmission  →  Canton executes the signed transaction
```

The API server stores each user's Canton signing key encrypted at rest (AES-256-GCM with `CANTON_MASTER_KEY`). When a user sends a transfer via `/eth`, the server decrypts their key, signs the prepared transaction, and submits it.

---

## Canton Integration

### gRPC Ledger API

The middleware connects to Canton via the **Daml Ledger gRPC API v2**:

```
Canton Participant Node
    │
    ├── Ledger API (gRPC, port 5011)
    │   ├── InteractiveSubmissionService - Prepare/execute (external parties)
    │   ├── CommandService - Submit transactions (relayer/operator)
    │   ├── UpdateService - Stream events
    │   └── StateService - Query active contracts
    │
    └── HTTP API (port 5013) - Health/version checks
```

**Why gRPC (not JSON API):**
- First-class, production-grade API
- Streaming with offsets for reliability
- Built-in deduplication via command IDs
- Generated Go stubs from protobuf definitions

> **Note:** gRPC connections through ALBs/proxies require ALPN to be disabled (grpc-go >= 1.67 enforces ALPN by default). The SDK uses `expcreds.NewTLSWithALPNDisabled` to handle this.

### Authentication

Canton uses **JWT-based authorization** via OAuth2:

```go
// JWT claims structure
{
  "actAs": ["BridgeOperatorParty"],  // Can submit commands
  "readAs": ["BridgeOperatorParty"], // Can read events
  "exp": 1234567890
}
```

The middleware authenticates via OAuth2 to obtain JWT tokens. User transfers are submitted by the operator party using Interactive Submission with the user's external party key.

---

## Relayer Design Principles

### Core Philosophy

1. **Bidirectional & Independent** - Two separate one-way flows that don't depend on each other
2. **At-Least-Once Delivery** - Every event is guaranteed to be processed at least once
3. **Idempotency** - Database-backed deduplication prevents duplicate processing
4. **Crash Recovery** - Persisted offsets allow resuming from exact position after restart

### State Management

**Offsets (Checkpoints):**
- Canton: ledger offset. Ethereum: block number. Stored in the `chain_state` table.
- The persisted offset is a position everything up to which has been handled; streams resume
  strictly after it.
  - After a transfer event, the relayer persists the position just before that event's Canton
    transaction or Ethereum block, because the same transaction or block can hold further events.
  - An Ethereum scan checkpoint persists the last block of a fully scanned range.
  - A restart therefore replays the boundary transaction or block; replayed events are dropped by
    the `transfers` table.
- If an event can't be recorded in `transfers`, the processor stops without advancing the offset
  and restarts from the last persisted offset, so the event is replayed rather than skipped.

**Idempotency:**
- Every event has a unique ID
- Canton→Eth: the Canton event ID, `<offset>-<nodeId>`
- Eth→Canton: `<txHash>-<logIndex>` of the deposit log
- Checked against `transfers` table before processing

### Replay protection on the bridge contract

The relayer's `transfers` table stops the relayer from acting twice. It does not stop anything else from
calling the bridge, so the contract carries its own guard, and for Canton to Ethereum withdrawals that
guard is keyed on a Canton identifier rather than on a nonce. Despite the parameter's name, the
`cantonTxHash` the relayer passes is not a transaction hash: it is the `WithdrawalEvent` contract ID,
hex-decoded and truncated to its first 32 bytes, which is unique per withdrawal.

`withdrawFromCanton` in `CantonBridge.sol` rejects a `cantonTxHash` it has already seen and records the
hash before transferring any tokens. A replayed withdrawal reverts with `Already processed`. The call is
additionally restricted to the relayer address. Before submitting, the relayer calls
`IsWithdrawalProcessed` as a pre-flight check, which saves gas on a withdrawal the contract would reject
but is not itself the protection.

**The `nonce` parameter on that function is informational.** The contract emits it in the
`WithdrawFromCanton` event and never reads it: no ordering, no uniqueness, no bound. The relayer forwards
zero, because the Daml bridge contracts carry no nonce field and there is nothing upstream to forward.
That is a property of the design rather than an unfinished piece of it. Replay safety in this direction
does not depend on the value, and raising it to a real counter would add a second, weaker mechanism for a
property the hash already enforces.

The other direction is different and the symmetry is easy to assume. `depositToCanton` increments a
contract-side `depositNonce` and emits it, so an Ethereum to Canton deposit does carry a genuine monotonic
counter. The relayer records it on the event for audit and ordering. It is not used as the deduplication
key there either; that remains the deposit's transaction hash and log index.

### Reconciliation

Two distinct mechanisms share this name.

**Relayer reconciliation (automatic, every 60 seconds).** The relayer engine runs a reconciliation loop
(`pkg/relayer/engine/engine.go`) that updates chain head positions, queries pending transfers in both
directions from the bridge store, and retries ones that have become stuck. Duration and per-run outcome are
exported as Prometheus metrics (`reconciliation_duration_seconds`, `reconciliation_runs_total`).

A transfer that fails `bridge.max_retries` retries is marked `failed` and is not retried again. Alert on
`relayer_engine_transfer_retries_total{outcome="max_exceeded"}`. Once the cause is fixed, an operator
requeues the transfer and reconciliation retries it after `bridge.retry_delay`:

```sql
UPDATE transfers
SET status = 'pending', retry_count = 0, error_message = NULL, updated_at = now()
WHERE id = '<transfer id>' AND status = 'failed';
```

The relayer checks the destination chain before it mints or releases, so a requeued transfer that was
already applied is marked `completed` rather than applied twice.

**Balance correctness is maintained by the indexer, not by reconciliation.** The indexer subscribes to the
Canton Ledger API and watches holding creations and archivals as they happen, applying each to its
materialised balances. There is no periodic balance reconciliation loop, and none is needed: the indexer
is event-driven and Canton remains the source of truth for any read that matters.

A one-off rebuild of cached balances from the ledger is available as an operator tool (`pkg/reconciler`,
invoked by `scripts/utils/reconcile.go`), used for recovery rather than routine operation.

**Reconciliation against full ledger state is only possible for tokens this deployment issues.** Under
Canton's privacy model a participant sees only the contracts its parties are stakeholders on. For a token
issued elsewhere, such as USDCx, the deployment can see the holdings its own users hold but has no view of
the instrument's total issuance or of holders on other participants. Comparing indexed state against
complete ledger state is therefore meaningful for tokens issued here, such as DEMO, and not available for
externally issued instruments. This is a property of the privacy model, not a gap in the indexer.

---

## Key Design Decisions

### 1. External Parties with Custodial Key Management (secp256k1)

All users are **external parties** on Canton, with the API Server custodially holding their **secp256k1** signing keys:
- Same elliptic curve as Ethereum (enables future MetaMask Snap trustless signing)
- Keys encrypted at rest with `CANTON_MASTER_KEY` (AES-256-GCM)
- Stored in PostgreSQL `users` table
- Transactions use the **Interactive Submission API** (PrepareSubmission/ExecuteSubmission)

This enables MetaMask users to interact without Canton tooling and removes the ~200 internal party limit. Trade-off: Users trust the API Server with their Canton keys (mitigated by future MetaMask Snap integration).

### 2. PostgreSQL as Cache, Canton as Source of Truth

- Fast balance queries from PostgreSQL
- Relayer reconciliation retries stuck transfers every 60 seconds
- Canton ledger is always authoritative

### 3. Fingerprint-Based Identity

Users are identified by `keccak256(evmAddress)`:
- Links EVM identity to Canton party
- Enables cross-chain user lookup
- Stored in `FingerprintMapping` DAML contract

### 4. Virtual Token Addresses

Native Canton tokens use synthetic addresses:
- DEMO: `0xDE30000000000000000000000000000000000001`
- Allows MetaMask to "import" Canton-native tokens

---

## Ports Summary

| Service | Port | Protocol |
|---------|------|----------|
| API Server | 8081 | HTTP (JSON-RPC) |
| Anvil (Ethereum) | 8545 | HTTP (JSON-RPC) |
| Canton gRPC | 5011 | gRPC |
| Canton HTTP | 5013 | HTTP |
| PostgreSQL | 5432 | PostgreSQL |
| Relayer Metrics | 9090 | HTTP |
| Indexer | 8082 | HTTP (internal admin/query API, not public) |
| Indexer Metrics | 9092 | HTTP |
