//go:build e2e

package indexer_test

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/chainsafe/canton-middleware/pkg/indexer"
	indexerclient "github.com/chainsafe/canton-middleware/pkg/indexer/client"
	"github.com/chainsafe/canton-middleware/tests/e2e/devstack/presets"
	"github.com/chainsafe/canton-middleware/tests/e2e/devstack/shim"
	"github.com/chainsafe/canton-middleware/tests/e2e/devstack/stack"
)

// TestIndexer_ScopedToOwnParticipant verifies that the indexer, which reads
// Participant 1, shows only what P1's parties are stakeholders of. USDCx held by
// a P2 party, and its offer to another P2 party, must not appear. After the P2
// party sends part of it to a P1 party, only that receiver's balance and that
// one transfer do.
func TestIndexer_ScopedToOwnParticipant(t *testing.T) {
	t.Parallel()

	const usdcx = "USDCx"

	sys := presets.NewMultiParticipantStack(t)
	ctx := context.Background()

	admin := sys.Manifest.USDCxInstrumentAdmin
	id := sys.Manifest.USDCxInstrumentID

	suffix := uuid.NewString()[:8]
	holder, err := sys.Canton2.AllocateParty(ctx, "scope-holder-"+suffix)
	if err != nil {
		t.Fatalf("allocate holder on P2: %v", err)
	}
	peer, err := sys.Canton2.AllocateParty(ctx, "scope-peer-"+suffix)
	if err != nil {
		t.Fatalf("allocate peer on P2: %v", err)
	}

	// State that exists only on P2: holder owns 10 USDCx and offers 1 of it to peer.
	if err = sys.Canton2.MintToken(ctx, holder, usdcx, "10"); err != nil {
		t.Fatalf("mint USDCx to holder on P2: %v", err)
	}
	if err = sys.Canton2.TransferToken(ctx, holder, peer, usdcx, "1"); err != nil {
		t.Fatalf("offer USDCx from holder to peer on P2: %v", err)
	}
	waitForP2Balance(ctx, t, sys.Canton2, holder, usdcx, "10")

	// The indexer reads one ordered stream, so once it shows this later mint on
	// P1 it has processed everything P1 received before it. The receiver is new on
	// every run, so neither wait can be satisfied by an earlier run's balance.
	receiver := sys.DSL.RegisterUser(ctx, t, newAccount(t))
	sys.DSL.MintDEMO(ctx, t, receiver.Party, "1")
	sys.DSL.WaitForCantonBalance(ctx, t, receiver.Party,
		sys.Manifest.DemoInstrumentAdmin, sys.Manifest.DemoInstrumentID, "1")

	for _, party := range []string{holder, peer} {
		requireNoIndexedBalance(ctx, t, sys.Indexer, party, admin, id)
		if got := indexedTransfers(ctx, t, sys.Indexer, party); len(got) != 0 {
			t.Fatalf("P2 party %s: want no indexed transfers, got %+v", party, got)
		}
	}

	// Cross-participant transfer: holder sends 4 USDCx to the custodial receiver
	// on P1, whose offer the accept worker accepts.
	if err = sys.Canton2.TransferToken(ctx, holder, receiver.Party, usdcx, "4"); err != nil {
		t.Fatalf("transfer USDCx from holder (P2) to receiver (P1): %v", err)
	}
	sys.DSL.WaitForCantonBalance(ctx, t, receiver.Party, admin, id, "4")

	bal, err := sys.Indexer.GetBalance(ctx, receiver.Party, admin, id)
	if err != nil {
		t.Fatalf("get receiver balance: %v", err)
	}
	if !sameAmount(bal.Amount, "4") {
		t.Fatalf("receiver balance: want 4, got %s", bal.Amount)
	}

	// P2 still holds the rest: 5 spendable and 1 locked in the offer to peer.
	waitForP2Balance(ctx, t, sys.Canton2, holder, usdcx, "6")
	for _, party := range []string{holder, peer} {
		requireNoIndexedBalance(ctx, t, sys.Indexer, party, admin, id)
	}
	if got := indexedTransfers(ctx, t, sys.Indexer, peer); len(got) != 0 {
		t.Fatalf("peer: want no indexed transfers, got %+v", got)
	}

	// The one transfer indexed for holder is the one a P1 party takes part in.
	transfers := indexedTransfers(ctx, t, sys.Indexer, holder)
	if len(transfers) != 1 {
		t.Fatalf("holder: want only the transfer to the P1 receiver, got %+v", transfers)
	}
	tr := transfers[0]
	if tr.FromPartyID != holder || tr.ToPartyID != receiver.Party ||
		tr.InstrumentAdmin != admin || tr.InstrumentID != id ||
		!sameAmount(tr.Amount, "4") ||
		tr.Kind != indexer.TransferKindOffer || tr.Status != indexer.TransferStatusCompleted {
		t.Fatalf("holder: unexpected indexed transfer %+v", tr)
	}
}

// newAccount returns an account with a freshly generated key.
func newAccount(t *testing.T) stack.Account {
	t.Helper()

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return stack.Account{
		Address:    crypto.PubkeyToAddress(key.PublicKey),
		PrivateKey: hex.EncodeToString(crypto.FromECDSA(key)),
	}
}

// requireNoIndexedBalance fails unless the indexer answers 404 for party's
// balance of the instrument and lists no balance of any instrument for it.
func requireNoIndexedBalance(ctx context.Context, t *testing.T, ix stack.Indexer, party, admin, id string) {
	t.Helper()

	bal, err := ix.GetBalance(ctx, party, admin, id)
	if err == nil {
		t.Fatalf("indexer has a %s balance for %s: %s", id, party, bal.Amount)
	}
	var he *shim.HTTPError
	if !errors.As(err, &he) || he.Code != http.StatusNotFound {
		t.Fatalf("indexer balance of %s: want 404, got %v", party, err)
	}

	page, err := ix.ListBalancesForParty(ctx, party, 1, 1)
	if err != nil {
		t.Fatalf("list indexer balances of %s: %v", party, err)
	}
	if page.Total != 0 {
		t.Fatalf("indexer lists %d balances for %s, want none", page.Total, party)
	}
}

// indexedTransfers returns every transfer the indexer holds for party, as
// sender or receiver.
func indexedTransfers(ctx context.Context, t *testing.T, ix stack.Indexer, party string) []indexer.Transfer {
	t.Helper()

	client, err := indexerclient.New(ix.Endpoint(), &http.Client{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("indexer client: %v", err)
	}
	page, err := client.GetTransfers(ctx, party,
		indexer.TransferQuery{Role: indexer.TransferRoleAny}, indexer.Pagination{Page: 1, Limit: 200})
	if err != nil {
		t.Fatalf("list indexed transfers of %s: %v", party, err)
	}
	if page.Total != int64(len(page.Items)) {
		t.Fatalf("indexed transfers of %s: got %d of %d", party, len(page.Items), page.Total)
	}
	return page.Items
}

// waitForP2Balance polls Participant 2's ledger until party holds exactly want
// of symbol, counting holdings locked in its open offers.
func waitForP2Balance(ctx context.Context, t *testing.T, p2 stack.Canton, party, symbol, want string) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)
	for {
		got, err := p2.GetCantonBalance(ctx, party, symbol)
		if err == nil && sameAmount(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("P2 balance of %s: want %s %s, got %q (err: %v)", party, want, symbol, got, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// sameAmount reports whether two decimal strings are numerically equal.
func sameAmount(a, b string) bool { return amtGTE(a, b) && amtGTE(b, a) }
