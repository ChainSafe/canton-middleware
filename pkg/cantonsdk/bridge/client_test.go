// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/identity"
	lapiv2 "github.com/chainsafe/canton-middleware/pkg/cantonsdk/lapi/v2"
	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/ledger"
)

// fakeLedger serves active contracts by template entity name. Methods not
// overridden panic through the nil embedded interface.
type fakeLedger struct {
	ledger.Ledger
	end       int64
	contracts map[string][]*lapiv2.CreatedEvent

	endCalls       int
	queriedOffsets []int64
}

func (f *fakeLedger) GetLedgerEnd(context.Context) (int64, error) {
	f.endCalls++
	return f.end, nil
}

func (f *fakeLedger) GetActiveContractsByTemplate(
	_ context.Context, offset int64, _ []string, tid *lapiv2.Identifier,
) ([]*lapiv2.CreatedEvent, error) {
	f.queriedOffsets = append(f.queriedOffsets, offset)
	return f.contracts[tid.EntityName], nil
}

type fakeIdentity struct {
	identity.Identity
	mappings map[string]*identity.FingerprintMapping
}

func (*fakeIdentity) PackageID() string { return "common-pkg" }

func (f *fakeIdentity) GetFingerprintMapping(_ context.Context, fingerprint string) (*identity.FingerprintMapping, error) {
	return f.mappings[fingerprint], nil
}

func depositContract(cid, evmTxHash string) *lapiv2.CreatedEvent {
	text := func(s string) *lapiv2.Value { return &lapiv2.Value{Sum: &lapiv2.Value_Text{Text: s}} }
	return &lapiv2.CreatedEvent{
		ContractId: cid,
		CreatedAt:  timestamppb.New(time.Unix(1_790_000_000, 0)),
		CreateArguments: &lapiv2.Record{Fields: []*lapiv2.RecordField{
			{Label: "evmTxHash", Value: text(evmTxHash)},
			{Label: "fingerprint", Value: text("fp-1")},
		}},
	}
}

func newTestClient(l *fakeLedger) *Client {
	return &Client{
		cfg:    &Config{OperatorParty: "operator::1220"},
		ledger: l,
		identity: &fakeIdentity{mappings: map[string]*identity.FingerprintMapping{
			"fp-1": {ContractID: "mapping-cid", Fingerprint: "fp-1"},
		}},
	}
}

func TestGetDepositState_ReceiptMeansMinted(t *testing.T) {
	c := newTestClient(&fakeLedger{end: 10, contracts: map[string][]*lapiv2.CreatedEvent{
		"DepositReceipt": {depositContract("receipt-cid", "0xbbb")},
	}})

	state, err := c.GetDepositState(context.Background(), "0xbbb")
	if err != nil || !state.Minted || state.Pending != nil {
		t.Fatalf("expected minted with no pending deposit, got %+v (err %v)", state, err)
	}
}

func TestGetDepositState_PendingDepositIsNotMinted(t *testing.T) {
	c := newTestClient(&fakeLedger{end: 10, contracts: map[string][]*lapiv2.CreatedEvent{
		"PendingDeposit": {
			depositContract("other-cid", "0xother"),
			depositContract("pending-cid", "0xaaa"),
		},
	}})

	state, err := c.GetDepositState(context.Background(), "0xaaa")
	if err != nil {
		t.Fatalf("GetDepositState() failed: %v", err)
	}
	if state.Minted {
		t.Fatal("a PendingDeposit alone must not count as minted")
	}
	p := state.Pending
	if p == nil || p.ContractID != "pending-cid" || p.MappingCID != "mapping-cid" || p.Fingerprint != "fp-1" {
		t.Fatalf("unexpected pending deposit: %+v", p)
	}
}

func TestGetDepositState_ReadsOneLedgerOffset(t *testing.T) {
	l := &fakeLedger{end: 10}
	c := newTestClient(l)

	state, err := c.GetDepositState(context.Background(), "0xmissing")
	if err != nil || state.Minted || state.Pending != nil {
		t.Fatalf("expected an empty state, got %+v (err %v)", state, err)
	}
	// Reading both templates at one offset is what prevents a concurrent mint from
	// being seen as neither pending nor minted.
	if l.endCalls != 1 {
		t.Fatalf("expected one ledger-end read, got %d", l.endCalls)
	}
	for _, off := range l.queriedOffsets {
		if off != 10 {
			t.Fatalf("expected every query at offset 10, got %v", l.queriedOffsets)
		}
	}
}

func TestGetDepositState_EmptyLedger(t *testing.T) {
	state, err := newTestClient(&fakeLedger{end: 0}).GetDepositState(context.Background(), "0xaaa")
	if err != nil || state.Minted || state.Pending != nil {
		t.Fatalf("expected an empty state on an empty ledger, got %+v (err %v)", state, err)
	}
}

func TestGetDepositState_RequiresTxHash(t *testing.T) {
	if _, err := newTestClient(&fakeLedger{end: 10}).GetDepositState(context.Background(), ""); err == nil {
		t.Fatal("expected an error for an empty tx hash")
	}
}

func withdrawalContract(cid string, offset int64, status string) *lapiv2.CreatedEvent {
	return &lapiv2.CreatedEvent{
		ContractId: cid,
		Offset:     offset,
		CreateArguments: &lapiv2.Record{Fields: []*lapiv2.RecordField{
			{Label: "status", Value: &lapiv2.Value{Sum: &lapiv2.Value_Variant{Variant: &lapiv2.Variant{Constructor: status}}}},
		}},
	}
}

func TestListPendingWithdrawals(t *testing.T) {
	c := newTestClient(&fakeLedger{end: 10, contracts: map[string][]*lapiv2.CreatedEvent{
		"WithdrawalEvent": {
			withdrawalContract("pending-cid", 7, "Pending"),
			withdrawalContract("completed-cid", 8, "Completed"),
		},
	}})

	got, err := c.ListPendingWithdrawals(context.Background())
	if err != nil {
		t.Fatalf("ListPendingWithdrawals() failed: %v", err)
	}
	if len(got) != 1 || got[0].ContractID != "pending-cid" || got[0].EventID != "7-0" {
		t.Fatalf("unexpected pending withdrawals: %+v", got)
	}
}
