// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	canton "github.com/chainsafe/canton-middleware/pkg/cantonsdk/bridge"
	"github.com/chainsafe/canton-middleware/pkg/ethereum"
	"github.com/chainsafe/canton-middleware/pkg/relayer"
)

// errCantonStreamClosed is returned when the Canton withdrawal stream closes without
// the context being canceled (indicating an unexpected disconnection).
var errCantonStreamClosed = errors.New("canton withdrawal stream closed unexpectedly")

// cantonSource implements Source for the Canton ledger.
type cantonSource struct {
	client        canton.Bridge
	tokenContract string
	chainID       string
	metrics       *Metrics
}

// NewCantonSource creates a new Canton event source.
func NewCantonSource(client canton.Bridge, tokenContract, chainID string, metrics *Metrics) Source {
	return &cantonSource{client: client, tokenContract: tokenContract, chainID: chainID, metrics: metrics}
}

// GetChainID returns the chain identifier.
func (s *cantonSource) GetChainID() string { return s.chainID }

// ExtractOffset returns the offset to resume from after event: the one just
// before the event's transaction. The stream starts after the persisted offset,
// so a restart replays that whole transaction and no sibling withdrawal in it
// is skipped; replayed events are dropped as duplicates by CreateTransfer.
// Canton event IDs have the format "offset-nodeId" (e.g. "12345-0").
func (*cantonSource) ExtractOffset(event *relayer.Event) string {
	offset, err := strconv.ParseInt(cantonOffsetFromEventID(event.ID), 10, 64)
	if err != nil || offset <= 0 {
		return ""
	}
	return strconv.FormatInt(offset-1, 10)
}

// StreamEvents streams Canton withdrawal events starting from offset.
// Reconnection and token refresh are handled internally by the Canton client.
func (s *cantonSource) StreamEvents(ctx context.Context, offset string) (<-chan *relayer.Event, <-chan error) {
	outCh := make(chan *relayer.Event)
	errCh := make(chan error, 1)

	go func() {
		defer close(outCh)
		defer close(errCh)

		withdrawalCh := s.client.StreamWithdrawalEvents(ctx, offset)

		for {
			select {
			case withdrawal, ok := <-withdrawalCh:
				if !ok {
					// Only report an error when the stream closed without context cancellation.
					if ctx.Err() == nil {
						errCh <- errCantonStreamClosed
					}
					return
				}
				s.metrics.IncEventsDetected(relayer.ChainCanton, EventTypeWithdrawal)
				event := &relayer.Event{
					ID:               withdrawal.EventID,
					TransactionID:    withdrawal.TransactionID,
					SourceChain:      relayer.ChainCanton,
					DestinationChain: relayer.ChainEthereum,
					SourceTxHash:     withdrawal.ContractID,
					SourceContractID: withdrawal.ContractID,
					TokenAddress:     s.tokenContract,
					Amount:           withdrawal.Amount,
					Sender:           withdrawal.UserParty,
					Recipient:        withdrawal.EvmDestination,
				}
				// The processor may stop reading (for example on an unrecorded
				// transfer); exit on cancellation instead of blocking the send.
				select {
				case outCh <- event:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	return outCh, errCh
}

// ethereumSource implements Source for Ethereum.
type ethereumSource struct {
	client  EthereumBridgeClient
	chainID string
	metrics *Metrics
}

// NewEthereumSource creates a new Ethereum event source.
func NewEthereumSource(client EthereumBridgeClient, chainID string, metrics *Metrics) Source {
	return &ethereumSource{client: client, chainID: chainID, metrics: metrics}
}

// GetChainID returns the chain identifier.
func (s *ethereumSource) GetChainID() string { return s.chainID }

// ExtractOffset returns the last fully processed block. A checkpoint marks the
// end of a scanned range, so its block is complete. A deposit's block may hold
// further deposits not yet processed, so it returns the block before; scanning
// resumes after the persisted block and replays the deposit's block on restart.
// Returns "" when the event has no block number.
func (*ethereumSource) ExtractOffset(event *relayer.Event) string {
	if event.SourceBlockNumber == 0 {
		return ""
	}
	if event.Checkpoint {
		return strconv.FormatUint(event.SourceBlockNumber, 10)
	}
	return strconv.FormatUint(event.SourceBlockNumber-1, 10)
}

// StreamEvents streams Ethereum deposit events starting from the block encoded in offset.
func (s *ethereumSource) StreamEvents(ctx context.Context, offset string) (<-chan *relayer.Event, <-chan error) {
	outCh := make(chan *relayer.Event, 10) //nolint:mnd // small buffer to reduce blocking between poller and processor
	errCh := make(chan error, 1)

	go func() {
		defer close(outCh)
		defer close(errCh)

		var fromBlock uint64
		if offset != "" && offset != relayer.OffsetBegin {
			n, err := strconv.ParseUint(offset, 10, 64)
			if err != nil {
				errCh <- fmt.Errorf("invalid ethereum offset %q: %w", offset, err)
				return
			}
			fromBlock = n
		}

		emit := func(ev *relayer.Event) error {
			select {
			case outCh <- ev:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		err := s.client.WatchDepositEvents(ctx, fromBlock, func(event *ethereum.DepositEvent) error {
			// A checkpoint carries scan progress, not a deposit. It rides the same
			// ordered channel behind that slice's deposits, so the processor persists
			// the block only once those deposits are processed.
			if event.Checkpoint {
				return emit(&relayer.Event{
					SourceChain:       relayer.ChainEthereum,
					SourceBlockNumber: event.BlockNumber,
					Checkpoint:        true,
				})
			}

			s.metrics.IncEventsDetected(relayer.ChainEthereum, EventTypeDeposit)

			return emit(&relayer.Event{
				ID:                fmt.Sprintf("%s-%d", event.TxHash.Hex(), event.LogIndex),
				TransactionID:     event.TxHash.Hex(),
				SourceChain:       relayer.ChainEthereum,
				DestinationChain:  relayer.ChainCanton,
				SourceTxHash:      event.TxHash.Hex(),
				TokenAddress:      event.Token.Hex(),
				Amount:            event.Amount.String(),
				Sender:            event.Sender.Hex(),
				Recipient:         fmt.Sprintf("%x", event.CantonRecipient),
				Nonce:             event.Nonce.Int64(),
				SourceBlockNumber: event.BlockNumber,
			})
		})

		if err != nil && ctx.Err() == nil {
			errCh <- err
		}
	}()

	return outCh, errCh
}

// cantonOffsetFromEventID extracts the numeric ledger offset from a Canton event ID.
// Canton event IDs have the format "offset-nodeId" (e.g. "12345-0").
func cantonOffsetFromEventID(eventID string) string {
	parts := strings.SplitN(eventID, "-", 2)
	if len(parts) >= 1 {
		if _, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
			return parts[0]
		}
	}
	return ""
}
