// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"go.uber.org/zap"

	canton "github.com/chainsafe/canton-middleware/pkg/cantonsdk/bridge"
	"github.com/chainsafe/canton-middleware/pkg/ethereum"
	"github.com/chainsafe/canton-middleware/pkg/relayer"
	relayermocks "github.com/chainsafe/canton-middleware/pkg/relayer/engine/mocks"
)

func newEngineConfig() *relayer.Config {
	return &relayer.Config{
		CantonChainID: relayer.ChainCanton,
		EthChainID:    relayer.ChainEthereum,
	}
}

// expectReload makes the store return transfer, as pending, when reconciliation
// re-reads it before a retry.
func expectReload(store *relayermocks.BridgeStore, transfer *relayer.Transfer) {
	transfer.Status = relayer.TransferStatusPending
	store.EXPECT().GetTransfer(mock.Anything, transfer.ID).Return(transfer, nil).Once()
}

func newReconciliationEngine(cfg *relayer.Config, store BridgeStore) *Engine {
	return &Engine{
		config:  cfg,
		store:   store,
		metrics: NewNopMetrics(),
		logger:  zap.NewNop(),
	}
}

func TestEngine_IsReady_InitiallyFalse(t *testing.T) {
	engine := NewEngine(newEngineConfig(), nil, nil, nil, NewNopMetrics(), zap.NewNop())
	if engine.IsReady() {
		t.Fatalf("engine should not be ready initially")
	}
}

func TestEngine_Start_ReturnsLoadOffsetError(t *testing.T) {
	ctx := context.Background()
	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetChainState(mock.Anything, relayer.ChainCanton).Return(nil, errors.New("db down")).Once()

	engine := NewEngine(newEngineConfig(), relayermocks.NewCantonBridge(t), relayermocks.NewEthereumBridgeClient(t), store, NewNopMetrics(), zap.NewNop())
	err := engine.Start(ctx)
	if err == nil || !strings.Contains(err.Error(), "failed to load offsets") {
		t.Fatalf("expected load offsets error, got %v", err)
	}
}

func TestEngine_StartAndStop_WithMockedDependencies(t *testing.T) {
	ctx := context.Background()
	cfg := newEngineConfig()

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetChainState(mock.Anything, relayer.ChainCanton).
		Return(&relayer.ChainState{ChainID: relayer.ChainCanton, Offset: "10"}, nil).Once()
	store.EXPECT().GetChainState(mock.Anything, relayer.ChainEthereum).
		Return(&relayer.ChainState{ChainID: relayer.ChainEthereum, LastBlock: 20}, nil).Once()

	cantonClient := relayermocks.NewCantonBridge(t)
	cantonEvents := make(chan *canton.WithdrawalEvent)
	close(cantonEvents)
	cantonClient.EXPECT().StreamWithdrawalEvents(mock.Anything, "10").Return(cantonEvents).Maybe()
	cantonClient.EXPECT().GetLatestLedgerOffset(mock.Anything).Return(int64(100), nil).Maybe()

	ethClient := relayermocks.NewEthereumBridgeClient(t)
	ethClient.EXPECT().WatchDepositEvents(mock.Anything, uint64(20), mock.Anything).Return(nil).Maybe()
	ethClient.EXPECT().GetLatestBlockNumber(mock.Anything).Return(uint64(20), nil).Maybe()
	ethClient.EXPECT().GetLastScannedBlock().Return(uint64(20)).Maybe()

	engine := NewEngine(cfg, cantonClient, ethClient, store, NewNopMetrics(), zap.NewNop())
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}

	engine.Stop()
	if engine.IsReady() {
		t.Fatalf("engine should not be marked ready immediately")
	}
}

func TestEngine_Start_RestartsCantonProcessorOnUnexpectedStreamClose(t *testing.T) {
	ctx := context.Background()
	cfg := newEngineConfig()

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetChainState(mock.Anything, relayer.ChainCanton).
		Return(&relayer.ChainState{ChainID: relayer.ChainCanton, Offset: "10"}, nil).Once()
	store.EXPECT().GetChainState(mock.Anything, relayer.ChainEthereum).
		Return(&relayer.ChainState{ChainID: relayer.ChainEthereum, LastBlock: 20}, nil).Once()

	cantonClient := relayermocks.NewCantonBridge(t)
	cantonClient.EXPECT().GetLatestLedgerOffset(mock.Anything).Return(int64(100), nil).Maybe()

	secondStream := make(chan *canton.WithdrawalEvent)
	var streamCalls atomic.Int32
	cantonClient.EXPECT().StreamWithdrawalEvents(mock.Anything, "10").
		RunAndReturn(func(_ context.Context, _ string) <-chan *canton.WithdrawalEvent {
			if streamCalls.Add(1) == 1 {
				firstStream := make(chan *canton.WithdrawalEvent)
				close(firstStream)
				return firstStream
			}
			return secondStream
		}).
		Times(2)

	ethClient := relayermocks.NewEthereumBridgeClient(t)
	ethClient.EXPECT().WatchDepositEvents(mock.Anything, uint64(20), mock.Anything).Return(nil).Maybe()
	ethClient.EXPECT().GetLatestBlockNumber(mock.Anything).Return(uint64(20), nil).Maybe()
	ethClient.EXPECT().GetLastScannedBlock().Return(uint64(20)).Maybe()

	engine := NewEngine(cfg, cantonClient, ethClient, store, NewNopMetrics(), zap.NewNop())
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}
	defer engine.Stop()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if streamCalls.Load() >= 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("expected canton stream restart, StreamWithdrawalEvents called %d times", streamCalls.Load())
}

func TestEngine_Start_RestartsEthereumProcessorFromPersistedOffset(t *testing.T) {
	ctx := context.Background()
	cfg := newEngineConfig()

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetChainState(mock.Anything, relayer.ChainCanton).
		Return(&relayer.ChainState{ChainID: relayer.ChainCanton, Offset: "10"}, nil).Once()
	store.EXPECT().GetChainState(mock.Anything, relayer.ChainEthereum).
		Return(&relayer.ChainState{ChainID: relayer.ChainEthereum, LastBlock: 20}, nil).Once()
	// The checkpoint at block 25 is persisted; the deposit at block 30 cannot be recorded.
	store.EXPECT().SetChainState(mock.Anything, relayer.ChainEthereum, uint64(25), "25").Return(nil).Once()
	store.EXPECT().CreateTransfer(mock.Anything, mock.AnythingOfType("*relayer.Transfer")).
		Return(false, errors.New("db down")).Once()

	cantonClient := relayermocks.NewCantonBridge(t)
	cantonClient.EXPECT().GetLatestLedgerOffset(mock.Anything).Return(int64(100), nil).Maybe()
	cantonClient.EXPECT().StreamWithdrawalEvents(mock.Anything, "10").Return(make(chan *canton.WithdrawalEvent)).Maybe()

	firstWatchCanceled := make(chan struct{})
	restartedFrom := make(chan uint64, 1)
	var watchCalls atomic.Int32
	ethClient := relayermocks.NewEthereumBridgeClient(t)
	ethClient.EXPECT().WatchDepositEvents(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, fromBlock uint64, handler func(*ethereum.DepositEvent) error) error {
			if watchCalls.Add(1) == 1 {
				_ = handler(&ethereum.DepositEvent{BlockNumber: 25, Checkpoint: true})
				_ = handler(&ethereum.DepositEvent{BlockNumber: 30, Amount: big.NewInt(1), Nonce: big.NewInt(0)})
				<-ctx.Done()
				close(firstWatchCanceled)
				return ctx.Err()
			}
			restartedFrom <- fromBlock
			<-ctx.Done()
			return ctx.Err()
		})
	ethClient.EXPECT().GetLatestBlockNumber(mock.Anything).Return(uint64(30), nil).Maybe()
	ethClient.EXPECT().GetLastScannedBlock().Return(uint64(25)).Maybe()

	engine := NewEngine(cfg, cantonClient, ethClient, store, NewNopMetrics(), zap.NewNop())
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}
	defer engine.Stop()

	// The processor stops on the unrecorded deposit and cancels its source.
	select {
	case <-firstWatchCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("the stopped processor did not cancel its source")
	}

	// The restart resumes after the last persisted block, so block 30 is scanned again.
	select {
	case from := <-restartedFrom:
		if from != 25 {
			t.Fatalf("restarted from block %d, want 25", from)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ethereum processor was not restarted")
	}
}

func TestEngine_RunReconciliation_CantonPendingQueryError(t *testing.T) {
	ctx := context.Background()
	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return(nil, errors.New("boom")).Once()

	engine := newReconciliationEngine(&relayer.Config{}, store)
	err := engine.runReconciliation(ctx)
	if err == nil || !strings.Contains(err.Error(), "get pending canton transfers") {
		t.Fatalf("expected canton pending query error, got %v", err)
	}
}

func TestEngine_RunReconciliation_EthereumPendingQueryError(t *testing.T) {
	ctx := context.Background()
	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return(nil, errors.New("boom")).Once()

	engine := newReconciliationEngine(&relayer.Config{}, store)
	err := engine.runReconciliation(ctx)
	if err == nil || !strings.Contains(err.Error(), "get pending ethereum transfers") {
		t.Fatalf("expected ethereum pending query error, got %v", err)
	}
}

func TestEngine_RunReconciliation_MaxRetriesMarksFailed(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{}
	cfg.MaxRetries = 2
	cfg.RetryDelay = time.Second

	transfer := &relayer.Transfer{ID: "t1", RetryCount: 2, UpdatedAt: time.Now().Add(-2 * time.Second)}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(
		ctx,
		"t1",
		relayer.TransferStatusFailed,
		(*string)(nil),
		mock.MatchedBy(func(v *string) bool { return v != nil && strings.Contains(*v, "max retries (2) exceeded") }),
	).Return(nil).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = relayermocks.NewDestination(t)
	engine.cantonDest = nil

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_MaxRetriesUpdateErrorIgnored(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{}
	cfg.MaxRetries = 1
	cfg.RetryDelay = time.Second

	transfer := &relayer.Transfer{ID: "t1", RetryCount: 1, UpdatedAt: time.Now().Add(-2 * time.Second)}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(mock.Anything, "t1", relayer.TransferStatusFailed, (*string)(nil), mock.Anything).
		Return(errors.New("db write failed")).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = relayermocks.NewDestination(t)
	engine.cantonDest = nil

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() should ignore update failure, got %v", err)
	}
}

func TestEngine_RunReconciliation_BeforeRetryDelayDoesNothing(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{}
	cfg.MaxRetries = 3
	cfg.RetryDelay = time.Hour

	transfer := &relayer.Transfer{ID: "t1", UpdatedAt: time.Now()}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)

	dest := relayermocks.NewDestination(t)
	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = dest
	engine.cantonDest = nil

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_WithdrawalNotRetriedWithinReceiptWindow(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{}
	cfg.RetryDelay = time.Second

	// Past RetryDelay but still inside the window in which the processor may be
	// waiting for the first release's receipt.
	transfer := &relayer.Transfer{ID: "t1", Direction: relayer.DirectionCantonToEthereum, UpdatedAt: time.Now().Add(-2 * time.Second)}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = relayermocks.NewDestination(t)
	engine.cantonDest = nil

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_RetrySuccessUpdatesCompletedWithHash(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{}
	cfg.RetryDelay = time.Second

	transfer := &relayer.Transfer{
		ID:                "t1",
		Direction:         relayer.DirectionCantonToEthereum,
		SourceChain:       relayer.ChainCanton,
		DestinationChain:  relayer.ChainEthereum,
		SourceTxHash:      "0xsource",
		TokenAddress:      "0xtoken",
		Amount:            "10",
		Sender:            "alice",
		Recipient:         "bob",
		Nonce:             1,
		SourceBlockNumber: 5,
		UpdatedAt:         time.Now().Add(-minWithdrawalRetryDelay - time.Second),
		CreatedAt:         time.Now().Add(-time.Hour),
	}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(
		ctx,
		"t1",
		relayer.TransferStatusCompleted,
		mock.MatchedBy(func(v *string) bool { return v != nil && *v == "0xhash" }),
		(*string)(nil),
	).Return(nil).Once()

	dest := relayermocks.NewDestination(t)
	dest.EXPECT().GetChainID().Return(relayer.ChainEthereum).Maybe()
	dest.EXPECT().SubmitTransfer(ctx, mock.MatchedBy(func(event *relayer.Event) bool {
		return event != nil && event.ID == "t1" && event.SourceChain == relayer.ChainCanton && event.DestinationChain == relayer.ChainEthereum
	})).Return("0xhash", false, nil).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = dest
	engine.cantonDest = nil

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_RetrySuccessUpdateErrorIgnored(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{}
	cfg.RetryDelay = time.Second

	transfer := &relayer.Transfer{ID: "t1", UpdatedAt: time.Now().Add(-minWithdrawalRetryDelay - time.Second), CreatedAt: time.Now().Add(-time.Hour)}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(mock.Anything, "t1", relayer.TransferStatusCompleted, mock.Anything, (*string)(nil)).
		Return(errors.New("db write failed")).Once()

	dest := relayermocks.NewDestination(t)
	dest.EXPECT().GetChainID().Return(relayer.ChainEthereum).Maybe()
	dest.EXPECT().SubmitTransfer(ctx, mock.AnythingOfType("*relayer.Event")).Return("0xhash", false, nil).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = dest
	engine.cantonDest = nil

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() should ignore update failure, got %v", err)
	}
}

func TestEngine_RunReconciliation_RetrySkippedUpdatesCompletedWithoutHash(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{}
	cfg.RetryDelay = time.Second

	transfer := &relayer.Transfer{
		ID:                "t1",
		Direction:         relayer.DirectionEthereumToCanton,
		SourceChain:       relayer.ChainEthereum,
		DestinationChain:  relayer.ChainCanton,
		SourceTxHash:      "0xsource",
		TokenAddress:      "0xtoken",
		Amount:            "10",
		Sender:            "alice",
		Recipient:         "bob",
		Nonce:             1,
		SourceBlockNumber: 5,
		UpdatedAt:         time.Now().Add(-2 * time.Second),
		CreatedAt:         time.Now().Add(-1 * time.Minute),
	}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{transfer}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(ctx, "t1", relayer.TransferStatusCompleted, (*string)(nil), (*string)(nil)).Return(nil).Once()

	dest := relayermocks.NewDestination(t)
	dest.EXPECT().SubmitTransfer(ctx, mock.AnythingOfType("*relayer.Event")).Return("", true, nil).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = nil
	engine.cantonDest = dest

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_RetryFailureIncrementsRetryCount(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{}
	cfg.RetryDelay = time.Second

	transfer := &relayer.Transfer{ID: "t1", UpdatedAt: time.Now().Add(-minWithdrawalRetryDelay - time.Second), CreatedAt: time.Now().Add(-time.Hour)}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().IncrementRetryCount(ctx, "t1").Return(nil).Once()

	dest := relayermocks.NewDestination(t)
	dest.EXPECT().GetChainID().Return(relayer.ChainEthereum).Maybe()
	dest.EXPECT().SubmitTransfer(ctx, mock.AnythingOfType("*relayer.Event")).Return("", false, errors.New("submit failed")).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = dest
	engine.cantonDest = nil

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_RetryFailureIncrementErrorIgnored(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{}
	cfg.RetryDelay = time.Second

	transfer := &relayer.Transfer{ID: "t1", UpdatedAt: time.Now().Add(-minWithdrawalRetryDelay - time.Second), CreatedAt: time.Now().Add(-time.Hour)}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().IncrementRetryCount(ctx, "t1").Return(errors.New("db write failed")).Once()

	dest := relayermocks.NewDestination(t)
	dest.EXPECT().GetChainID().Return(relayer.ChainEthereum).Maybe()
	dest.EXPECT().SubmitTransfer(ctx, mock.AnythingOfType("*relayer.Event")).Return("", false, errors.New("submit failed")).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = dest
	engine.cantonDest = nil

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() should ignore increment failure, got %v", err)
	}
}

func TestEngine_RunReconciliation_NilDestinationIsNoOp(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{}
	cfg.RetryDelay = time.Second

	transfer := &relayer.Transfer{ID: "t1", UpdatedAt: time.Now().Add(-minWithdrawalRetryDelay - time.Second), CreatedAt: time.Now().Add(-time.Hour)}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = nil
	engine.cantonDest = nil

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

const (
	testWithdrawalCID = "00aa"
	testReleaseTx     = "0xrelease"
)

func newCatchUpEngine(t *testing.T) (*Engine, *relayermocks.BridgeStore, *relayermocks.CantonBridge, *relayermocks.EthereumBridgeClient) {
	t.Helper()
	cfg := newEngineConfig()
	cfg.EthTokenContract = "0x2222222222222222222222222222222222222222"
	store := relayermocks.NewBridgeStore(t)
	cantonClient := relayermocks.NewCantonBridge(t)
	ethClient := relayermocks.NewEthereumBridgeClient(t)
	e := newReconciliationEngine(cfg, store)
	e.cantonClient = cantonClient
	e.ethClient = ethClient
	return e, store, cantonClient, ethClient
}

func pendingWithdrawal() *canton.WithdrawalEvent {
	return &canton.WithdrawalEvent{
		ContractID:     testWithdrawalCID,
		EventID:        "42-0",
		EvmDestination: "0x1111111111111111111111111111111111111111",
	}
}

// withdrawalRow is the relayer's transfer row for pendingWithdrawal.
func withdrawalRow(status relayer.TransferStatus, releaseTx *string) *relayer.Transfer {
	return &relayer.Transfer{SourceTxHash: testWithdrawalCID, Status: status, DestinationTxHash: releaseTx}
}

func replayKey(t *testing.T) [32]byte {
	t.Helper()
	key, err := withdrawalReplayKey(testWithdrawalCID)
	if err != nil {
		t.Fatalf("withdrawalReplayKey: %v", err)
	}
	return key
}

func TestEngine_CompleteReleasedWithdrawals_UsesStoredReleaseHash(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, ethClient := newCatchUpEngine(t)
	hash := testReleaseTx

	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil)
	store.EXPECT().GetTransfer(ctx, "42-0").
		Return(withdrawalRow(relayer.TransferStatusCompleted, &hash), nil)
	ethClient.EXPECT().IsWithdrawalProcessed(ctx, replayKey(t)).Return(true, nil)
	cantonClient.EXPECT().CompleteWithdrawal(ctx, canton.CompleteWithdrawalRequest{
		WithdrawalEventCID: testWithdrawalCID, EvmTxHash: hash,
	}).Return(nil).Once()

	e.completeReleasedWithdrawals(ctx)
}

func TestEngine_CompleteReleasedWithdrawals_FindsReleaseHashWhenNotStored(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, ethClient := newCatchUpEngine(t)
	found := common.HexToHash("0xabc")

	// A release found already processed is recorded without a destination hash.
	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil)
	store.EXPECT().GetTransfer(ctx, "42-0").Return(withdrawalRow(relayer.TransferStatusCompleted, nil), nil)
	ethClient.EXPECT().IsWithdrawalProcessed(ctx, replayKey(t)).Return(true, nil)
	ethClient.EXPECT().FindWithdrawalTxHash(ctx,
		common.HexToAddress("0x2222222222222222222222222222222222222222"),
		common.HexToAddress("0x1111111111111111111111111111111111111111"),
		replayKey(t),
	).Return(found, true, nil)
	cantonClient.EXPECT().CompleteWithdrawal(ctx, canton.CompleteWithdrawalRequest{
		WithdrawalEventCID: testWithdrawalCID, EvmTxHash: found.Hex(),
	}).Return(nil).Once()

	e.completeReleasedWithdrawals(ctx)
}

func TestEngine_CompleteReleasedWithdrawals_SkipsInFlightTransfer(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, _ := newCatchUpEngine(t)

	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil)
	store.EXPECT().GetTransfer(ctx, "42-0").Return(withdrawalRow(relayer.TransferStatusPending, nil), nil)

	e.completeReleasedWithdrawals(ctx)
}

func TestEngine_CompleteReleasedWithdrawals_SkipsUnreleased(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, ethClient := newCatchUpEngine(t)

	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil)
	store.EXPECT().GetTransfer(ctx, "42-0").Return(withdrawalRow(relayer.TransferStatusCompleted, nil), nil)
	ethClient.EXPECT().IsWithdrawalProcessed(ctx, replayKey(t)).Return(false, nil)

	e.completeReleasedWithdrawals(ctx)
}

func TestEngine_CompleteReleasedWithdrawals_SkipsWithdrawalWithoutTransfer(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, _ := newCatchUpEngine(t)

	// Not recorded by this relayer: left to scripts/bridge/cleanup-withdrawals.go.
	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil)
	store.EXPECT().GetTransfer(ctx, "42-0").Return(nil, nil)

	e.completeReleasedWithdrawals(ctx)
}

func TestEngine_CompleteReleasedWithdrawals_ReleaseNotFoundIsNotSearchedAgainSoon(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, ethClient := newCatchUpEngine(t)

	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil).Twice()
	store.EXPECT().GetTransfer(ctx, "42-0").Return(withdrawalRow(relayer.TransferStatusCompleted, nil), nil).Once()
	ethClient.EXPECT().IsWithdrawalProcessed(ctx, replayKey(t)).Return(true, nil).Once()
	// The second run is deferred: nothing is read or searched again.
	ethClient.EXPECT().FindWithdrawalTxHash(ctx, mock.Anything, mock.Anything, replayKey(t)).
		Return(common.Hash{}, false, nil).Once()

	e.completeReleasedWithdrawals(ctx)
	e.completeReleasedWithdrawals(ctx)
}

func TestEngine_CompleteReleasedWithdrawals_LookupErrorIsDeferred(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, ethClient := newCatchUpEngine(t)

	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil).Twice()
	store.EXPECT().GetTransfer(ctx, "42-0").Return(withdrawalRow(relayer.TransferStatusCompleted, nil), nil).Once()
	ethClient.EXPECT().IsWithdrawalProcessed(ctx, replayKey(t)).Return(true, nil).Once()
	// The provider rejects the log search; the next run must not repeat it.
	ethClient.EXPECT().FindWithdrawalTxHash(ctx, mock.Anything, mock.Anything, replayKey(t)).
		Return(common.Hash{}, false, errors.New("429 too many requests")).Once()

	e.completeReleasedWithdrawals(ctx)
	e.completeReleasedWithdrawals(ctx)
}

func TestEngine_CompleteReleasedWithdrawals_FailedCompletionIsDeferred(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, ethClient := newCatchUpEngine(t)
	hash := testReleaseTx

	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil).Twice()
	store.EXPECT().GetTransfer(ctx, "42-0").Return(withdrawalRow(relayer.TransferStatusCompleted, &hash), nil).Once()
	ethClient.EXPECT().IsWithdrawalProcessed(ctx, replayKey(t)).Return(true, nil).Once()
	// The ledger rejects the completion; the next run must not submit it again.
	cantonClient.EXPECT().CompleteWithdrawal(ctx, mock.Anything).Return(errors.New("ledger rejected")).Once()

	e.completeReleasedWithdrawals(ctx)
	e.completeReleasedWithdrawals(ctx)
}

func TestEngine_CompleteReleasedWithdrawals_SkipsRowOfAnotherContract(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, _ := newCatchUpEngine(t)

	// The row has this event ID but records a different WithdrawalEvent contract.
	row := withdrawalRow(relayer.TransferStatusCompleted, nil)
	row.SourceTxHash = "00bb"
	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil)
	store.EXPECT().GetTransfer(ctx, "42-0").Return(row, nil)

	e.completeReleasedWithdrawals(ctx)
}

func pendingReleaseTransfer() *relayer.Transfer {
	release := "0x00000000000000000000000000000000000000000000000000000000000000aa"
	return &relayer.Transfer{
		ID:                "t1",
		Direction:         relayer.DirectionCantonToEthereum,
		DestinationTxHash: &release,
		UpdatedAt:         time.Now().Add(-minWithdrawalRetryDelay - time.Second),
		CreatedAt:         time.Now().Add(-time.Hour),
	}
}

func TestEngine_RunReconciliation_DoesNotResendPendingRelease(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{MaxRetries: 5, RetryDelay: time.Second}
	transfer := pendingReleaseTransfer()

	// The listed copy predates the release: only the reloaded row carries its hash.
	stale := *transfer
	stale.DestinationTxHash = nil

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{&stale}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)

	ethClient := relayermocks.NewEthereumBridgeClient(t)
	ethClient.EXPECT().IsTransactionPending(ctx, common.HexToHash(*transfer.DestinationTxHash)).Return(true, nil).Once()

	// No SubmitTransfer and no IncrementRetryCount: the strict mocks fail on either.
	engine := newReconciliationEngine(cfg, store)
	engine.ethClient = ethClient
	engine.ethDest = relayermocks.NewDestination(t)

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_MinedReleaseCompletesWithStoredHash(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{MaxRetries: 5, RetryDelay: time.Second}
	transfer := pendingReleaseTransfer()

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(ctx, "t1", relayer.TransferStatusCompleted, transfer.DestinationTxHash, (*string)(nil)).
		Return(nil).Once()

	ethClient := relayermocks.NewEthereumBridgeClient(t)
	ethClient.EXPECT().IsTransactionPending(ctx, common.HexToHash(*transfer.DestinationTxHash)).Return(false, nil).Once()
	ethClient.EXPECT().IsTransactionSuccessful(ctx, common.HexToHash(*transfer.DestinationTxHash)).Return(true, nil).Once()

	dest := relayermocks.NewDestination(t)
	dest.EXPECT().SubmitTransfer(ctx, mock.AnythingOfType("*relayer.Event")).Return("", true, nil).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethClient = ethClient
	engine.ethDest = dest

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_UnconfirmedReleaseHashIsNotKept(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{MaxRetries: 5, RetryDelay: time.Second}
	transfer := pendingReleaseTransfer()

	// The withdrawal is released, but not by the recorded transaction: an earlier
	// broadcast was mined instead. The recorded hash must not be stored as the release.
	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(ctx, "t1", relayer.TransferStatusCompleted, (*string)(nil), (*string)(nil)).
		Return(nil).Once()

	ethClient := relayermocks.NewEthereumBridgeClient(t)
	ethClient.EXPECT().IsTransactionPending(ctx, common.HexToHash(*transfer.DestinationTxHash)).Return(false, nil).Once()
	ethClient.EXPECT().IsTransactionSuccessful(ctx, common.HexToHash(*transfer.DestinationTxHash)).Return(false, nil).Once()

	dest := relayermocks.NewDestination(t)
	dest.EXPECT().SubmitTransfer(ctx, mock.AnythingOfType("*relayer.Event")).Return("", true, nil).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethClient = ethClient
	engine.ethDest = dest

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_SkipsTransferNoLongerPending(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{MaxRetries: 5, RetryDelay: time.Second}
	listed := pendingReleaseTransfer()

	// The processor completed the transfer after the pending list was loaded.
	completed := *listed
	completed.Status = relayer.TransferStatusCompleted

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{listed}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	store.EXPECT().GetTransfer(ctx, "t1").Return(&completed, nil).Once()

	// No pending check, submission or status write: the strict mocks fail on any.
	engine := newReconciliationEngine(cfg, store)
	engine.ethClient = relayermocks.NewEthereumBridgeClient(t)
	engine.ethDest = relayermocks.NewDestination(t)

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_RetryTimeoutRecordsReleaseWithoutCountingFailure(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{MaxRetries: 5, RetryDelay: time.Second}
	transfer := &relayer.Transfer{
		ID:        "t1",
		Direction: relayer.DirectionCantonToEthereum,
		UpdatedAt: time.Now().Add(-minWithdrawalRetryDelay - time.Second),
		CreatedAt: time.Now().Add(-time.Hour),
	}

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(
		mock.Anything,
		"t1",
		relayer.TransferStatusPending,
		mock.MatchedBy(func(v *string) bool { return v != nil && *v == testReleaseTx }),
		mock.Anything,
	).Return(nil).Once()

	dest := relayermocks.NewDestination(t)
	dest.EXPECT().GetChainID().Return(relayer.ChainEthereum).Maybe()
	dest.EXPECT().SubmitTransfer(ctx, mock.AnythingOfType("*relayer.Event")).
		Return(testReleaseTx, false, errors.New("release not mined yet")).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = dest

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_CompleteReleasedWithdrawals_RecoversFailedTransferWhoseReleaseMined(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, ethClient := newCatchUpEngine(t)
	release := common.HexToHash("0xabc")

	// Retries were exhausted while the release sat in the mempool; it mined later.
	// A failed row keeps no hash, so the release is found from the bridge's logs.
	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil)
	store.EXPECT().GetTransfer(ctx, "42-0").Return(withdrawalRow(relayer.TransferStatusFailed, nil), nil)
	ethClient.EXPECT().IsWithdrawalProcessed(ctx, replayKey(t)).Return(true, nil)
	ethClient.EXPECT().FindWithdrawalTxHash(ctx, mock.Anything, mock.Anything, replayKey(t)).Return(release, true, nil)
	store.EXPECT().UpdateTransferStatus(ctx, "42-0", relayer.TransferStatusCompleted,
		mock.MatchedBy(func(v *string) bool { return v != nil && *v == release.Hex() }), (*string)(nil)).
		Return(nil).Once()
	cantonClient.EXPECT().CompleteWithdrawal(ctx, canton.CompleteWithdrawalRequest{
		WithdrawalEventCID: testWithdrawalCID, EvmTxHash: release.Hex(),
	}).Return(nil).Once()

	e.completeReleasedWithdrawals(ctx)
}

func TestEngine_CompleteReleasedWithdrawals_LeavesFailedTransferWithoutRelease(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, ethClient := newCatchUpEngine(t)

	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil)
	store.EXPECT().GetTransfer(ctx, "42-0").Return(withdrawalRow(relayer.TransferStatusFailed, nil), nil)
	ethClient.EXPECT().IsWithdrawalProcessed(ctx, replayKey(t)).Return(false, nil)

	e.completeReleasedWithdrawals(ctx)
}

func TestEngine_CompleteReleasedWithdrawals_WarnsOnceForCompletedWithoutRelease(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, ethClient := newCatchUpEngine(t)

	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return([]*canton.WithdrawalEvent{pendingWithdrawal()}, nil).Twice()
	store.EXPECT().GetTransfer(ctx, "42-0").Return(withdrawalRow(relayer.TransferStatusCompleted, nil), nil).Twice()
	ethClient.EXPECT().IsWithdrawalProcessed(ctx, replayKey(t)).Return(false, nil).Twice()

	e.completeReleasedWithdrawals(ctx)
	e.completeReleasedWithdrawals(ctx)

	if _, warned := e.unreleasedWarned[testWithdrawalCID]; !warned || len(e.unreleasedWarned) != 1 {
		t.Fatalf("expected one recorded warning, got %v", e.unreleasedWarned)
	}
}

func TestEngine_RunReconciliation_RunsWithdrawalCatchUp(t *testing.T) {
	ctx := context.Background()
	e, store, cantonClient, _ := newCatchUpEngine(t)
	e.config.RetryDelay = time.Second

	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	cantonClient.EXPECT().ListPendingWithdrawals(ctx).Return(nil, nil).Once()

	if err := e.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_PausedBridgeIsWaitedForNotCounted(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{MaxRetries: 5, RetryDelay: time.Second}
	transfer := &relayer.Transfer{
		ID:        "t1",
		Direction: relayer.DirectionCantonToEthereum,
		UpdatedAt: time.Now().Add(-minWithdrawalRetryDelay - time.Second),
		CreatedAt: time.Now().Add(-time.Hour),
	}

	// Nothing was sent while the bridge is paused: the transfer stays pending
	// with no hash, and IncrementRetryCount is not called.
	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(
		mock.Anything,
		"t1",
		relayer.TransferStatusPending,
		(*string)(nil),
		mock.MatchedBy(func(v *string) bool { return v != nil && strings.Contains(*v, "bridge paused") }),
	).Return(nil).Once()

	dest := relayermocks.NewDestination(t)
	dest.EXPECT().GetChainID().Return(relayer.ChainEthereum).Maybe()
	dest.EXPECT().SubmitTransfer(ctx, mock.AnythingOfType("*relayer.Event")).
		Return("", false, ethereum.ErrBridgePaused).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = dest

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_WouldRevertCountsTowardsMaxRetries(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{MaxRetries: 5, RetryDelay: time.Second}
	transfer := &relayer.Transfer{
		ID:        "t1",
		Direction: relayer.DirectionCantonToEthereum,
		UpdatedAt: time.Now().Add(-minWithdrawalRetryDelay - time.Second),
		CreatedAt: time.Now().Add(-time.Hour),
	}

	// A revert that is not a pause (unsupported token, amount limits) will not
	// pass on a retry, so it uses up the retry budget and ends as failed.
	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{transfer}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().IncrementRetryCount(ctx, "t1").Return(nil).Once()

	dest := relayermocks.NewDestination(t)
	dest.EXPECT().GetChainID().Return(relayer.ChainEthereum).Maybe()
	dest.EXPECT().SubmitTransfer(ctx, mock.AnythingOfType("*relayer.Event")).
		Return("", false, ethereum.ErrReleaseWouldRevert).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.ethDest = dest

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func exhaustedDeposit() *relayer.Transfer {
	return &relayer.Transfer{
		ID:           "t1",
		Direction:    relayer.DirectionEthereumToCanton,
		SourceTxHash: "0xdeposit",
		RetryCount:   2,
		UpdatedAt:    time.Now().Add(-2 * time.Second),
	}
}

func TestEngine_RunReconciliation_MintedDepositIsCompletedNotFailed(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{MaxRetries: 2, RetryDelay: time.Second}
	transfer := exhaustedDeposit()

	// The last retry's mint committed although the client saw an error.
	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{transfer}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(ctx, "t1", relayer.TransferStatusCompleted, (*string)(nil), (*string)(nil)).Return(nil).Once()

	cantonClient := relayermocks.NewCantonBridge(t)
	cantonClient.EXPECT().GetDepositState(ctx, "0xdeposit").Return(&canton.DepositState{Minted: true}, nil).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.cantonClient = cantonClient
	engine.cantonDest = relayermocks.NewDestination(t)

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_UnmintedDepositIsMarkedFailed(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{MaxRetries: 2, RetryDelay: time.Second}
	transfer := exhaustedDeposit()

	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{transfer}, nil).Once()
	expectReload(store, transfer)
	store.EXPECT().UpdateTransferStatus(ctx, "t1", relayer.TransferStatusFailed, (*string)(nil), mock.Anything).Return(nil).Once()

	cantonClient := relayermocks.NewCantonBridge(t)
	cantonClient.EXPECT().GetDepositState(ctx, "0xdeposit").Return(&canton.DepositState{}, nil).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.cantonClient = cantonClient
	engine.cantonDest = relayermocks.NewDestination(t)

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}

func TestEngine_RunReconciliation_DepositStateErrorDefersFailure(t *testing.T) {
	ctx := context.Background()
	cfg := &relayer.Config{MaxRetries: 2, RetryDelay: time.Second}
	transfer := exhaustedDeposit()

	// The outcome is unknown, so nothing is written: the strict store mock fails on a status update.
	store := relayermocks.NewBridgeStore(t)
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum).Return([]*relayer.Transfer{}, nil).Once()
	store.EXPECT().GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton).Return([]*relayer.Transfer{transfer}, nil).Once()
	expectReload(store, transfer)

	cantonClient := relayermocks.NewCantonBridge(t)
	cantonClient.EXPECT().GetDepositState(ctx, "0xdeposit").Return(nil, errors.New("ledger unavailable")).Once()

	engine := newReconciliationEngine(cfg, store)
	engine.cantonClient = cantonClient
	engine.cantonDest = relayermocks.NewDestination(t)

	if err := engine.runReconciliation(ctx); err != nil {
		t.Fatalf("runReconciliation() failed: %v", err)
	}
}
