// SPDX-License-Identifier: Apache-2.0

package engine_test

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"

	bridgesdk "github.com/chainsafe/canton-middleware/pkg/cantonsdk/bridge"
	"github.com/chainsafe/canton-middleware/pkg/ethereum"
	"github.com/chainsafe/canton-middleware/pkg/relayer"
	"github.com/chainsafe/canton-middleware/pkg/relayer/engine"
	relayermocks "github.com/chainsafe/canton-middleware/pkg/relayer/engine/mocks"
)

func TestCantonSource_ExtractOffset(t *testing.T) {
	source := engine.NewCantonSource(nil, "0xtoken", relayer.ChainCanton, engine.NewNopMetrics())
	// The offset before the event's transaction, so a restart replays its siblings.
	if got := source.ExtractOffset(&relayer.Event{ID: "12345-0"}); got != "12344" {
		t.Fatalf("expected offset 12344, got %q", got)
	}
	if got := source.ExtractOffset(&relayer.Event{ID: "1-0"}); got != "0" {
		t.Fatalf("expected offset 0, got %q", got)
	}
	if got := source.ExtractOffset(&relayer.Event{ID: "bad"}); got != "" {
		t.Fatalf("expected empty offset for malformed event id, got %q", got)
	}
}

func TestCantonSource_StreamEvents_MapsWithdrawalAndSignalsUnexpectedClose(t *testing.T) {
	ctx := context.Background()
	bridgeClient := relayermocks.NewCantonBridge(t)
	withdrawalCh := make(chan *bridgesdk.WithdrawalEvent, 1)

	bridgeClient.EXPECT().StreamWithdrawalEvents(ctx, "50").Return((<-chan *bridgesdk.WithdrawalEvent)(withdrawalCh))

	source := engine.NewCantonSource(bridgeClient, "0xtoken", relayer.ChainCanton, engine.NewNopMetrics())
	eventCh, errCh := source.StreamEvents(ctx, "50")

	withdrawalCh <- &bridgesdk.WithdrawalEvent{
		ContractID:     "cid-1",
		EventID:        "51-0",
		TransactionID:  "tx-1",
		UserParty:      "user-party",
		EvmDestination: "0xrecipient",
		Amount:         "100",
	}
	close(withdrawalCh)

	select {
	case got := <-eventCh:
		if got == nil {
			t.Fatalf("expected event, got nil")
		}
		if got.ID != "51-0" || got.TransactionID != "tx-1" || got.SourceTxHash != "cid-1" || got.SourceContractID != "cid-1" {
			t.Fatalf("unexpected mapped event: %+v", got)
		}
		if got.TokenAddress != "0xtoken" || got.Sender != "user-party" || got.Recipient != "0xrecipient" || got.Amount != "100" {
			t.Fatalf("unexpected mapped event fields: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mapped canton event")
	}

	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "closed unexpectedly") {
			t.Fatalf("unexpected stream close error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canton stream close error")
	}
}

func TestCantonSource_StreamEvents_ExitsWhenConsumerStopsReading(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	bridgeClient := relayermocks.NewCantonBridge(t)
	withdrawalCh := make(chan *bridgesdk.WithdrawalEvent, 2)
	withdrawalCh <- &bridgesdk.WithdrawalEvent{ContractID: "cid-1", EventID: "51-0"}
	withdrawalCh <- &bridgesdk.WithdrawalEvent{ContractID: "cid-2", EventID: "51-1"}

	bridgeClient.EXPECT().StreamWithdrawalEvents(mock.Anything, "50").Return((<-chan *bridgesdk.WithdrawalEvent)(withdrawalCh))

	source := engine.NewCantonSource(bridgeClient, "0xtoken", relayer.ChainCanton, engine.NewNopMetrics())
	eventCh, _ := source.StreamEvents(ctx, "50")

	// The processor returned early and reads nothing more. Cancelling must let the
	// source goroutine exit rather than stay blocked on its send. With no reader,
	// cancellation is the only ready case, so the next receive must see the
	// channel closed, not a send that was still pending.
	cancel()
	time.Sleep(200 * time.Millisecond)
	select {
	case ev, ok := <-eventCh:
		if ok {
			t.Fatalf("source was still blocked sending %+v after cancellation", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("source goroutine did not exit after cancellation")
	}
}

func TestCantonSource_StreamEvents_ContextCancellationDoesNotReportCloseError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	bridgeClient := relayermocks.NewCantonBridge(t)
	withdrawalCh := make(chan *bridgesdk.WithdrawalEvent)

	bridgeClient.EXPECT().StreamWithdrawalEvents(ctx, "").Return((<-chan *bridgesdk.WithdrawalEvent)(withdrawalCh))

	source := engine.NewCantonSource(bridgeClient, "0xtoken", relayer.ChainCanton, engine.NewNopMetrics())
	_, errCh := source.StreamEvents(ctx, "")

	cancel()

	select {
	case err, ok := <-errCh:
		if ok && err != nil {
			t.Fatalf("expected no error on context cancellation, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canton stream shutdown")
	}
}

func TestEthereumSource_ExtractOffset(t *testing.T) {
	src := engine.NewEthereumSource(nil, relayer.ChainEthereum, engine.NewNopMetrics())
	if got := src.ExtractOffset(&relayer.Event{SourceBlockNumber: 0}); got != "" {
		t.Fatalf("expected empty offset for block 0, got %q", got)
	}
	// A deposit's block may hold more deposits: persist the block before it.
	if got := src.ExtractOffset(&relayer.Event{SourceBlockNumber: 123}); got != "122" {
		t.Fatalf("expected offset 122 for a deposit, got %q", got)
	}
	// A checkpoint marks a fully scanned range: persist its block.
	if got := src.ExtractOffset(&relayer.Event{SourceBlockNumber: 123, Checkpoint: true}); got != "123" {
		t.Fatalf("expected offset 123 for a checkpoint, got %q", got)
	}
}

func TestEthereumSource_StreamEvents_InvalidOffset(t *testing.T) {
	ctx := context.Background()
	ethClient := relayermocks.NewEthereumBridgeClient(t)
	source := engine.NewEthereumSource(ethClient, relayer.ChainEthereum, engine.NewNopMetrics())

	_, errCh := source.StreamEvents(ctx, "not-a-number")

	select {
	case err := <-errCh:
		if err == nil || err.Error() == "" {
			t.Fatalf("expected parse error for invalid offset")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for invalid offset error")
	}
}

func TestEthereumSource_StreamEvents_MapsDepositEvent(t *testing.T) {
	ctx := context.Background()
	ethClient := relayermocks.NewEthereumBridgeClient(t)

	deposit := &ethereum.DepositEvent{
		Token:       common.HexToAddress("0x1111111111111111111111111111111111111111"),
		Sender:      common.HexToAddress("0x2222222222222222222222222222222222222222"),
		Amount:      big.NewInt(1000),
		Nonce:       big.NewInt(7),
		BlockNumber: 42,
		TxHash:      common.HexToHash("0xabc"),
		LogIndex:    3,
	}
	deposit.CantonRecipient[0] = 0xaa
	deposit.CantonRecipient[1] = 0xbb

	ethClient.EXPECT().
		WatchDepositEvents(ctx, uint64(12), mock.Anything).
		RunAndReturn(func(_ context.Context, _ uint64, handler func(*ethereum.DepositEvent) error) error {
			return handler(deposit)
		})

	source := engine.NewEthereumSource(ethClient, relayer.ChainEthereum, engine.NewNopMetrics())
	eventCh, errCh := source.StreamEvents(ctx, "12")

	select {
	case err, ok := <-errCh:
		if ok && err != nil {
			t.Fatalf("unexpected error from ethereum stream: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ethereum stream to close")
	}

	select {
	case event, ok := <-eventCh:
		if !ok {
			t.Fatal("expected mapped event, channel closed")
		}
		if event.ID != deposit.TxHash.Hex()+"-3" {
			t.Fatalf("unexpected event ID: got %s", event.ID)
		}
		if event.SourceTxHash != deposit.TxHash.Hex() || event.TokenAddress != deposit.Token.Hex() || event.Amount != "1000" {
			t.Fatalf("unexpected mapped event values: %+v", event)
		}
		if event.Sender != deposit.Sender.Hex() || event.Recipient == "" || event.Nonce != 7 || event.SourceBlockNumber != 42 {
			t.Fatalf("unexpected sender/recipient/nonce/block in mapped event: %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mapped ethereum event")
	}
}

func TestEthereumSource_StreamEvents_EmitsScanCheckpoint(t *testing.T) {
	ctx := context.Background()
	ethClient := relayermocks.NewEthereumBridgeClient(t)

	// The poller reports scan progress via a checkpoint event even with no deposits.
	ethClient.EXPECT().
		WatchDepositEvents(ctx, uint64(12), mock.Anything).
		RunAndReturn(func(_ context.Context, _ uint64, handler func(*ethereum.DepositEvent) error) error {
			return handler(&ethereum.DepositEvent{BlockNumber: 200, Checkpoint: true})
		})

	source := engine.NewEthereumSource(ethClient, relayer.ChainEthereum, engine.NewNopMetrics())
	eventCh, _ := source.StreamEvents(ctx, "12")

	select {
	case event, ok := <-eventCh:
		if !ok {
			t.Fatal("expected a checkpoint event, channel closed")
		}
		if !event.Checkpoint || event.SourceBlockNumber != 200 {
			t.Fatalf("expected checkpoint at block 200, got %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for scan checkpoint event")
	}
}
