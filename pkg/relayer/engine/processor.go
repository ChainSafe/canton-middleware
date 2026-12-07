// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/chainsafe/canton-middleware/pkg/relayer"
)

// errTransferNotRecorded marks a failure to record an event as a transfer. The
// event is in neither the store nor the persisted offset, so the processor must
// stop and replay it rather than move past it.
var errTransferNotRecorded = errors.New("transfer not recorded")

// OffsetUpdateFunc is called after successfully processing an event to persist the offset.
type OffsetUpdateFunc func(ctx context.Context, chainID string, offset string) error

// PostSubmitHook is called after a transfer is successfully submitted to the destination.
// It is best-effort: errors are logged but do not fail the transfer.
type PostSubmitHook func(ctx context.Context, event *relayer.Event, destTxHash string) error

// Source defines the interface for streaming events from a chain.
//
//go:generate mockery --name Source --output mocks --outpkg mocks --filename mock_source.go --with-expecter
type Source interface {
	StreamEvents(ctx context.Context, offset string) (<-chan *relayer.Event, <-chan error)
	GetChainID() string
	// ExtractOffset returns the offset string to persist after processing event.
	// Returns "" when no offset should be saved for this event.
	ExtractOffset(event *relayer.Event) string
}

// Destination defines the interface for submitting transfers to a chain.
// SubmitTransfer returns (destTxHash, skipped, err). skipped=true means the transfer
// was already processed on the destination chain (idempotent, treat as success).
// With a non-nil err, a non-empty destTxHash names a transaction that was submitted
// but not confirmed, which may still be mined.
//
//go:generate mockery --name Destination --output mocks --outpkg mocks --filename mock_destination.go --with-expecter
type Destination interface {
	SubmitTransfer(ctx context.Context, event *relayer.Event) (destTxHash string, skipped bool, err error)
	GetChainID() string
}

// Processor orchestrates the transfer process from Source to Destination.
type Processor struct {
	source          Source
	destination     Destination
	store           BridgeStore
	metrics         *Metrics
	logger          *zap.Logger
	metricsName     string
	direction       relayer.TransferDirection
	onOffsetUpdate  OffsetUpdateFunc
	onPostSubmit    PostSubmitHook
	lastSavedOffset string
}

// NewProcessor creates a new transfer processor.
func NewProcessor(
	source Source,
	destination Destination,
	store BridgeStore,
	metrics *Metrics,
	logger *zap.Logger,
	metricsName string,
	direction relayer.TransferDirection,
) *Processor {
	return &Processor{
		source:      source,
		destination: destination,
		store:       store,
		metrics:     metrics,
		logger:      logger,
		metricsName: metricsName,
		direction:   direction,
	}
}

// WithOffsetUpdate sets the callback for persisting offsets after event processing.
func (p *Processor) WithOffsetUpdate(fn OffsetUpdateFunc) *Processor {
	p.onOffsetUpdate = fn
	return p
}

// WithPostSubmit sets a best-effort hook called after each successful transfer submission.
func (p *Processor) WithPostSubmit(fn PostSubmitHook) *Processor {
	p.onPostSubmit = fn
	return p
}

// Start starts the processor, streaming events from startOffset until ctx is canceled.
func (p *Processor) Start(ctx context.Context, startOffset string) error {
	p.logger.Info("Starting processor",
		zap.String("source", p.source.GetChainID()),
		zap.String("destination", p.destination.GetChainID()),
		zap.String("offset", startOffset))

	// Stop the source when the processor returns early, so its goroutine exits.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	eventCh, errCh := p.source.StreamEvents(ctx, startOffset)

	for {
		select {
		case event, ok := <-eventCh:
			if !ok {
				return nil
			}
			if event.Checkpoint {
				// Scan-progress watermark, not a transfer: advance the persisted
				// offset only. It arrives in order after the events it covers, so
				// everything up to it has already been processed by this loop.
				p.persistOffset(ctx, event)
				continue
			}
			if err := p.processEvent(ctx, event); err != nil {
				p.logger.Error("Failed to process event",
					zap.String("event_id", event.ID),
					zap.Error(err))
				p.metrics.IncErrorsTotal(p.metricsName, ErrorCategoryProcessing)
				if errors.Is(err, errTransferNotRecorded) {
					return err
				}
			}
		case err := <-errCh:
			if err != nil {
				return fmt.Errorf("source stream error: %w", err)
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// processEvent handles a single bridge event end-to-end.
func (p *Processor) processEvent(ctx context.Context, event *relayer.Event) error {
	timer := prometheus.NewTimer(p.metrics.ObserveTransferDuration(p.direction))
	defer timer.ObserveDuration()

	createdAt := time.Now()
	transfer := &relayer.Transfer{
		ID:                event.ID,
		Direction:         p.direction,
		Status:            relayer.TransferStatusPending,
		SourceChain:       p.source.GetChainID(),
		DestinationChain:  p.destination.GetChainID(),
		SourceTxHash:      event.SourceTxHash,
		TokenAddress:      event.TokenAddress,
		Amount:            event.Amount,
		Sender:            event.Sender,
		Recipient:         event.Recipient,
		Nonce:             event.Nonce,
		SourceBlockNumber: event.SourceBlockNumber,
		CreatedAt:         createdAt,
	}

	inserted, err := p.store.CreateTransfer(ctx, transfer)
	if err != nil {
		p.metrics.IncEventProcessingErrors(p.source.GetChainID(), StageCreateTransfer)
		return fmt.Errorf("%w: %w", errTransferNotRecorded, err)
	}
	if !inserted {
		p.logger.Debug("Event already processed", zap.String("event_id", event.ID))
		p.persistOffset(ctx, event)
		return nil
	}

	p.logger.Info("Processing transfer",
		zap.String("id", event.ID),
		zap.String("direction", string(p.direction)),
		zap.String("amount", event.Amount))

	destTxHash, skipped, submitErr := p.destination.SubmitTransfer(ctx, event)
	if submitErr != nil {
		p.logger.Error("Failed to submit transfer", zap.String("id", event.ID), zap.Error(submitErr))
		p.metrics.IncTransactionsSent(p.destination.GetChainID(), TxStatusFailed)
		p.metrics.IncEventProcessingErrors(p.source.GetChainID(), StageSubmit)
		// Keep failed submissions pending so reconciliation can retry them.
		keepPending(ctx, p.store, p.logger, event.ID, destTxHash, submitErr)
		return fmt.Errorf("submission failed: %w", submitErr)
	}

	if skipped {
		p.logger.Info("Transfer already processed on destination", zap.String("id", event.ID))
		if updateErr := p.store.UpdateTransferStatus(ctx, event.ID, relayer.TransferStatusCompleted, nil, nil); updateErr != nil {
			p.logger.Warn("Failed to mark skipped transfer as completed", zap.String("id", event.ID), zap.Error(updateErr))
		}
		p.persistOffset(ctx, event)
		return nil
	}

	if updateErr := p.store.UpdateTransferStatus(ctx, event.ID, relayer.TransferStatusCompleted, &destTxHash, nil); updateErr != nil {
		p.logger.Warn("Failed to mark transfer as completed", zap.String("id", event.ID), zap.Error(updateErr))
	}

	if p.onPostSubmit != nil {
		if hookErr := p.onPostSubmit(ctx, event, destTxHash); hookErr != nil {
			p.metrics.IncEventProcessingErrors(p.source.GetChainID(), StagePostSubmitHook)
			p.logger.Warn("Post-submit hook failed", zap.String("id", event.ID), zap.Error(hookErr))
		}
	}

	p.persistOffset(ctx, event)
	p.metrics.IncTransfersTotal(p.direction, TransferResultCompleted)
	p.metrics.IncTransactionsSent(p.destination.GetChainID(), TxStatusSuccess)
	// TODO: Replace createdAt (event detection time) with the source chain block
	// timestamp for true on-chain transfer age once SourceTimestamp is added to Event.
	p.metrics.ObserveTransferAge(p.direction, time.Since(createdAt).Seconds())

	// Record the transfer amount for distribution tracking.
	if amount, err := strconv.ParseFloat(event.Amount, 64); err == nil {
		p.metrics.ObserveTransferAmount(p.direction, event.TokenAddress, amount)
	}

	p.logger.Info("Transfer completed",
		zap.String("id", event.ID),
		zap.String("dest_tx_hash", destTxHash))

	return nil
}

// statusWriteTimeout bounds the status write keepPending makes during shutdown.
const statusWriteTimeout = 5 * time.Second

// keepPending records why a transfer is still pending, together with the hash of
// a transaction that was submitted but not confirmed, if any, so that a retry
// does not send it again. The write is made even during shutdown.
func keepPending(ctx context.Context, store BridgeStore, logger *zap.Logger, id, unconfirmedTxHash string, cause error) {
	var txHash *string
	if unconfirmedTxHash != "" {
		txHash = &unconfirmedTxHash
	}
	errMsg := cause.Error()

	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusWriteTimeout)
	defer cancel()
	if err := store.UpdateTransferStatus(writeCtx, id, relayer.TransferStatusPending, txHash, &errMsg); err != nil {
		logger.Warn("Failed to keep transfer pending", zap.String("id", id), zap.Error(err))
	}
}

// persistOffset saves the current processing position to avoid replaying events on restart.
// The source determines the offset format; duplicate offsets (same value) are skipped.
func (p *Processor) persistOffset(ctx context.Context, event *relayer.Event) {
	if p.onOffsetUpdate == nil {
		return
	}

	offset := p.source.ExtractOffset(event)
	if offset == "" || offset == p.lastSavedOffset {
		return
	}
	p.lastSavedOffset = offset

	if err := p.onOffsetUpdate(ctx, p.source.GetChainID(), offset); err != nil {
		p.logger.Warn("Failed to persist offset",
			zap.String("offset", offset),
			zap.Error(err))
	}
}
