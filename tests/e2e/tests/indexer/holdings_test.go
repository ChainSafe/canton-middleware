//go:build e2e

package indexer_test

import (
	"context"
	"math/big"
	"testing"

	"github.com/chainsafe/canton-middleware/pkg/indexer"
	"github.com/chainsafe/canton-middleware/pkg/transfer"
	"github.com/chainsafe/canton-middleware/tests/e2e/devstack/presets"
	"github.com/chainsafe/canton-middleware/tests/e2e/devstack/system"
)

// assertHoldingsMatchBalance lists a party's holdings of one instrument and checks
// that they are well-formed and add up to the party's indexed balance.
func assertHoldingsMatchBalance(ctx context.Context, t *testing.T, sys *system.APISystem, party, admin, id string) {
	t.Helper()

	page, err := sys.Indexer.ListHoldings(ctx, party, admin, id, 1, 200)
	if err != nil {
		t.Fatalf("list holdings of %s: %v", party, err)
	}
	if len(page.Items) == 0 || page.Total != int64(len(page.Items)) {
		t.Fatalf("holdings of %s: got %d items, total %d", party, len(page.Items), page.Total)
	}

	sum := new(big.Rat)
	for _, h := range page.Items {
		if h.PartyID != party || h.InstrumentAdmin != admin || h.InstrumentID != id {
			t.Errorf("holding %s: got party=%s instrument=%s/%s", h.ContractID, h.PartyID, h.InstrumentAdmin, h.InstrumentID)
		}
		if h.ContractID == "" || h.LedgerOffset <= 0 || h.Locked {
			t.Errorf("holding: got contract_id=%q ledger_offset=%d locked=%v", h.ContractID, h.LedgerOffset, h.Locked)
		}
		amount, ok := new(big.Rat).SetString(h.Amount)
		if !ok {
			t.Fatalf("holding %s: invalid amount %q", h.ContractID, h.Amount)
		}
		sum.Add(sum, amount)
	}

	bal, err := sys.Indexer.GetBalance(ctx, party, admin, id)
	if err != nil {
		t.Fatalf("get balance of %s: %v", party, err)
	}
	balance, ok := new(big.Rat).SetString(bal.Amount)
	if !ok {
		t.Fatalf("balance of %s: invalid amount %q", party, bal.Amount)
	}
	if sum.Cmp(balance) != 0 {
		t.Errorf("holdings of %s add up to %s, balance is %s", party, sum.FloatString(10), balance.FloatString(10))
	}
}

// TestIndexer_Holdings_AfterMintAndTransfer mints DEMO to User1, transfers part
// of it to User2, and checks after each step that the holdings the indexer lists
// add up to the balance it reports. The transfer archives the minted holding, so
// the check fails if archived holdings are kept or new ones are missed.
func TestIndexer_Holdings_AfterMintAndTransfer(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	resp1, kp1 := sys.DSL.RegisterExternalUser(ctx, t, sys.Accounts.User1)
	resp2, _ := sys.DSL.RegisterExternalUser(ctx, t, sys.Accounts.User2)

	admin := sys.Manifest.DemoInstrumentAdmin
	id := sys.Manifest.DemoInstrumentID

	sys.DSL.MintDEMO(ctx, t, resp1.Party, "50")
	sys.DSL.WaitForCantonBalance(ctx, t, resp1.Party, admin, id, "50")
	assertHoldingsMatchBalance(ctx, t, sys, resp1.Party, admin, id)

	prepResp, err := sys.APIServer.PrepareTransfer(ctx, &sys.Accounts.User1, &transfer.PrepareRequest{
		To:              sys.Accounts.User2.Address.Hex(),
		Amount:          "10",
		Token:           "DEMO",
		ValiditySeconds: 3600,
	})
	if err != nil {
		t.Fatalf("prepare transfer: %v", err)
	}
	sig, fingerprint := signCantonTx(t, kp1, prepResp.TransactionHash)
	execResp, err := sys.APIServer.ExecuteTransfer(ctx, &sys.Accounts.User1, &transfer.ExecuteRequest{
		TransferID: prepResp.TransferID,
		Signature:  sig,
		SignedBy:   fingerprint,
	})
	if err != nil {
		t.Fatalf("execute transfer: %v", err)
	}
	if execResp.Status != indexer.TransferStatusCompleted {
		t.Fatalf("transfer status: want %s, got %q", indexer.TransferStatusCompleted, execResp.Status)
	}

	sys.DSL.WaitForCantonBalance(ctx, t, resp2.Party, admin, id, "10")
	assertHoldingsMatchBalance(ctx, t, sys, resp1.Party, admin, id)
	assertHoldingsMatchBalance(ctx, t, sys, resp2.Party, admin, id)

	other, err := sys.Indexer.ListHoldings(ctx, resp2.Party, admin, "no-such-instrument", 1, 200)
	if err != nil {
		t.Fatalf("list holdings with a non-matching filter: %v", err)
	}
	if other.Total != 0 || len(other.Items) != 0 {
		t.Errorf("non-matching instrument filter: got %d items, total %d", len(other.Items), other.Total)
	}
}
