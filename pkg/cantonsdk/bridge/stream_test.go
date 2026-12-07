// SPDX-License-Identifier: Apache-2.0

package bridge

import (
	"context"
	"errors"
	"io"
	"testing"

	"google.golang.org/grpc"

	lapiv2 "github.com/chainsafe/canton-middleware/pkg/cantonsdk/lapi/v2"
	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/ledger"
)

type fakeUpdatesStream struct {
	grpc.ClientStream
	responses []*lapiv2.GetUpdatesResponse
}

func (s *fakeUpdatesStream) Recv() (*lapiv2.GetUpdatesResponse, error) {
	if len(s.responses) == 0 {
		return nil, io.EOF
	}
	r := s.responses[0]
	s.responses = s.responses[1:]
	return r, nil
}

type fakeUpdateClient struct {
	lapiv2.UpdateServiceClient
	stream *fakeUpdatesStream
}

func (f *fakeUpdateClient) GetUpdates(
	context.Context, *lapiv2.GetUpdatesRequest, ...grpc.CallOption,
) (grpc.ServerStreamingClient[lapiv2.GetUpdatesResponse], error) {
	return f.stream, nil
}

type fakeStreamLedger struct {
	ledger.Ledger
	update *fakeUpdateClient
}

func (f *fakeStreamLedger) Update() lapiv2.UpdateServiceClient            { return f.update }
func (*fakeStreamLedger) AuthContext(ctx context.Context) context.Context { return ctx }

func withdrawalTx(offset int64, nodeIDs ...int32) *lapiv2.GetUpdatesResponse {
	tx := &lapiv2.Transaction{UpdateId: "update", Offset: offset}
	for _, n := range nodeIDs {
		tx.Events = append(tx.Events, &lapiv2.Event{Event: &lapiv2.Event_Created{Created: &lapiv2.CreatedEvent{
			ContractId:      "withdrawal",
			Offset:          offset,
			NodeId:          n,
			TemplateId:      &lapiv2.Identifier{ModuleName: bridgeContractsModule, EntityName: "WithdrawalEvent"},
			CreateArguments: &lapiv2.Record{},
		}}})
	}
	return &lapiv2.GetUpdatesResponse{Update: &lapiv2.GetUpdatesResponse_Transaction{Transaction: tx}}
}

func newStreamClient(responses ...*lapiv2.GetUpdatesResponse) *Client {
	return &Client{
		cfg:    &Config{OperatorParty: "operator::1220"},
		ledger: &fakeStreamLedger{update: &fakeUpdateClient{stream: &fakeUpdatesStream{responses: responses}}},
	}
}

func TestStreamWithdrawalEventsOnce_AdvancesOffsetPerTransaction(t *testing.T) {
	c := newStreamClient(withdrawalTx(50, 0, 1), withdrawalTx(60, 0))
	outCh := make(chan *WithdrawalEvent, 3)
	last := "10"

	if err := c.streamWithdrawalEventsOnce(context.Background(), last, outCh, &last); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF at end of stream, got %v", err)
	}
	if got := len(outCh); got != 3 {
		t.Fatalf("expected 3 withdrawal events, got %d", got)
	}
	if last != "60" {
		t.Fatalf("expected last offset 60, got %q", last)
	}
}

func TestStreamWithdrawalEventsOnce_KeepsOffsetOnPartialTransaction(t *testing.T) {
	c := newStreamClient(withdrawalTx(50, 0, 1))
	outCh := make(chan *WithdrawalEvent) // unbuffered: only the first send is received
	last := "10"

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-outCh
		cancel()
	}()

	if err := c.streamWithdrawalEventsOnce(ctx, last, outCh, &last); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	// The second event of transaction 50 was not delivered, so a reconnect must
	// start before 50 and replay it.
	if last != "10" {
		t.Fatalf("expected last offset to stay 10, got %q", last)
	}
}
