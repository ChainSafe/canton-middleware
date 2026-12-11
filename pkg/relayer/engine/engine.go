// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/ethereum/go-ethereum/common"

	canton "github.com/chainsafe/canton-middleware/pkg/cantonsdk/bridge"
	"github.com/chainsafe/canton-middleware/pkg/ethereum"
	"github.com/chainsafe/canton-middleware/pkg/relayer"
)

// stuckTransferThreshold is the age beyond which a pending transfer is considered stuck
// and eligible for retry during reconciliation.
const stuckTransferThreshold = 15 * time.Minute

// completionRetryInterval is how long completeReleasedWithdrawals waits before
// trying again a withdrawal it could not complete. A random share of half the
// interval is added so deferred withdrawals do not all come due together.
const completionRetryInterval = time.Hour

// minWithdrawalRetryDelay keeps reconciliation from retrying a Canton→Ethereum
// transfer while its first release may still be waiting for a receipt, which
// would submit a duplicate release.
const minWithdrawalRetryDelay = ethereum.WithdrawalReceiptTimeout + time.Minute

const (
	processorRestartInitialBackoff = 1 * time.Second
	processorRestartMaxBackoff     = 30 * time.Second
)

// EthereumBridgeClient defines the interface for Ethereum interactions.
//
//go:generate mockery --name EthereumBridgeClient --output mocks --outpkg mocks --filename mock_ethereum_bridge_client.go --with-expecter
type EthereumBridgeClient interface {
	GetLatestBlockNumber(ctx context.Context) (uint64, error)
	WithdrawFromCanton(
		ctx context.Context,
		token common.Address,
		recipient common.Address,
		amount *big.Int,
		nonce *big.Int,
		cantonTxHash [32]byte,
	) (common.Hash, error)
	WatchDepositEvents(ctx context.Context, fromBlock uint64, handler func(*ethereum.DepositEvent) error) error
	IsWithdrawalProcessed(ctx context.Context, cantonTxHash [32]byte) (bool, error)
	FindWithdrawalTxHash(
		ctx context.Context,
		token common.Address,
		recipient common.Address,
		cantonTxHash [32]byte,
	) (txHash common.Hash, found bool, err error)
	IsTransactionPending(ctx context.Context, txHash common.Hash) (bool, error)
	IsTransactionSuccessful(ctx context.Context, txHash common.Hash) (bool, error)
	GetLastScannedBlock() uint64
}

// CantonBridgeClient defines the Canton bridge interactions consumed by Engine.
//
//go:generate mockery --name CantonBridgeClient --output mocks --outpkg mocks --filename mock_canton_bridge.go --structname CantonBridge --with-expecter
type CantonBridgeClient interface {
	canton.Bridge
}

// BridgeStore defines the narrow data-access interface consumed by the relayer.
//
//go:generate mockery --name BridgeStore --output mocks --outpkg mocks --filename mock_bridge_store.go --with-expecter
type BridgeStore interface {
	// CreateTransfer inserts a new transfer record. Returns true if the record was newly
	// inserted, false if it already existed (idempotent via ON CONFLICT DO NOTHING).
	CreateTransfer(ctx context.Context, transfer *relayer.Transfer) (bool, error)
	GetTransfer(ctx context.Context, id string) (*relayer.Transfer, error)
	// UpdateTransferStatus updates status, destination tx hash, and optionally error message.
	// A completed transfer is final and is left unchanged.
	UpdateTransferStatus(ctx context.Context, id string, status relayer.TransferStatus, destTxHash *string, errMsg *string) error
	// IncrementRetryCount atomically increments the retry_count for a transfer.
	IncrementRetryCount(ctx context.Context, id string) error
	GetChainState(ctx context.Context, chainID string) (*relayer.ChainState, error)
	SetChainState(ctx context.Context, chainID string, blockNumber uint64, offset string) error
	GetPendingTransfers(ctx context.Context, direction relayer.TransferDirection) ([]*relayer.Transfer, error)
	ListTransfers(ctx context.Context, limit int) ([]*relayer.Transfer, error)

	// GetSteppableTransfers returns non-terminal transfers owned by the given
	// bridge keys that are due for a step (next_step_at unset or elapsed).
	GetSteppableTransfers(ctx context.Context, bridgeKeys []string, limit int) ([]*relayer.Transfer, error)
	// ApplyStep persists the outcome of a successful TokenBridge.Step call.
	// nextStepAt is ignored for terminal statuses.
	ApplyStep(ctx context.Context, id string, res relayer.StepResult, nextStepAt time.Time) error
	// RecordStepError increments retry_count, stores the error message, and
	// schedules the next step attempt.
	RecordStepError(ctx context.Context, id string, errMsg string, nextStepAt time.Time) error
}

// Engine orchestrates the bridge relayer operations.
type Engine struct {
	config       *relayer.Config
	cantonClient CantonBridgeClient
	ethClient    EthereumBridgeClient
	store        BridgeStore
	metrics      *Metrics
	logger       *zap.Logger

	// Cached chain keys (computed once from config).
	cantonKey   string
	ethereumKey string

	cantonOffset string
	ethLastBlock uint64

	// Destinations held for reconciliation retries.
	ethDest    Destination
	cantonDest Destination

	// completionRetryAt records, by WithdrawalEvent contract ID, when a withdrawal
	// whose completion failed may be tried again. unreleasedWarned records
	// completed transfers already reported as having no release on-chain. Only the
	// reconcile goroutine uses either.
	completionRetryAt map[string]time.Time
	unreleasedWarned  map[string]struct{}

	// cancel stops all internal goroutines; set by Start.
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Readiness tracking — protected by mu.
	mu                  sync.RWMutex
	cantonSynced        bool
	ethereumSynced      bool
	cantonStreamStarted time.Time
}

// NewEngine creates a new relayer engine.
func NewEngine(
	cfg *relayer.Config,
	cantonClient CantonBridgeClient,
	ethClient EthereumBridgeClient,
	store BridgeStore,
	metrics *Metrics,
	logger *zap.Logger,
) *Engine {
	cantonKey := cfg.CantonChainID
	ethereumKey := cfg.EthChainID

	return &Engine{
		config:       cfg,
		cantonClient: cantonClient,
		ethClient:    ethClient,
		store:        store,
		metrics:      metrics,
		logger:       logger,
		cantonKey:    cantonKey,
		ethereumKey:  ethereumKey,
	}
}

// Start starts the relayer engine. It wraps ctx so that Stop() can cancel all goroutines.
func (e *Engine) Start(ctx context.Context) error {
	e.logger.Info("Starting relayer engine")
	ctx, e.cancel = context.WithCancel(ctx)

	if err := e.loadOffsets(ctx); err != nil {
		return fmt.Errorf("failed to load offsets: %w", err)
	}

	cantonSrc := NewCantonSource(e.cantonClient, e.config.EthTokenContract, e.cantonKey, e.metrics)
	e.ethDest = NewEthereumDestination(e.ethClient, e.ethereumKey, e.logger)

	ethSource := NewEthereumSource(e.ethClient, e.ethereumKey, e.metrics)
	e.cantonDest = NewCantonDestination(e.cantonClient, e.cantonKey, e.logger)

	// After each Canton→Ethereum withdrawal is submitted on EVM, mark it complete on Canton.
	completeWithdrawal := func(ctx context.Context, event *relayer.Event, destTxHash string) error {
		if event.SourceContractID == "" || e.cantonClient == nil {
			return nil
		}
		if err := e.cantonClient.CompleteWithdrawal(ctx, canton.CompleteWithdrawalRequest{
			WithdrawalEventCID: event.SourceContractID,
			EvmTxHash:          destTxHash,
		}); err != nil {
			e.logger.Warn("Failed to complete withdrawal on Canton (EVM tx succeeded, reconcile later)",
				zap.String("contract_id", event.SourceContractID), zap.Error(err))
		}
		return nil // best-effort: do not fail the transfer
	}

	cantonProcessor := NewProcessor(cantonSrc, e.ethDest, e.store, e.metrics, e.logger, "canton_processor", relayer.DirectionCantonToEthereum).
		WithOffsetUpdate(e.saveChainOffset).
		WithPostSubmit(completeWithdrawal)
	ethProcessor := NewProcessor(
		ethSource, e.cantonDest, e.store, e.metrics, e.logger,
		"ethereum_processor", relayer.DirectionEthereumToCanton,
	).WithOffsetUpdate(e.saveChainOffset)

	e.wg.Add(1)
	go e.runProcessorLoop(ctx, relayer.ChainCanton, cantonProcessor, func() string {
		// Record when the Canton stream actually starts (not when Start() was called).
		e.mu.Lock()
		defer e.mu.Unlock()
		e.cantonStreamStarted = time.Now()
		return e.cantonOffset
	})

	e.wg.Add(1)
	go e.runProcessorLoop(ctx, relayer.ChainEthereum, ethProcessor, func() string {
		e.mu.RLock()
		defer e.mu.RUnlock()
		return strconv.FormatUint(e.ethLastBlock, 10)
	})

	e.wg.Add(1)
	go e.reconcileLoop(ctx)

	e.wg.Add(1)
	go e.readinessLoop(ctx)

	e.logger.Info("Relayer engine started")
	return nil
}

// runProcessorLoop runs p until ctx is canceled, restarting it with backoff
// from the last persisted offset whenever it stops.
func (e *Engine) runProcessorLoop(ctx context.Context, chain string, p *Processor, startOffset func() string) {
	defer e.wg.Done()

	backoff := processorRestartInitialBackoff

	for {
		offset := startOffset()
		err := p.Start(ctx, offset)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return
		}

		if err != nil {
			e.metrics.IncProcessorRestarts(chain, RestartReasonError)
			e.logger.Warn("Processor stopped; restarting with backoff",
				zap.String("chain", chain),
				zap.Error(err),
				zap.String("offset", offset),
				zap.Duration("restart_in", backoff))
		} else {
			e.metrics.IncProcessorRestarts(chain, RestartReasonStreamClosed)
			e.logger.Warn("Processor exited unexpectedly; restarting with backoff",
				zap.String("chain", chain),
				zap.String("offset", offset),
				zap.Duration("restart_in", backoff))
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}

		backoff = nextProcessorBackoff(backoff)
	}
}

func nextProcessorBackoff(current time.Duration) time.Duration {
	if current <= 0 {
		return processorRestartInitialBackoff
	}

	next := current * 2
	if next > processorRestartMaxBackoff {
		return processorRestartMaxBackoff
	}
	return next
}

// IsReady returns true once both Canton and Ethereum processors have caught up to head.
func (e *Engine) IsReady() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cantonSynced && e.ethereumSynced
}

// Stop cancels all goroutines started by Start and waits for them to finish.
func (e *Engine) Stop() {
	e.logger.Info("Stopping relayer engine")
	if e.cancel != nil {
		e.cancel()
	}
	e.wg.Wait()
	e.logger.Info("Relayer engine stopped")
}

// loadOffsets loads last processed offsets from the database for both chains.
func (e *Engine) loadOffsets(ctx context.Context) error {
	if err := e.loadCantonOffset(ctx); err != nil {
		return err
	}
	return e.loadEthereumOffset(ctx)
}

func (e *Engine) loadCantonOffset(ctx context.Context) error {
	state, err := e.store.GetChainState(ctx, e.cantonKey)
	if err != nil {
		return fmt.Errorf("get canton chain state: %w", err)
	}

	if state != nil {
		return e.validateStoredCantonOffset(ctx, state.Offset)
	}

	// No stored state — determine start offset from config.
	if e.config.CantonStartBlock > 0 {
		e.cantonOffset = strconv.FormatUint(e.config.CantonStartBlock, 10)
		e.logger.Info("Starting Canton stream from configured start_block", zap.String("offset", e.cantonOffset))
		return nil
	}

	return e.cantonOffsetFromLedgerEnd(ctx)
}

func (e *Engine) validateStoredCantonOffset(ctx context.Context, storedOffset string) error {
	ledgerEnd, err := e.cantonClient.GetLatestLedgerOffset(ctx)
	if err != nil {
		e.logger.Warn("Failed to validate Canton offset against ledger end, using stored offset",
			zap.String("stored_offset", storedOffset), zap.Error(err))
		e.cantonOffset = storedOffset
		return nil
	}

	storedNum, parseErr := strconv.ParseInt(storedOffset, 10, 64)
	if parseErr != nil || storedNum <= ledgerEnd {
		e.cantonOffset = storedOffset
		e.logger.Info("Loaded Canton offset", zap.String("offset", e.cantonOffset))
		return nil
	}

	// Stored offset is ahead of ledger end — reset to a safe position.
	safeOffset := e.safeCantonOffset(ledgerEnd)
	e.logger.Warn("Stored Canton offset is ahead of ledger end, resetting",
		zap.String("stored_offset", storedOffset),
		zap.Int64("ledger_end", ledgerEnd),
		zap.String("safe_offset", safeOffset))
	e.cantonOffset = safeOffset
	if err = e.store.SetChainState(ctx, e.cantonKey, 0, safeOffset); err != nil {
		return fmt.Errorf("persist corrected Canton offset: %w", err)
	}
	return nil
}

func (e *Engine) cantonOffsetFromLedgerEnd(ctx context.Context) error {
	ledgerEnd, err := e.cantonClient.GetLatestLedgerOffset(ctx)
	if err != nil || ledgerEnd == 0 {
		e.logger.Warn("Failed to get Canton ledger end, falling back to BEGIN", zap.Error(err))
		e.cantonOffset = relayer.OffsetBegin
		return nil
	}

	lookback := e.config.CantonLookback
	if lookback <= 0 {
		e.cantonOffset = strconv.FormatInt(ledgerEnd, 10)
		e.logger.Info("Starting Canton stream from current ledger end (lookback disabled)",
			zap.String("offset", e.cantonOffset))
		return nil
	}

	e.cantonOffset = e.safeCantonOffset(ledgerEnd)
	e.logger.Info("Starting Canton stream from ledger end with lookback",
		zap.Int64("ledger_end", ledgerEnd),
		zap.Int64("lookback_blocks", lookback),
		zap.String("start_offset", e.cantonOffset))
	return nil
}

func (e *Engine) safeCantonOffset(ledgerEnd int64) string {
	lookback := e.config.CantonLookback
	if lookback <= 0 {
		lookback = 1
	}
	if ledgerEnd <= lookback {
		return relayer.OffsetBegin
	}
	return strconv.FormatInt(ledgerEnd-lookback, 10)
}

func (e *Engine) loadEthereumOffset(ctx context.Context) error {
	state, err := e.store.GetChainState(ctx, e.ethereumKey)
	if err != nil {
		return fmt.Errorf("get ethereum chain state: %w", err)
	}

	if state != nil {
		e.ethLastBlock = state.LastBlock
		// Honor a configured start_block that is ahead of the stored progress so
		// operators can fast-forward past a problematic range without editing the
		// DB. The later of the two always wins; config never rewinds the relayer.
		if e.config.EthStartBlock > e.ethLastBlock {
			e.logger.Info("Configured start_block is ahead of stored block, fast-forwarding",
				zap.Uint64("stored_block", e.ethLastBlock),
				zap.Uint64("configured_start_block", e.config.EthStartBlock))
			e.ethLastBlock = e.config.EthStartBlock
		}
		e.logger.Info("Loaded Ethereum last block", zap.Uint64("block", e.ethLastBlock))
		return nil
	}

	// No stored state — determine start block from config.
	if e.config.EthStartBlock > 0 {
		e.ethLastBlock = e.config.EthStartBlock
		e.logger.Info("Starting Ethereum from configured start_block", zap.Uint64("block", e.ethLastBlock))
		return nil
	}

	return e.ethBlockFromChainHead(ctx)
}

func (e *Engine) ethBlockFromChainHead(ctx context.Context) error {
	lookback := e.config.EthLookbackBlocks
	if lookback <= 0 {
		e.ethLastBlock = 0
		e.logger.Info("Starting Ethereum from genesis (lookback disabled)")
		return nil
	}

	headBlock, err := e.ethClient.GetLatestBlockNumber(ctx)
	if err != nil {
		e.ethLastBlock = e.config.EthStartBlock
		e.logger.Warn("Failed to get Ethereum latest block, falling back to configured start_block",
			zap.Error(err), zap.Uint64("start_block", e.ethLastBlock))
		return nil
	}

	if uint64(lookback) >= headBlock {
		e.ethLastBlock = 0
	} else {
		e.ethLastBlock = headBlock - uint64(lookback)
	}
	e.logger.Info("Starting Ethereum from latest block with lookback",
		zap.Uint64("head_block", headBlock),
		zap.Int64("lookback_blocks", lookback),
		zap.Uint64("start_block", e.ethLastBlock))
	return nil
}

// saveChainOffset persists the last processed offset for a chain.
// The DB write happens first; in-memory state is only updated on success.
func (e *Engine) saveChainOffset(ctx context.Context, chainID string, offset string) error {
	var blockNumber uint64

	if chainID == e.ethereumKey {
		n, err := strconv.ParseUint(offset, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid ethereum offset %q: %w", offset, err)
		}
		blockNumber = n
	}

	if err := e.store.SetChainState(ctx, chainID, blockNumber, offset); err != nil {
		return fmt.Errorf("save chain state for %s: %w", chainID, err)
	}

	// Update in-memory state only after the DB write succeeds.
	e.mu.Lock()
	if chainID == e.ethereumKey {
		e.ethLastBlock = blockNumber
		e.metrics.SetLastProcessedBlock(chainID, float64(blockNumber))
	} else {
		e.cantonOffset = offset
		if n, err := strconv.ParseFloat(offset, 64); err == nil {
			e.metrics.SetLastProcessedBlock(chainID, n)
		}
	}
	e.mu.Unlock()

	e.logger.Debug("Saved chain offset", zap.String("chain", chainID), zap.String("offset", offset))
	return nil
}

// updateChainHeadPositions polls both chain heads and sets the ChainHeadPosition gauge.
// Called every reconciliation tick so the metric stays current for lag calculation.
func (e *Engine) updateChainHeadPositions(ctx context.Context) {
	if headBlock, err := e.ethClient.GetLatestBlockNumber(ctx); err == nil {
		e.metrics.SetChainHeadPosition(relayer.ChainEthereum, float64(headBlock))
	}
	if ledgerEnd, err := e.cantonClient.GetLatestLedgerOffset(ctx); err == nil {
		e.metrics.SetChainHeadPosition(relayer.ChainCanton, float64(ledgerEnd))
	}
}

// reconcileLoop periodically checks for stuck transfers and retries them.
func (e *Engine) reconcileLoop(ctx context.Context) {
	defer e.wg.Done()

	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.updateChainHeadPositions(ctx)
			recTimer := prometheus.NewTimer(e.metrics.ReconciliationDuration)
			if err := e.runReconciliation(ctx); err != nil {
				e.metrics.IncReconciliationRuns(ReconciliationError)
				e.logger.Error("Reconciliation failed", zap.Error(err))
			} else {
				e.metrics.IncReconciliationRuns(ReconciliationSuccess)
			}
			recTimer.ObserveDuration()
		}
	}
}

// runReconciliation checks pending transfers, emits metrics, and retries stuck ones.
func (e *Engine) runReconciliation(ctx context.Context) error {
	e.logger.Info("Running reconciliation")

	cantonPending, err := e.store.GetPendingTransfers(ctx, relayer.DirectionCantonToEthereum)
	if err != nil {
		return fmt.Errorf("get pending canton transfers: %w", err)
	}

	ethPending, err := e.store.GetPendingTransfers(ctx, relayer.DirectionEthereumToCanton)
	if err != nil {
		return fmt.Errorf("get pending ethereum transfers: %w", err)
	}

	e.logger.Info("Reconciliation summary",
		zap.Int("canton_pending", len(cantonPending)),
		zap.Int("ethereum_pending", len(ethPending)))

	e.metrics.SetPendingTransfers(relayer.DirectionCantonToEthereum, float64(len(cantonPending)))
	e.metrics.SetPendingTransfers(relayer.DirectionEthereumToCanton, float64(len(ethPending)))

	// Retry transfers stuck longer than RetryDelay, up to MaxRetries attempts.
	maxRetries := e.config.MaxRetries
	retryDelay := e.config.RetryDelay
	if retryDelay <= 0 {
		retryDelay = stuckTransferThreshold
	}

	for _, t := range cantonPending {
		e.maybeRetryTransfer(ctx, t, e.ethDest, maxRetries, max(retryDelay, minWithdrawalRetryDelay))
	}
	for _, t := range ethPending {
		e.maybeRetryTransfer(ctx, t, e.cantonDest, maxRetries, retryDelay)
	}

	e.completeReleasedWithdrawals(ctx)

	return nil
}

// completeReleasedWithdrawals marks WithdrawalEvents complete on Canton once
// their release has happened on Ethereum, on every path the post-submit hook
// misses: retries, releases found already processed, and failures of the hook.
func (e *Engine) completeReleasedWithdrawals(ctx context.Context) {
	if e.cantonClient == nil || e.ethClient == nil {
		return
	}

	pending, err := e.cantonClient.ListPendingWithdrawals(ctx)
	if err != nil {
		e.logger.Warn("Failed to list pending withdrawals on Canton", zap.Error(err))
		return
	}

	for _, w := range pending {
		completed, err := e.completeReleasedWithdrawal(ctx, w)
		if err != nil {
			// Every failure backs off, RPC errors included: a rate-limited
			// provider must not be asked again a minute later.
			e.deferCompletion(w.ContractID)
			e.logger.Warn("Failed to complete released withdrawal on Canton",
				zap.String("contract_id", w.ContractID), zap.Error(err))
			continue
		}
		if completed {
			e.logger.Info("Completed released withdrawal on Canton", zap.String("contract_id", w.ContractID))
		}
	}
}

func (e *Engine) completeReleasedWithdrawal(ctx context.Context, w *canton.WithdrawalEvent) (bool, error) {
	if retryAt, ok := e.completionRetryAt[w.ContractID]; ok && time.Now().Before(retryAt) {
		return false, nil
	}

	t, err := e.store.GetTransfer(ctx, w.EventID)
	if err != nil {
		return false, fmt.Errorf("get transfer: %w", err)
	}
	if t == nil || t.SourceTxHash != w.ContractID ||
		(t.Status != relayer.TransferStatusCompleted && t.Status != relayer.TransferStatusFailed) {
		// Not released by this relayer, or still being submitted or retried.
		return false, nil
	}

	key, err := withdrawalReplayKey(w.ContractID)
	if err != nil {
		return false, fmt.Errorf("derive replay key: %w", err)
	}
	released, err := e.ethClient.IsWithdrawalProcessed(ctx, key)
	if err != nil {
		return false, fmt.Errorf("check release: %w", err)
	}
	if !released {
		if t.Status == relayer.TransferStatusCompleted {
			e.warnCompletedWithoutRelease(w)
		}
		return false, nil
	}

	var evmTxHash string
	if t.DestinationTxHash != nil {
		evmTxHash = *t.DestinationTxHash
	}
	if evmTxHash == "" {
		txHash, found, err := e.ethClient.FindWithdrawalTxHash(ctx,
			common.HexToAddress(e.config.EthTokenContract), common.HexToAddress(w.EvmDestination), key)
		if err != nil {
			return false, fmt.Errorf("find release transaction: %w", err)
		}
		if !found {
			return false, errors.New("release transaction not found in recent blocks")
		}
		evmTxHash = txHash.Hex()
	}

	if t.Status == relayer.TransferStatusFailed {
		// Retries were given up, but a release submitted earlier was mined.
		if err := e.store.UpdateTransferStatus(ctx, w.EventID, relayer.TransferStatusCompleted, &evmTxHash, nil); err != nil {
			return false, fmt.Errorf("mark released transfer completed: %w", err)
		}
		e.logger.Info("Transfer marked failed was released on Ethereum; marked completed",
			zap.String("id", w.EventID), zap.String("release_tx", evmTxHash))
	}

	if err := e.cantonClient.CompleteWithdrawal(ctx, canton.CompleteWithdrawalRequest{
		WithdrawalEventCID: w.ContractID,
		EvmTxHash:          evmTxHash,
	}); err != nil {
		return false, err
	}
	delete(e.completionRetryAt, w.ContractID)
	return true, nil
}

// warnCompletedWithoutRelease reports, once per withdrawal, a transfer recorded
// as completed whose release is not set on the bridge contract: the tokens were
// burned on Canton but not released on Ethereum.
func (e *Engine) warnCompletedWithoutRelease(w *canton.WithdrawalEvent) {
	if _, done := e.unreleasedWarned[w.ContractID]; done {
		return
	}
	if e.unreleasedWarned == nil {
		e.unreleasedWarned = make(map[string]struct{})
	}
	e.unreleasedWarned[w.ContractID] = struct{}{}
	e.logger.Warn("Withdrawal recorded as completed but not released on Ethereum; needs manual review",
		zap.String("id", w.EventID), zap.String("contract_id", w.ContractID))
}

// deferCompletion postpones the next attempt to complete a withdrawal on Canton.
func (e *Engine) deferCompletion(contractID string) {
	if e.completionRetryAt == nil {
		e.completionRetryAt = make(map[string]time.Time)
	}
	jitter := rand.N(completionRetryInterval / 2) //nolint:gosec // spreading retries, not security
	e.completionRetryAt[contractID] = time.Now().Add(completionRetryInterval + jitter)
}

// maybeRetryTransfer checks whether a pending transfer should be retried or given up on.
func (e *Engine) maybeRetryTransfer(ctx context.Context, t *relayer.Transfer, dest Destination, maxRetries int, retryDelay time.Duration) {
	// The pending list can be minutes old: an earlier retry in this run may have
	// waited for a receipt. Act on the transfer's current state.
	current, err := e.store.GetTransfer(ctx, t.ID)
	if err != nil {
		e.logger.Warn("Failed to reload transfer before retry", zap.String("id", t.ID), zap.Error(err))
		return
	}
	if current == nil || current.Status != relayer.TransferStatusPending {
		return
	}
	t = current

	if maxRetries > 0 && t.RetryCount >= maxRetries {
		if e.completeIfMinted(ctx, t) {
			return
		}
		e.logger.Warn("Transfer exceeded max retries, marking as failed",
			zap.String("id", t.ID),
			zap.Int("retry_count", t.RetryCount),
			zap.Int("max_retries", maxRetries))
		e.metrics.IncTransferRetries(t.Direction, RetryOutcomeMaxExceeded)
		errMsg := fmt.Sprintf("max retries (%d) exceeded", maxRetries)
		if updateErr := e.store.UpdateTransferStatus(ctx, t.ID, relayer.TransferStatusFailed, nil, &errMsg); updateErr != nil {
			e.logger.Warn("Failed to mark transfer as failed after max retries", zap.String("id", t.ID), zap.Error(updateErr))
		}
		return
	}

	// Retry only after enough time has elapsed since last attempt.
	nextRetryAt := t.UpdatedAt.Add(retryDelay)
	if time.Now().Before(nextRetryAt) {
		return
	}

	e.retryStuckTransfer(ctx, t, dest)
}

// completeIfMinted marks a deposit that exhausted its retries as completed if
// the ledger shows it minted, and reports whether the transfer is settled for
// this run. A failed ledger read also settles it: an unknown outcome is not failed.
func (e *Engine) completeIfMinted(ctx context.Context, t *relayer.Transfer) bool {
	if t.Direction != relayer.DirectionEthereumToCanton || e.cantonClient == nil {
		return false
	}

	state, err := e.cantonClient.GetDepositState(ctx, t.SourceTxHash)
	if err != nil {
		e.logger.Warn("Failed to check deposit state before marking it failed", zap.String("id", t.ID), zap.Error(err))
		return true
	}
	if !state.Minted {
		return false
	}

	e.logger.Info("Deposit was minted despite submission errors, marking as completed", zap.String("id", t.ID))
	if err := e.store.UpdateTransferStatus(ctx, t.ID, relayer.TransferStatusCompleted, nil, nil); err != nil {
		e.logger.Warn("Failed to mark minted deposit as completed", zap.String("id", t.ID), zap.Error(err))
	}
	return true
}

// retryStuckTransfer attempts to resubmit a pending transfer that has been stuck.
// CompleteWithdrawal for a withdrawal released here is done by completeReleasedWithdrawals.
func (e *Engine) retryStuckTransfer(ctx context.Context, t *relayer.Transfer, dest Destination) {
	if dest == nil {
		e.logger.Error("No destination available for stuck transfer retry", zap.String("id", t.ID))
		return
	}

	if e.releaseStillPending(ctx, t) {
		return
	}

	e.logger.Warn("Retrying stuck transfer",
		zap.String("id", t.ID),
		zap.String("direction", string(t.Direction)),
		zap.Int("retry_count", t.RetryCount),
		zap.Duration("age", time.Since(t.CreatedAt)))

	event := &relayer.Event{
		ID:                t.ID,
		SourceChain:       t.SourceChain,
		DestinationChain:  t.DestinationChain,
		SourceTxHash:      t.SourceTxHash,
		TokenAddress:      t.TokenAddress,
		Amount:            t.Amount,
		Sender:            t.Sender,
		Recipient:         t.Recipient,
		Nonce:             t.Nonce,
		SourceBlockNumber: t.SourceBlockNumber,
	}

	destTxHash, skipped, err := dest.SubmitTransfer(ctx, event)
	if err != nil {
		e.metrics.IncTransferRetries(t.Direction, RetryOutcomeFailed)
		e.metrics.IncTransactionsSent(dest.GetChainID(), TxStatusFailed)
		e.logger.Error("Stuck transfer retry failed", zap.String("id", t.ID), zap.Error(err))
		if destTxHash != "" || errors.Is(err, ethereum.ErrBridgePaused) {
			// A release still in the mempool, or held back while the bridge is paused,
			// is waited for rather than counted as a failed attempt.
			keepPending(ctx, e.store, e.logger, t.ID, destTxHash, err)
			return
		}
		if incrErr := e.store.IncrementRetryCount(ctx, t.ID); incrErr != nil {
			e.logger.Warn("Failed to increment retry count", zap.String("id", t.ID), zap.Error(incrErr))
		}
		return
	}

	e.metrics.IncTransferRetries(t.Direction, RetryOutcomeSuccess)
	e.metrics.ObserveTransferAge(t.Direction, time.Since(t.CreatedAt).Seconds())

	var txHashPtr *string
	if !skipped {
		txHashPtr = &destTxHash
		e.metrics.IncTransactionsSent(dest.GetChainID(), TxStatusSuccess)
	} else {
		txHashPtr = e.confirmedReleaseHash(ctx, t)
	}
	if updateErr := e.store.UpdateTransferStatus(ctx, t.ID, relayer.TransferStatusCompleted, txHashPtr, nil); updateErr != nil {
		e.logger.Warn("Failed to mark retried transfer as completed", zap.String("id", t.ID), zap.Error(updateErr))
	} else {
		e.logger.Info("Stuck transfer retried successfully", zap.String("id", t.ID), zap.Bool("skipped", skipped))
	}
}

// recordedRelease returns the hash of the last release broadcast for a
// Canton→Ethereum transfer, if one is recorded.
func (e *Engine) recordedRelease(t *relayer.Transfer) (common.Hash, bool) {
	if t.Direction != relayer.DirectionCantonToEthereum || t.DestinationTxHash == nil ||
		*t.DestinationTxHash == "" || e.ethClient == nil {
		return common.Hash{}, false
	}
	return common.HexToHash(*t.DestinationTxHash), true
}

// releaseStillPending reports whether t's recorded release is still waiting in
// the mempool, in which case a retry must not send another.
func (e *Engine) releaseStillPending(ctx context.Context, t *relayer.Transfer) bool {
	hash, ok := e.recordedRelease(t)
	if !ok {
		return false
	}

	pending, err := e.ethClient.IsTransactionPending(ctx, hash)
	if err != nil {
		e.logger.Warn("Failed to check pending release; retrying next run",
			zap.String("id", t.ID), zap.Stringer("release_tx", hash), zap.Error(err))
		return true
	}
	if pending {
		e.logger.Warn("Release still pending in mempool; not resending",
			zap.String("id", t.ID), zap.Stringer("release_tx", hash))
	}
	return pending
}

// confirmedReleaseHash returns t's recorded release hash if that transaction
// released the withdrawal, and nil otherwise. The recorded hash is only the
// last broadcast; an earlier one may be the transaction that was mined.
func (e *Engine) confirmedReleaseHash(ctx context.Context, t *relayer.Transfer) *string {
	hash, ok := e.recordedRelease(t)
	if !ok {
		return nil
	}

	succeeded, err := e.ethClient.IsTransactionSuccessful(ctx, hash)
	if err != nil {
		e.logger.Warn("Failed to confirm recorded release",
			zap.String("id", t.ID), zap.Stringer("release_tx", hash), zap.Error(err))
		return nil
	}
	if !succeeded {
		return nil
	}
	return t.DestinationTxHash
}

// readinessLoop polls both chains until the engine has caught up.
func (e *Engine) readinessLoop(ctx context.Context) {
	defer e.wg.Done()

	ticker := time.NewTicker(5 * time.Second) //nolint:mnd // 5 second readiness poll interval
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.checkReadiness(ctx)
			if e.IsReady() {
				e.logger.Info("Relayer is fully synced and ready")
				return
			}
		}
	}
}

// checkReadiness checks if both chains have caught up to their respective heads.
func (e *Engine) checkReadiness(ctx context.Context) {
	e.checkEthereumReadiness(ctx)
	e.checkCantonReadiness(ctx)
}

func (e *Engine) checkEthereumReadiness(ctx context.Context) {
	headBlock, err := e.ethClient.GetLatestBlockNumber(ctx)
	if err != nil {
		e.logger.Warn("Failed to get Ethereum latest block for readiness check", zap.Error(err))
		return
	}

	scannedBlock := e.ethClient.GetLastScannedBlock()

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.ethereumSynced {
		return
	}

	lastProcessed := e.ethLastBlock
	if scannedBlock > lastProcessed {
		lastProcessed = scannedBlock
	}

	const lagTolerance = uint64(1)
	if lastProcessed+lagTolerance >= headBlock {
		e.ethereumSynced = true
		e.updateReadyGauge()
		e.logger.Info("Ethereum processor initial sync complete",
			zap.Uint64("last_block", lastProcessed),
			zap.Uint64("head_block", headBlock))
	} else {
		e.logger.Debug("Ethereum processor catching up",
			zap.Uint64("last_block", lastProcessed),
			zap.Uint64("head_block", headBlock),
			zap.Uint64("blocks_behind", headBlock-lastProcessed))
	}
}

func (e *Engine) checkCantonReadiness(ctx context.Context) {
	ledgerEnd, err := e.cantonClient.GetLatestLedgerOffset(ctx)
	if err != nil {
		e.logger.Warn("Failed to get Canton ledger end for readiness check", zap.Error(err))
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.cantonSynced {
		return
	}

	ledgerEndStr := strconv.FormatInt(ledgerEnd, 10)

	markCantonSynced := func() {
		e.cantonSynced = true
		e.updateReadyGauge()
	}

	switch e.cantonOffset {
	case "", ledgerEndStr:
		markCantonSynced()
		e.logger.Info("Canton processor initial sync complete (at ledger end)", zap.String("offset", e.cantonOffset))
		return
	case relayer.OffsetBegin:
		// If starting from the beginning and the ledger is reachable, consider synced.
		markCantonSynced()
		e.logger.Info("Canton processor initial sync complete (BEGIN offset, ledger reachable)",
			zap.String("ledger_end", ledgerEndStr))
		return
	}

	currentOffset, err1 := strconv.ParseInt(e.cantonOffset, 10, 64)
	if err1 != nil {
		return
	}

	if currentOffset >= ledgerEnd {
		markCantonSynced()
		e.logger.Info("Canton processor initial sync complete",
			zap.String("offset", e.cantonOffset),
			zap.String("ledger_end", ledgerEndStr))
		return
	}

	// If the stream has been healthy long enough with no matching events, consider synced.
	const streamGracePeriod = 10 * time.Second
	if !e.cantonStreamStarted.IsZero() && time.Since(e.cantonStreamStarted) >= streamGracePeriod {
		markCantonSynced()
		e.logger.Info("Canton processor synced (stream healthy, no pending withdrawals)",
			zap.String("offset", e.cantonOffset),
			zap.String("ledger_end", ledgerEndStr))
		return
	}

	e.logger.Debug("Canton processor catching up",
		zap.String("offset", e.cantonOffset),
		zap.String("ledger_end", ledgerEndStr),
		zap.Int64("behind", ledgerEnd-currentOffset))
}

// updateReadyGauge sets the bridge_ready gauge based on current sync state.
// Must be called with e.mu held.
func (e *Engine) updateReadyGauge() {
	if e.cantonSynced && e.ethereumSynced {
		e.metrics.Ready.Set(1)
	} else {
		e.metrics.Ready.Set(0)
	}
}
