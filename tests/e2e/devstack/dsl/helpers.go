//go:build e2e

package dsl

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/chainsafe/canton-middleware/pkg/indexer"
	"github.com/chainsafe/canton-middleware/pkg/relayer"
	"github.com/chainsafe/canton-middleware/pkg/transfer"
	"github.com/chainsafe/canton-middleware/tests/e2e/devstack/stack"
)

const (
	pollInterval           = 500 * time.Millisecond
	relayerReadyTimeout    = 60 * time.Second
	cantonBalanceTimeout   = 60 * time.Second
	relayerTransferTimeout = 120 * time.Second
	indexerEventTimeout    = 60 * time.Second
	ethBalanceTimeout      = 120 * time.Second
	withdrawalDoneTimeout  = 60 * time.Second
	eventPageSize          = 50
	// apiTxReceiptTimeout bounds the wait for an async sendRawTransaction
	// to reach a terminal state. Canton commits typically land in 5-15s; the
	// submitter ticks every 500ms; the miner ticks every 2s. 90s gives ample
	// headroom while still catching genuinely stuck submissions.
	apiTxReceiptTimeout = 90 * time.Second
)

// WaitForRelayerReady polls until the relayer reports ready or the 60s timeout
// is reached.
func (d *DSL) WaitForRelayerReady(ctx context.Context, t *testing.T) {
	t.Helper()
	if d.relayer == nil {
		t.Fatal("WaitForRelayerReady not available: Relayer shim not initialized (use NewFullStack)")
		return
	}
	deadline := time.Now().Add(relayerReadyTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		if d.relayer.IsReady(ctx) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("context canceled waiting for relayer ready")
		case <-ticker.C:
		}
	}
	t.Fatal("timeout waiting for relayer to be ready")
}

// WaitForIncomingTransferOffer polls the api-server's GET /api/v2/transfer/incoming
// until at least one pending TransferOffer appears for account, then returns the
// first contract ID. Fails the test after 60 seconds.
func (d *DSL) WaitForIncomingTransferOffer(ctx context.Context, t *testing.T, account stack.Account) string {
	t.Helper()
	deadline := time.Now().Add(cantonBalanceTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		resp, err := d.apiServer.ListIncomingTransfers(ctx, &account)
		if err == nil && len(resp.Items) > 0 {
			return resp.Items[0].ContractID
		}
		select {
		case <-ctx.Done():
			t.Fatal("context canceled waiting for incoming TransferOffer")
		case <-ticker.C:
		}
	}
	t.Fatalf("timeout waiting for incoming TransferOffer for %s", account.Address.Hex())
	return ""
}

// WaitForOutgoingTransferGone polls the outgoing list (filtered by status) until no
// item with contractID remains, then returns. Used to confirm an offer left a state
// (e.g. an expired offer that was claimed back / archived). Fails after the timeout.
func (d *DSL) WaitForOutgoingTransferGone(
	ctx context.Context, t *testing.T, account stack.Account, status, contractID string,
) {
	t.Helper()
	deadline := time.Now().Add(cantonBalanceTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		resp, err := d.apiServer.ListOutgoingTransfers(ctx, &account, status)
		if err == nil {
			present := false
			for i := range resp.Items {
				if resp.Items[i].ContractID == contractID {
					present = true
					break
				}
			}
			if !present {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("context canceled waiting for outgoing transfer to clear")
		case <-ticker.C:
		}
	}
	t.Fatalf("timeout waiting for outgoing transfer %s to leave status=%q for %s",
		contractID, status, account.Address.Hex())
}

// WaitForOutgoingTransfer polls the api-server's GET /api/v2/transfer/outgoing
// (filtered by status) until an item satisfying match appears for account, then
// returns it. Fails the test after the standard 60s timeout. Use status "" for
// all statuses, or "pending"/"expired"/"completed" to wait for a lifecycle state.
func (d *DSL) WaitForOutgoingTransfer(
	ctx context.Context, t *testing.T, account stack.Account, status string,
	match func(transfer.OutgoingTransfer) bool,
) transfer.OutgoingTransfer {
	t.Helper()
	deadline := time.Now().Add(cantonBalanceTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		resp, err := d.apiServer.ListOutgoingTransfers(ctx, &account, status)
		if err == nil {
			for i := range resp.Items {
				if match(resp.Items[i]) {
					return resp.Items[i]
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("context canceled waiting for outgoing transfer")
		case <-ticker.C:
		}
	}
	t.Fatalf("timeout waiting for outgoing transfer (status=%q) for %s", status, account.Address.Hex())
	return transfer.OutgoingTransfer{}
}

// WaitForCompletedTransfer polls the api-server's GET /api/v2/transfer/completed
// until an item satisfying match appears for account, then returns it. Fails the
// test after the standard 60s timeout.
func (d *DSL) WaitForCompletedTransfer(
	ctx context.Context, t *testing.T, account stack.Account,
	match func(transfer.CompletedTransfer) bool,
) transfer.CompletedTransfer {
	t.Helper()
	deadline := time.Now().Add(cantonBalanceTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		resp, err := d.apiServer.ListCompletedTransfers(ctx, &account)
		if err == nil {
			for i := range resp.Items {
				if match(resp.Items[i]) {
					return resp.Items[i]
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("context canceled waiting for completed transfer")
		case <-ticker.C:
		}
	}
	t.Fatalf("timeout waiting for completed transfer for %s", account.Address.Hex())
	return transfer.CompletedTransfer{}
}

// WaitForCantonBalance polls the indexer until partyID holds at least
// minAmount for the token identified by (admin, id), or the 60s timeout
// is reached.
func (d *DSL) WaitForCantonBalance(ctx context.Context, t *testing.T, partyID, admin, id, minAmount string) {
	t.Helper()
	if d.indexer == nil {
		t.Fatal("WaitForCantonBalance not available: Indexer shim not initialized (use NewFullStack or NewIndexerStack)")
		return
	}
	deadline := time.Now().Add(cantonBalanceTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastBalance string
	for time.Now().Before(deadline) {
		bal, err := d.indexer.GetBalance(ctx, partyID, admin, id)
		if err == nil && bal != nil {
			lastBalance = bal.Amount
			if amountGTE(bal.Amount, minAmount) {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("context canceled waiting for Canton balance")
		case <-ticker.C:
		}
	}
	t.Fatalf("timeout waiting for Canton balance: party=%s admin=%s id=%s min=%s last=%s",
		partyID, admin, id, minAmount, lastBalance)
}

// WaitForRelayerTransfer polls until the relayer has a completed transfer
// matching sourceTxHash, or the 120s timeout is reached.
func (d *DSL) WaitForRelayerTransfer(ctx context.Context, t *testing.T, sourceTxHash string) {
	t.Helper()
	if d.relayer == nil {
		t.Fatal("WaitForRelayerTransfer not available: Relayer shim not initialized (use NewFullStack)")
		return
	}
	deadline := time.Now().Add(relayerTransferTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastStatus relayer.TransferStatus
	for time.Now().Before(deadline) {
		transfers, err := d.relayer.ListTransfers(ctx)
		if err == nil {
			for _, tr := range transfers {
				if strings.EqualFold(tr.SourceTxHash, sourceTxHash) {
					lastStatus = tr.Status
					if tr.Status == relayer.TransferStatusCompleted {
						return
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("context canceled waiting for relayer transfer")
		case <-ticker.C:
		}
	}
	t.Fatalf("timeout waiting for relayer transfer: sourceTxHash=%s lastStatus=%s", sourceTxHash, lastStatus)
}

// WaitForWithdrawalCompleted polls until the WithdrawalEvent is no longer
// Pending on Canton, i.e. the relayer has completed it after the release, or
// the 60s timeout is reached.
func (d *DSL) WaitForWithdrawalCompleted(ctx context.Context, t *testing.T, withdrawalEventCID string) {
	t.Helper()
	if d.canton == nil {
		t.Fatal("WaitForWithdrawalCompleted not available: Canton shim not initialized (use NewFullStack)")
		return
	}
	deadline := time.Now().Add(withdrawalDoneTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastErr error
	for time.Now().Before(deadline) {
		pending, err := d.canton.IsWithdrawalPending(ctx, withdrawalEventCID)
		if err == nil && !pending {
			return
		}
		lastErr = err
		select {
		case <-ctx.Done():
			t.Fatal("context canceled waiting for withdrawal completion")
		case <-ticker.C:
		}
	}
	t.Fatalf("timeout waiting for withdrawal to complete on Canton: contract=%s lastErr=%v", withdrawalEventCID, lastErr)
}

// WaitForIndexerEvent polls until the indexer has an event with the given
// contractID, or the 60s timeout is reached.
func (d *DSL) WaitForIndexerEvent(ctx context.Context, t *testing.T, contractID string) *indexer.ParsedEvent {
	t.Helper()
	if d.indexer == nil {
		t.Fatal("WaitForIndexerEvent not available: Indexer shim not initialized (use NewFullStack or NewIndexerStack)")
		return nil // unreachable; t.Fatal calls runtime.Goexit
	}
	deadline := time.Now().Add(indexerEventTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastErr error
	for time.Now().Before(deadline) {
		ev, err := d.indexer.GetEvent(ctx, contractID)
		if err == nil && ev != nil {
			return ev
		}
		lastErr = err
		select {
		case <-ctx.Done():
			t.Fatalf("context canceled waiting for indexer event: contractID=%s", contractID)
		case <-ticker.C:
		}
	}
	t.Fatalf("timeout waiting for indexer event: contractID=%s lastErr=%v", contractID, lastErr)
	return nil // unreachable; t.Fatalf calls runtime.Goexit
}

// WaitForPartyEvent polls until the indexer has at least one event of
// eventType for partyID, then returns it. Use WaitForPartyEventMatching when
// a specific event must be selected (e.g. by ExternalTxID or Fingerprint).
func (d *DSL) WaitForPartyEvent(ctx context.Context, t *testing.T, partyID string, eventType indexer.EventType) *indexer.ParsedEvent {
	t.Helper()
	return d.WaitForPartyEventMatching(ctx, t, partyID, eventType, func(_ *indexer.ParsedEvent) bool { return true })
}

// WaitForPartyEventMatching polls until an event of eventType for partyID
// satisfies the match predicate, then returns it. Every poll fetches all pages
// so that the target event is found regardless of its position in the result
// set. Use a predicate that checks ev.LedgerOffset > sinceOffset (obtained
// from MaxPartyEventOffset) to avoid matching stale events from earlier test
// runs.
func (d *DSL) WaitForPartyEventMatching(
	ctx context.Context,
	t *testing.T,
	partyID string,
	eventType indexer.EventType,
	match func(*indexer.ParsedEvent) bool,
) *indexer.ParsedEvent {
	t.Helper()
	if d.indexer == nil {
		t.Fatal("WaitForPartyEventMatching not available: Indexer shim not initialized (use NewFullStack or NewIndexerStack)")
		return nil // unreachable; t.Fatal calls runtime.Goexit
	}
	deadline := time.Now().Add(indexerEventTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		items, err := d.allPartyEventItems(ctx, partyID, eventType)
		if err == nil {
			for _, ev := range items {
				if match(ev) {
					return ev
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context canceled waiting for %s event for party %s", eventType, partyID)
		case <-ticker.C:
		}
	}
	t.Fatalf("timeout waiting for %s event for party %s", eventType, partyID)
	return nil // unreachable; t.Fatalf calls runtime.Goexit
}

// MaxPartyEventOffset returns the highest ledger_offset currently indexed for
// events of eventType belonging to partyID, or 0 if no such events exist.
// Call this immediately before triggering an on-ledger operation and pass the
// result to WaitForPartyEventMatching as an ev.LedgerOffset > sinceOffset
// predicate to ensure only events produced by that operation are matched.
func (d *DSL) MaxPartyEventOffset(ctx context.Context, t *testing.T, partyID string, eventType indexer.EventType) int64 {
	t.Helper()
	if d.indexer == nil {
		t.Fatal("MaxPartyEventOffset not available: Indexer shim not initialized (use NewFullStack or NewIndexerStack)")
		return 0
	}
	// Events are stored in ascending offset order; the highest offset is always
	// on the last page, so we only need to fetch that one page.
	items, err := d.lastPageItems(ctx, partyID, eventType)
	if err != nil {
		t.Fatalf("MaxPartyEventOffset: fetch last page: %v", err)
		return 0 // unreachable; t.Fatalf calls runtime.Goexit
	}
	var max int64
	for _, ev := range items {
		if ev.LedgerOffset > max {
			max = ev.LedgerOffset
		}
	}
	return max
}

// allPartyEventItems fetches every page of events for (partyID, eventType) and
// returns all items in the order the API returns them (ascending offset).
// Returns nil, nil when no events exist yet.
func (d *DSL) allPartyEventItems(ctx context.Context, partyID string, eventType indexer.EventType) ([]*indexer.ParsedEvent, error) {
	page, err := d.indexer.ListPartyEvents(ctx, partyID, eventType, 1, eventPageSize)
	if err != nil || page == nil || page.Total == 0 {
		return nil, err
	}
	all := make([]*indexer.ParsedEvent, 0, int(page.Total))
	all = append(all, page.Items...)
	totalPages := (int(page.Total) + eventPageSize - 1) / eventPageSize
	for p := 2; p <= totalPages; p++ {
		next, lerr := d.indexer.ListPartyEvents(ctx, partyID, eventType, p, eventPageSize)
		if lerr != nil {
			return nil, lerr
		}
		if next != nil {
			all = append(all, next.Items...)
		}
	}
	return all, nil
}

// lastPageItems fetches only the last page of events for (partyID, eventType),
// where the highest ledger offsets reside. Returns nil, nil when no events exist.
func (d *DSL) lastPageItems(ctx context.Context, partyID string, eventType indexer.EventType) ([]*indexer.ParsedEvent, error) {
	page, err := d.indexer.ListPartyEvents(ctx, partyID, eventType, 1, eventPageSize)
	if err != nil || page == nil || page.Total == 0 {
		return nil, err
	}
	totalPages := (int(page.Total) + eventPageSize - 1) / eventPageSize
	if totalPages == 1 {
		return page.Items, nil
	}
	last, lerr := d.indexer.ListPartyEvents(ctx, partyID, eventType, totalPages, eventPageSize)
	if lerr != nil {
		return nil, lerr
	}
	if last == nil {
		return nil, nil
	}
	return last.Items, nil
}

// WaitForHolderCount polls until GetToken reports HolderCount == expected for
// the token identified by (admin, id).
func (d *DSL) WaitForHolderCount(ctx context.Context, t *testing.T, admin, id string, expected int64) {
	t.Helper()
	if d.indexer == nil {
		t.Fatal("WaitForHolderCount not available: Indexer shim not initialized (use NewFullStack or NewIndexerStack)")
		return
	}
	deadline := time.Now().Add(indexerEventTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastCount int64
	for time.Now().Before(deadline) {
		tok, err := d.indexer.GetToken(ctx, admin, id)
		if err == nil && tok != nil {
			lastCount = tok.HolderCount
			if tok.HolderCount == expected {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context canceled waiting for holder count %d (token %s/%s)", expected, admin, id)
		case <-ticker.C:
		}
	}
	t.Fatalf("timeout waiting for holder count %d: last=%d (token %s/%s)", expected, lastCount, admin, id)
}

// AmountGTE reports whether amount >= min as exact decimal values.
// Uses big.Rat to avoid precision loss with 18-decimal token amounts.
// String comparison is intentionally avoided: "20" > "100" lexicographically.
func AmountGTE(amount, min string) bool {
	a, ok1 := new(big.Rat).SetString(amount)
	m, ok2 := new(big.Rat).SetString(min)
	if !ok1 || !ok2 {
		return false
	}
	return a.Cmp(m) >= 0
}

// AmountLT reports whether amount < min as exact decimal values.
func AmountLT(amount, min string) bool {
	a, ok1 := new(big.Rat).SetString(amount)
	m, ok2 := new(big.Rat).SetString(min)
	if !ok1 || !ok2 {
		return false
	}
	return a.Cmp(m) < 0
}

// amountGTE is the internal alias used by DSL polling helpers.
func amountGTE(amount, min string) bool { return AmountGTE(amount, min) }

// WaitForAPITxReceipt polls the api-server's /eth JSON-RPC facade until the
// transaction at txHash reaches a terminal state, then asserts success.
//
// This helper exists because the api-server's eth_sendRawTransaction is
// asynchronous: the call returns the tx hash immediately after recording the
// pending intent, and the submitter worker subsequently drives the Canton
// transfer to completion (or failure). Standard Ethereum-tooling flow applies:
// submit, then poll eth_getTransactionReceipt.
//
// Behavior:
//   - receipt with Status=1 → returns the receipt.
//   - receipt with Status=0 → t.Fatalf, including the RevertReason from the
//     receipt (we set this from the Canton error message in the miner).
//   - no receipt yet → keeps polling until apiTxReceiptTimeout.
//
// Use this in any e2e test that submits a signed EVM transaction through
// `sys.APIServer.RPC().SendTransaction(...)` and needs to assert it actually
// landed on Canton — relying on WaitForAPIBalance alone hides failure
// reasons (it just times out without telling you why).
func (d *DSL) WaitForAPITxReceipt(ctx context.Context, t *testing.T, txHash common.Hash) *gethtypes.Receipt {
	t.Helper()
	if d.apiServer == nil {
		t.Fatal("WaitForAPITxReceipt not available: APIServer shim not initialized")
		return nil
	}
	rpc := d.apiServer.RPC()
	deadline := time.Now().Add(apiTxReceiptTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var lastErr error
	for time.Now().Before(deadline) {
		receipt, err := rpc.TransactionReceipt(ctx, txHash)
		switch {
		case err == nil && receipt != nil:
			if receipt.Status == gethtypes.ReceiptStatusSuccessful {
				return receipt
			}
			// Try to surface the Canton failure cause. ethclient's standard
			// Receipt type drops unknown fields, so we re-query via the raw
			// RPC client to pick up the non-standard revertReason field.
			t.Fatalf("WaitForAPITxReceipt: tx %s reverted (status=0)%s",
				txHash.Hex(), formatRevertReason(ctx, d.apiServer.RPC(), txHash))
			return nil
		case err != nil && !errors.Is(err, ethereum.NotFound):
			// Genuine RPC failure, not just "tx not yet visible". Surface it
			// instead of looping silently until the timeout.
			lastErr = err
		}
		select {
		case <-ctx.Done():
			t.Fatal("context canceled waiting for API tx receipt")
			return nil
		case <-ticker.C:
		}
	}
	if lastErr != nil {
		t.Fatalf("WaitForAPITxReceipt: timed out for tx %s: last RPC error: %v", txHash.Hex(), lastErr)
	}
	t.Fatalf("WaitForAPITxReceipt: timed out waiting for tx %s receipt", txHash.Hex())
	return nil
}

// formatRevertReason fetches the receipt as a raw JSON map to pull out the
// non-standard revertReason field surfaced by our api-server for status=0
// receipts. Best-effort: returns "" if anything goes wrong so we never mask
// the underlying Status=0 assertion failure.
func formatRevertReason(ctx context.Context, client *ethclient.Client, txHash common.Hash) string {
	var raw map[string]any
	if err := client.Client().CallContext(ctx, &raw, "eth_getTransactionReceipt", txHash); err != nil {
		return ""
	}
	if reason, ok := raw["revertReason"].(string); ok && reason != "" {
		return ": " + reason
	}
	return ""
}

// WaitForEthBalance polls the Anvil ERC-20 balance of ownerAddr for tokenAddr
// until it is >= minWei, or the 120s timeout is reached. minWei is expressed in
// the token's smallest unit (wei for 18-decimal tokens). Use this to confirm
// that the relayer has released tokens on Ethereum after a Canton withdrawal.
func (d *DSL) WaitForEthBalance(ctx context.Context, t *testing.T, tokenAddr, ownerAddr common.Address, minWei *big.Int) {
	t.Helper()
	if d.anvil == nil {
		t.Fatal("WaitForEthBalance not available: Anvil shim not initialized (use NewFullStack)")
		return
	}
	deadline := time.Now().Add(ethBalanceTimeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastBal *big.Int
	for time.Now().Before(deadline) {
		bal, err := d.anvil.ERC20Balance(ctx, tokenAddr, ownerAddr)
		if err == nil && bal != nil {
			lastBal = bal
			if bal.Cmp(minWei) >= 0 {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("context canceled waiting for Eth ERC-20 balance")
		case <-ticker.C:
		}
	}
	t.Fatalf("WaitForEthBalance: timed out waiting for balance >= %s, last=%v (token=%s owner=%s)",
		minWei, lastBal, tokenAddr.Hex(), ownerAddr.Hex())
}

// SignTransactionHash signs a hex-encoded transaction hash with the ECDSA
// private key. Used by tests to produce the Canton signature for ExecuteTransfer.
func SignTransactionHash(hexKey, txHashHex string) (string, error) {
	key, err := crypto.HexToECDSA(hexKey)
	if err != nil {
		return "", fmt.Errorf("parse key: %w", err)
	}
	hashBytes, err := hex.DecodeString(strings.TrimPrefix(txHashHex, "0x"))
	if err != nil {
		return "", fmt.Errorf("decode tx hash: %w", err)
	}
	sig, err := crypto.Sign(hashBytes, key)
	if err != nil {
		return "", fmt.Errorf("sign tx hash: %w", err)
	}
	return "0x" + hex.EncodeToString(sig), nil
}
