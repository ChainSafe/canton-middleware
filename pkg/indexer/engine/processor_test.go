// SPDX-License-Identifier: Apache-2.0

package engine_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/chainsafe/canton-middleware/pkg/indexer/engine"
	"github.com/chainsafe/canton-middleware/pkg/indexer/engine/mocks"

	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/streaming"
	"github.com/chainsafe/canton-middleware/pkg/indexer"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const (
	testInstrumentID    = "DEMO"
	testInstrumentAdmin = "issuer-party::abc123"
	testIssuer          = "issuer-party::abc123"
	testAmount          = "100.000000000000000000"
	testRecipient       = "recipient-party::def456"
	testSender          = "sender-party::ghi789"
	testContractID      = "contract-id-1"
)

// ---------------------------------------------------------------------------
// Builders
// ---------------------------------------------------------------------------

func mintEvent() *indexer.ParsedEvent {
	r := testRecipient
	return &indexer.ParsedEvent{
		EventType:       indexer.EventMint,
		InstrumentID:    testInstrumentID,
		InstrumentAdmin: testInstrumentAdmin,
		Issuer:          testIssuer,
		Amount:          testAmount,
		ToPartyID:       &r,
		ContractID:      testContractID,
		LedgerOffset:    1,
		EffectiveTime:   time.Unix(1_700_000_000, 0),
	}
}

func burnEvent() *indexer.ParsedEvent {
	s := testSender
	return &indexer.ParsedEvent{
		EventType:       indexer.EventBurn,
		InstrumentID:    testInstrumentID,
		InstrumentAdmin: testInstrumentAdmin,
		Issuer:          testIssuer,
		Amount:          testAmount,
		FromPartyID:     &s,
		ContractID:      testContractID,
		LedgerOffset:    2,
		EffectiveTime:   time.Unix(1_700_000_000, 0),
	}
}

func transferEvent() *indexer.ParsedEvent {
	s := testSender
	r := testRecipient
	return &indexer.ParsedEvent{
		EventType:       indexer.EventTransfer,
		InstrumentID:    testInstrumentID,
		InstrumentAdmin: testInstrumentAdmin,
		Issuer:          testIssuer,
		Amount:          testAmount,
		FromPartyID:     &s,
		ToPartyID:       &r,
		ContractID:      testContractID,
		LedgerOffset:    3,
		EffectiveTime:   time.Unix(1_700_000_000, 0),
	}
}

func makeBatch(offset int64, events ...*indexer.ParsedEvent) *streaming.Batch[any] {
	items := make([]any, len(events))
	for i, e := range events {
		items[i] = e
	}
	return &streaming.Batch[any]{
		Offset:   offset,
		UpdateID: "update-" + string(rune('0'+offset)),
		Items:    items,
	}
}

func makeOfferBatch(offset int64, offers ...*indexer.Transfer) *streaming.Batch[any] {
	items := make([]any, len(offers))
	for i, o := range offers {
		items[i] = o
	}
	return &streaming.Batch[any]{
		Offset:   offset,
		UpdateID: "update-" + string(rune('0'+offset)),
		Items:    items,
	}
}

func makeHoldingBatch(offset int64, holdings ...*indexer.HoldingChange) *streaming.Batch[any] {
	items := make([]any, len(holdings))
	for i, h := range holdings {
		items[i] = h
	}
	return &streaming.Batch[any]{
		Offset:   offset,
		UpdateID: "update-" + string(rune('0'+offset)),
		Items:    items,
	}
}

func pendingOffer() *indexer.Transfer {
	return &indexer.Transfer{
		ContractID:      "offer-contract-1",
		Kind:            indexer.TransferKindOffer,
		Status:          indexer.TransferStatusPending,
		Archived:        false,
		ToPartyID:       testRecipient,
		FromPartyID:     testSender,
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Amount:          testAmount,
		LedgerOffset:    10,
		CreatedAt:       time.Unix(1_700_000_000, 0),
	}
}

func feedCh(batches ...*streaming.Batch[any]) <-chan *streaming.Batch[any] {
	ch := make(chan *streaming.Batch[any], len(batches))
	for _, b := range batches {
		ch <- b
	}
	close(ch)
	return ch
}

func setupRunInTx(store *mocks.Store) {
	store.EXPECT().RunInTx(mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, fn func(context.Context, engine.Store) error) error {
			return fn(ctx, store)
		})
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

func TestProcessor_Run_LoadOffsetError(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	loadErr := errors.New("db down")

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), loadErr)

	err := engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, loadErr)
}

func TestProcessor_Run_StreamClosed_ReturnsNil(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(5), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(5))
	fetcher.EXPECT().Events().Return(feedCh())

	assert.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_ContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)

	ch := make(chan *streaming.Batch[any])

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return((<-chan *streaming.Batch[any])(ch))

	done := make(chan error, 1)
	go func() { done <- engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(ctx) }()

	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

// ---------------------------------------------------------------------------
// Event-type store call verification
// (also implicitly tests tokenFromEvent / supplyDeltaFromEvent / balanceUpdatesFromEvent)
// ---------------------------------------------------------------------------

func TestProcessor_Run_MintBatch(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	ev := mintEvent()

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeBatch(1, ev)))

	setupRunInTx(store)
	store.EXPECT().InsertEvent(mock.Anything, ev).Return(true, nil)
	store.EXPECT().UpsertToken(mock.Anything, &indexer.Token{
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Issuer:          testIssuer,
		FirstSeenOffset: 1,
		FirstSeenAt:     time.Unix(1_700_000_000, 0),
	}).Return(nil)
	store.EXPECT().ApplySupplyDelta(mock.Anything, testInstrumentAdmin, testInstrumentID, testAmount).Return(nil)
	store.EXPECT().ApplyBalanceDelta(mock.Anything, testRecipient, testInstrumentAdmin, testInstrumentID, testAmount).Return(nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(1)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_BurnBatch(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	ev := burnEvent()

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeBatch(2, ev)))

	setupRunInTx(store)
	store.EXPECT().InsertEvent(mock.Anything, ev).Return(true, nil)
	store.EXPECT().UpsertToken(mock.Anything, &indexer.Token{
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Issuer:          testIssuer,
		FirstSeenOffset: 2,
		FirstSeenAt:     time.Unix(1_700_000_000, 0),
	}).Return(nil)
	store.EXPECT().ApplySupplyDelta(mock.Anything, testInstrumentAdmin, testInstrumentID, "-"+testAmount).Return(nil)
	store.EXPECT().ApplyBalanceDelta(mock.Anything, testSender, testInstrumentAdmin, testInstrumentID, "-"+testAmount).Return(nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(2)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_TransferBatch(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	ev := transferEvent()

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeBatch(3, ev)))

	setupRunInTx(store)
	store.EXPECT().InsertEvent(mock.Anything, ev).Return(true, nil)
	store.EXPECT().UpsertToken(mock.Anything, &indexer.Token{
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Issuer:          testIssuer,
		FirstSeenOffset: 3,
		FirstSeenAt:     time.Unix(1_700_000_000, 0),
	}).Return(nil)
	// Transfer: no ApplySupplyDelta.
	store.EXPECT().ApplyBalanceDelta(mock.Anything, testSender, testInstrumentAdmin, testInstrumentID, "-"+testAmount).Return(nil)
	store.EXPECT().ApplyBalanceDelta(mock.Anything, testRecipient, testInstrumentAdmin, testInstrumentID, testAmount).Return(nil)
	store.EXPECT().InsertTransfer(mock.Anything, mock.MatchedBy(func(t *indexer.Transfer) bool {
		return t.ContractID == ev.ContractID &&
			t.Kind == indexer.TransferKindDirect &&
			t.Status == indexer.TransferStatusCompleted &&
			t.FromPartyID == testSender && t.ToPartyID == testRecipient &&
			t.Amount == testAmount
	})).Return(nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(3)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

// TestProcessor_Run_Transfer_CrossParticipantSender verifies that when the sender's
// ApplyBalanceDelta returns ErrNegativeBalance (their mint history lives on another
// participant and was never delivered to this one), the processor skips the sender
// deduction, still applies the receiver credit, and commits the offset.
func TestProcessor_Run_Transfer_CrossParticipantSender(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	ev := transferEvent()

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeBatch(3, ev)))

	setupRunInTx(store)
	store.EXPECT().InsertEvent(mock.Anything, ev).Return(true, nil)
	store.EXPECT().UpsertToken(mock.Anything, &indexer.Token{
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Issuer:          testIssuer,
		FirstSeenOffset: 3,
		FirstSeenAt:     time.Unix(1_700_000_000, 0),
	}).Return(nil)
	// Sender delta returns ErrNegativeBalance — simulates a P2-only party with no local mint history.
	store.EXPECT().ApplyBalanceDelta(mock.Anything, testSender, testInstrumentAdmin, testInstrumentID, "-"+testAmount).
		Return(fmt.Errorf("%w for party %s: current=0 delta=-%s", engine.ErrNegativeBalance, testSender, testAmount))
	// Receiver credit must still be applied despite the sender error being skipped.
	store.EXPECT().ApplyBalanceDelta(mock.Anything, testRecipient, testInstrumentAdmin, testInstrumentID, testAmount).Return(nil)
	store.EXPECT().InsertTransfer(mock.Anything, mock.MatchedBy(func(t *indexer.Transfer) bool {
		return t.ContractID == ev.ContractID && t.Kind == indexer.TransferKindDirect
	})).Return(nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(3)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_EmptyBatch_AdvancesOffset(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(9), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(9))
	fetcher.EXPECT().Events().Return(feedCh(makeBatch(10)))

	setupRunInTx(store)
	store.EXPECT().SaveOffset(mock.Anything, int64(10)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_DuplicateEvent_SkipsDerivedStateButAdvancesOffset(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	ev := mintEvent()

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(4), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(4))
	fetcher.EXPECT().Events().Return(feedCh(makeBatch(5, ev)))

	setupRunInTx(store)
	store.EXPECT().InsertEvent(mock.Anything, ev).Return(false, nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(5)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

// ---------------------------------------------------------------------------
// Retry behavior
// ---------------------------------------------------------------------------

func TestProcessor_Run_StoreError_Retries(t *testing.T) {
	engine.SetRetryBaseDelay(t, time.Millisecond)

	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeBatch(1)))

	store.EXPECT().RunInTx(mock.Anything, mock.Anything).
		Return(errors.New("transient error")).Once()
	store.EXPECT().RunInTx(mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, fn func(context.Context, engine.Store) error) error {
			return fn(ctx, store)
		}).Once()
	store.EXPECT().SaveOffset(mock.Anything, int64(1)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_ContextCanceledDuringRetry(t *testing.T) {
	engine.SetRetryBaseDelay(t, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeBatch(1)))

	store.EXPECT().RunInTx(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ func(context.Context, engine.Store) error) error {
			cancel()
			return errors.New("persistent error")
		})

	err := engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(ctx)
	assert.ErrorIs(t, err, context.Canceled)
}

// ---------------------------------------------------------------------------
// PendingOffer handling
// ---------------------------------------------------------------------------

func TestProcessor_Run_PendingOfferCreated_Inserted(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	offer := pendingOffer()

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeOfferBatch(10, offer)))

	setupRunInTx(store)
	store.EXPECT().InsertTransfer(mock.Anything, offer).Return(nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(10)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_OfferArchived_FinalizesTransfer(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	// Archive event carries only the contract id and the terminal status the decoder
	// derived from the archiving choice; the existing row is finalized by id.
	archived := &indexer.Transfer{ContractID: "offer-contract-1", Kind: indexer.TransferKindOffer, Status: indexer.TransferStatusCompleted, Archived: true, LedgerOffset: 11, CreatedAt: time.Unix(1_700_000_500, 0)}

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeOfferBatch(11, archived)))

	setupRunInTx(store)
	store.EXPECT().FinalizeTransfer(mock.Anything, archived.ContractID, indexer.TransferStatusCompleted).Return(nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(11)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_OfferWithdrawn_CancelsTransfer(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	// A withdraw/reject archive decodes with Status "canceled"; the processor must
	// finalize the row with that status rather than blanket-completing it.
	canceled := &indexer.Transfer{ContractID: "offer-contract-2", Kind: indexer.TransferKindOffer, Status: indexer.TransferStatusCanceled, Archived: true, LedgerOffset: 12, CreatedAt: time.Unix(1_700_000_600, 0)}

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeOfferBatch(12, canceled)))

	setupRunInTx(store)
	store.EXPECT().FinalizeTransfer(mock.Anything, canceled.ContractID, indexer.TransferStatusCanceled).Return(nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(12)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_LockedHoldingCreated_SkippedFromBalance(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	// A locked holding is escrowed by an outstanding offer; it must not be stored or
	// counted toward balances (so the sender's balance reflects the offered amount as
	// already deducted from offer creation).
	locked := &indexer.HoldingChange{
		ContractID:      "holding-locked-1",
		Owner:           testSender,
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Amount:          testAmount,
		LedgerOffset:    12,
		Locked:          true,
	}

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeHoldingBatch(12, locked)))

	setupRunInTx(store)
	// No InsertHolding / ApplyBalanceDelta expected: the strict mock fails if either
	// is called. Only the offset advances.
	store.EXPECT().SaveOffset(mock.Anything, int64(12)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_UnlockedHoldingCreated_Tracked(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	// An unlocked (spendable) holding is stored and credited to the owner's balance.
	h := &indexer.HoldingChange{
		ContractID:      "holding-1",
		Owner:           testRecipient,
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Amount:          testAmount,
		LedgerOffset:    13,
		Locked:          false,
	}

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeHoldingBatch(13, h)))

	setupRunInTx(store)
	store.EXPECT().InsertHolding(mock.Anything, h).Return(true, nil)
	store.EXPECT().ApplyBalanceDelta(mock.Anything, testRecipient, testInstrumentAdmin, testInstrumentID, testAmount).Return(nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(13)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_ReplayedHoldingCreated_BalanceNotCountedAgain(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	h := &indexer.HoldingChange{
		ContractID:      "holding-1",
		Owner:           testRecipient,
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Amount:          testAmount,
		LedgerOffset:    13,
	}

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeHoldingBatch(13, h)))

	setupRunInTx(store)
	// The row already exists, so no ApplyBalanceDelta: the strict mock fails on one.
	store.EXPECT().InsertHolding(mock.Anything, h).Return(false, nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(13)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_RegistryHoldingArchived_DecrementsBalance(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	archived := &indexer.HoldingChange{ContractID: "holding-1", IsArchived: true, LedgerOffset: 14}
	stored := indexer.HoldingChange{
		ContractID:      "holding-1",
		Owner:           testRecipient,
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Amount:          testAmount,
	}

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeHoldingBatch(14, archived)))

	setupRunInTx(store)
	store.EXPECT().TakeHolding(mock.Anything, "holding-1").Return(stored, true, nil)
	store.EXPECT().ApplyBalanceDelta(mock.Anything, testRecipient, testInstrumentAdmin, testInstrumentID, "-"+testAmount).Return(nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(14)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func cip56Holding() *indexer.HoldingChange {
	return &indexer.HoldingChange{
		Kind:            indexer.HoldingKindCIP56,
		ContractID:      "cip56-holding-1",
		Owner:           testRecipient,
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Amount:          testAmount,
		LedgerOffset:    15,
	}
}

// The strict store mock fails these tests if a CIP-56 holding ever reaches
// ApplyBalanceDelta: CIP-56 balances come from TokenTransferEvents only.
func TestProcessor_Run_CIP56HoldingCreated_StoredWithoutBalanceChange(t *testing.T) {
	for _, locked := range []bool{false, true} {
		store := mocks.NewStore(t)
		fetcher := mocks.NewEventFetcher(t)
		h := cip56Holding()
		h.Locked = locked

		store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
		fetcher.EXPECT().Start(mock.Anything, int64(0))
		fetcher.EXPECT().Events().Return(feedCh(makeHoldingBatch(15, h)))

		setupRunInTx(store)
		store.EXPECT().InsertHolding(mock.Anything, h).Return(true, nil)
		store.EXPECT().SaveOffset(mock.Anything, int64(15)).Return(nil)

		require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
	}
}

func TestProcessor_Run_CIP56HoldingArchived_RemovedWithoutBalanceChange(t *testing.T) {
	for _, found := range []bool{true, false} {
		store := mocks.NewStore(t)
		fetcher := mocks.NewEventFetcher(t)
		archived := &indexer.HoldingChange{
			Kind: indexer.HoldingKindCIP56, ContractID: "cip56-holding-1", IsArchived: true, LedgerOffset: 16,
		}
		var stored indexer.HoldingChange
		if found {
			stored = *cip56Holding()
		}

		store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
		fetcher.EXPECT().Start(mock.Anything, int64(0))
		fetcher.EXPECT().Events().Return(feedCh(makeHoldingBatch(16, archived)))

		setupRunInTx(store)
		store.EXPECT().TakeHolding(mock.Anything, "cip56-holding-1").Return(stored, found, nil)
		store.EXPECT().SaveOffset(mock.Anything, int64(16)).Return(nil)

		require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
	}
}

func TestProcessor_Run_CIP56HoldingWithoutInstrument_Skipped(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	h := cip56Holding()
	h.InstrumentAdmin, h.InstrumentID = "", ""

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(makeHoldingBatch(15, h)))

	setupRunInTx(store)
	store.EXPECT().SaveOffset(mock.Anything, int64(15)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

// A mint arrives as one transaction holding both the new CIP56Holding and its
// TokenTransferEvent. The amount must reach the balance once.
func TestProcessor_Run_CIP56Mint_BalanceCountedOnce(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	h := cip56Holding()
	ev := mintEvent()

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(&streaming.Batch[any]{Offset: 17, UpdateID: "update-mint", Items: []any{h, ev}}))

	setupRunInTx(store)
	store.EXPECT().InsertHolding(mock.Anything, h).Return(true, nil).Once()
	store.EXPECT().InsertEvent(mock.Anything, ev).Return(true, nil)
	store.EXPECT().UpsertToken(mock.Anything, mock.Anything).Return(nil)
	store.EXPECT().ApplySupplyDelta(mock.Anything, testInstrumentAdmin, testInstrumentID, testAmount).Return(nil)
	store.EXPECT().ApplyBalanceDelta(mock.Anything, testRecipient, testInstrumentAdmin, testInstrumentID, testAmount).Return(nil).Once()
	store.EXPECT().SaveOffset(mock.Anything, int64(17)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}

func TestProcessor_Run_MixedBatch_ParsedEventAndOffer(t *testing.T) {
	store := mocks.NewStore(t)
	fetcher := mocks.NewEventFetcher(t)
	ev := mintEvent()
	offer := pendingOffer()

	mixed := &streaming.Batch[any]{
		Offset:   20,
		UpdateID: "update-mixed",
		Items:    []any{ev, offer},
	}

	store.EXPECT().LatestOffset(mock.Anything).Return(int64(0), nil)
	fetcher.EXPECT().Start(mock.Anything, int64(0))
	fetcher.EXPECT().Events().Return(feedCh(mixed))

	setupRunInTx(store)
	store.EXPECT().InsertEvent(mock.Anything, ev).Return(true, nil)
	store.EXPECT().UpsertToken(mock.Anything, &indexer.Token{
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Issuer:          testIssuer,
		FirstSeenOffset: 1,
		FirstSeenAt:     time.Unix(1_700_000_000, 0),
	}).Return(nil)
	store.EXPECT().ApplySupplyDelta(mock.Anything, testInstrumentAdmin, testInstrumentID, testAmount).Return(nil)
	store.EXPECT().ApplyBalanceDelta(mock.Anything, testRecipient, testInstrumentAdmin, testInstrumentID, testAmount).Return(nil)
	store.EXPECT().InsertTransfer(mock.Anything, offer).Return(nil)
	store.EXPECT().SaveOffset(mock.Anything, int64(20)).Return(nil)

	require.NoError(t, engine.NewProcessor(fetcher, store, engine.NewNopMetrics(), zap.NewNop()).Run(context.Background()))
}
