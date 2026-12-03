// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	commands  *fakeCommandService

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

func (f *fakeLedger) Command() lapiv2.CommandServiceClient { return f.commands }

func (*fakeLedger) AuthContext(ctx context.Context) context.Context { return ctx }

// fakeCommandService records the submitted request and returns a fixed result.
type fakeCommandService struct {
	lapiv2.CommandServiceClient
	request  *lapiv2.SubmitAndWaitForTransactionRequest
	response *lapiv2.SubmitAndWaitForTransactionResponse
	err      error
}

func (f *fakeCommandService) SubmitAndWaitForTransaction(
	_ context.Context, in *lapiv2.SubmitAndWaitForTransactionRequest, _ ...grpc.CallOption,
) (*lapiv2.SubmitAndWaitForTransactionResponse, error) {
	f.request = in
	return f.response, f.err
}

type fakeIdentity struct {
	identity.Identity
	mappings map[string]*identity.FingerprintMapping
}

func (*fakeIdentity) PackageID() string { return "common-pkg" }

func (f *fakeIdentity) GetFingerprintMapping(_ context.Context, fingerprint string) (*identity.FingerprintMapping, error) {
	m, ok := f.mappings[fingerprint]
	if !ok {
		return nil, errors.New("fingerprint mapping not found")
	}
	return m, nil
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

func TestGetDepositState_MappingLookupError(t *testing.T) {
	c := newTestClient(&fakeLedger{end: 10, contracts: map[string][]*lapiv2.CreatedEvent{
		"PendingDeposit": {depositContract("pending-cid", "0xaaa")},
	}})
	c.identity = &fakeIdentity{}

	if _, err := c.GetDepositState(context.Background(), "0xaaa"); err == nil {
		t.Fatal("expected the fingerprint mapping lookup error")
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
			withdrawalContract("withdrawal-pending", 7, "Pending"),
			withdrawalContract("withdrawal-completed", 8, "Completed"),
		},
	}})

	got, err := c.ListPendingWithdrawals(context.Background())
	if err != nil {
		t.Fatalf("ListPendingWithdrawals() failed: %v", err)
	}
	if len(got) != 1 || got[0].ContractID != "withdrawal-pending" || got[0].EventID != "7-0" {
		t.Fatalf("unexpected pending withdrawals: %+v", got)
	}
}

func newDepositCommandClient(commands *fakeCommandService) *Client {
	return newTestClient(&fakeLedger{end: 10, commands: commands, contracts: map[string][]*lapiv2.CreatedEvent{
		"WayfinderBridgeConfig": {{ContractId: "config-cid"}},
	}})
}

func TestCreatePendingDeposit_CommandID(t *testing.T) {
	created := &lapiv2.SubmitAndWaitForTransactionResponse{Transaction: &lapiv2.Transaction{Events: []*lapiv2.Event{{
		Event: &lapiv2.Event_Created{Created: &lapiv2.CreatedEvent{
			ContractId: "pending-cid",
			TemplateId: &lapiv2.Identifier{ModuleName: "Common.FingerprintAuth", EntityName: "PendingDeposit"},
			CreatedAt:  timestamppb.New(time.Unix(1_790_000_000, 0)),
		}},
	}}}}
	req := CreatePendingDepositRequest{Fingerprint: "fp-1", Amount: "1", EvmTxHash: "0xaaa"}

	// The relayer's per-deposit command ID must reach the ledger unchanged: Canton
	// deduplicates on it, which is what stops two attempts creating two PendingDeposits.
	commands := &fakeCommandService{response: created}
	req.CommandID = "relayer-deposit-0xaaa-0"
	got, err := newDepositCommandClient(commands).CreatePendingDeposit(context.Background(), req)
	if err != nil {
		t.Fatalf("CreatePendingDeposit() failed: %v", err)
	}
	if got.ContractID != "pending-cid" || got.MappingCID != "mapping-cid" {
		t.Fatalf("unexpected pending deposit: %+v", got)
	}
	if id := commands.request.GetCommands().GetCommandId(); id != req.CommandID {
		t.Fatalf("submitted command ID = %q, want %q", id, req.CommandID)
	}

	// Without one, a fresh ID is generated.
	commands = &fakeCommandService{response: created}
	req.CommandID = ""
	if _, err = newDepositCommandClient(commands).CreatePendingDeposit(context.Background(), req); err != nil {
		t.Fatalf("CreatePendingDeposit() without a command ID failed: %v", err)
	}
	if commands.request.GetCommands().GetCommandId() == "" {
		t.Fatal("expected a generated command ID")
	}
}

func TestCreatePendingDeposit_DuplicateCommand(t *testing.T) {
	commands := &fakeCommandService{err: status.Error(codes.AlreadyExists, "DUPLICATE_COMMAND")}

	_, err := newDepositCommandClient(commands).CreatePendingDeposit(context.Background(), CreatePendingDepositRequest{
		Fingerprint: "fp-1", Amount: "1", EvmTxHash: "0xaaa", CommandID: "relayer-deposit-0xaaa-0",
	})
	if !errors.Is(err, ErrDuplicateCommand) {
		t.Fatalf("expected ErrDuplicateCommand, got %v", err)
	}
}
