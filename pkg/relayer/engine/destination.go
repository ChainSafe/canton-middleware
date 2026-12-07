// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"go.uber.org/zap"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	canton "github.com/chainsafe/canton-middleware/pkg/cantonsdk/bridge"
	"github.com/chainsafe/canton-middleware/pkg/ethereum"
	"github.com/chainsafe/canton-middleware/pkg/relayer"
)

const decimalPlaces = 18

// cantonDecimalPlaces is the scale of Daml's Decimal (Numeric 10).
const cantonDecimalPlaces = 10

// CantonDestination implements Destination for the Canton ledger.
type CantonDestination struct {
	client  canton.Bridge
	chainID string
	logger  *zap.Logger
}

// NewCantonDestination creates a new Canton destination.
func NewCantonDestination(client canton.Bridge, chainID string, logger *zap.Logger) *CantonDestination {
	return &CantonDestination{
		client:  client,
		chainID: chainID,
		logger:  logger,
	}
}

// GetChainID returns the chain identifier.
func (d *CantonDestination) GetChainID() string { return d.chainID }

// SubmitTransfer deposits EVM tokens on Canton (creates and processes a PendingDeposit).
func (d *CantonDestination) SubmitTransfer(ctx context.Context, event *relayer.Event) (string, bool, error) {
	const base10 = 10
	amount, ok := new(big.Int).SetString(event.Amount, base10)
	if !ok {
		return "", false, fmt.Errorf("invalid amount %q", event.Amount)
	}
	amountStr := bigIntToDecimal(amount, decimalPlaces)

	// Fail closed: proceeding without knowing whether the deposit was minted risks a second mint.
	state, err := d.client.GetDepositState(ctx, event.SourceTxHash)
	if err != nil {
		return "", false, fmt.Errorf("check deposit state: %w", err)
	}
	if state.Minted {
		return "", true, nil
	}

	// A PendingDeposit left by an earlier attempt whose mint failed is finished, not recreated.
	pendingDeposit := state.Pending
	if pendingDeposit == nil {
		// The command ID is fixed per deposit event, so the ledger rejects a second
		// creation by a concurrent attempt instead of letting both mint.
		pendingDeposit, err = d.client.CreatePendingDeposit(ctx, canton.CreatePendingDepositRequest{
			Fingerprint: event.Recipient,
			Amount:      amountStr,
			EvmTxHash:   event.SourceTxHash,
			CommandID:   depositCommandID(event.ID),
		})
		if err != nil {
			return "", false, fmt.Errorf("create pending deposit: %w", err)
		}
	} else {
		d.logger.Info("Resuming deposit from existing PendingDeposit",
			zap.String("source_tx_hash", event.SourceTxHash),
			zap.String("pending_deposit_cid", pendingDeposit.ContractID))
	}

	deposit, err := d.client.ProcessDepositAndMint(ctx, canton.ProcessDepositRequest{
		DepositCID: pendingDeposit.ContractID,
		MappingCID: pendingDeposit.MappingCID,
	})
	if err != nil {
		return "", false, fmt.Errorf("process deposit and mint: %w", err)
	}

	return deposit.ContractID, false, nil
}

// EthereumDestination implements Destination for Ethereum.
type EthereumDestination struct {
	client  EthereumBridgeClient
	chainID string
	logger  *zap.Logger
}

// NewEthereumDestination creates a new Ethereum destination.
func NewEthereumDestination(client EthereumBridgeClient, chainID string, logger *zap.Logger) *EthereumDestination {
	return &EthereumDestination{
		client:  client,
		chainID: chainID,
		logger:  logger,
	}
}

// GetChainID returns the chain identifier.
func (d *EthereumDestination) GetChainID() string { return d.chainID }

// SubmitTransfer releases tokens on Ethereum for a Canton withdrawal event.
func (d *EthereumDestination) SubmitTransfer(ctx context.Context, event *relayer.Event) (string, bool, error) {
	tokenAddress := common.HexToAddress(event.TokenAddress)
	recipientAddr := common.HexToAddress(event.Recipient)

	amount, err := decimalToBigInt(event.Amount, decimalPlaces)
	if err != nil {
		return "", false, fmt.Errorf("parse amount: %w", err)
	}

	cantonTxHash, err := withdrawalReplayKey(event.SourceTxHash)
	if err != nil {
		return "", false, fmt.Errorf("decode source tx hash: %w", err)
	}

	alreadyProcessed, err := d.client.IsWithdrawalProcessed(ctx, cantonTxHash)
	if err != nil {
		d.logger.Warn("Failed to check if withdrawal is already processed, continuing",
			zap.String("source_tx_hash", event.SourceTxHash), zap.Error(err))
	} else if alreadyProcessed {
		return "", true, nil
	}

	txHash, err := d.client.WithdrawFromCanton(
		ctx,
		tokenAddress,
		recipientAddr,
		amount,
		// Always zero here, by design: the contract emits this and never reads it.
		// Replay protection is processedCantonTxs, keyed on cantonTxHash.
		// See "Replay protection on the bridge contract" in docs/ARCHITECTURE.md.
		big.NewInt(event.Nonce),
		cantonTxHash,
	)
	if err != nil {
		var pending *ethereum.PendingReleaseError
		if errors.As(err, &pending) {
			return pending.TxHash.Hex(), false, fmt.Errorf("withdraw from canton on EVM: %w", err)
		}
		return "", false, fmt.Errorf("withdraw from canton on EVM: %w", err)
	}

	return txHash.Hex(), false, nil
}

// withdrawalReplayKey derives the bridge contract's processedCantonTxs key for a
// withdrawal from its WithdrawalEvent contract ID (first 32 bytes).
func withdrawalReplayKey(withdrawalContractID string) ([32]byte, error) {
	var key [32]byte
	b, err := hex.DecodeString(withdrawalContractID)
	if err != nil {
		return key, err
	}
	copy(key[:], b)
	return key, nil
}

// depositCommandID is the Ledger API command ID for creating the PendingDeposit
// of a deposit event (ID "<txHash>-<logIndex>").
func depositCommandID(eventID string) string {
	return "relayer-deposit-" + eventID
}

// bigIntToDecimal converts a wei big.Int to a Daml decimal string with the given decimal places.
func bigIntToDecimal(amount *big.Int, decimals int32) string {
	// Canton rejects a value with more decimals than Decimal holds, so anything
	// finer is dropped: that remainder is not minted and stays in the bridge.
	d := decimal.NewFromBigInt(amount, -decimals).Truncate(cantonDecimalPlaces)
	return d.String()
}

// decimalToBigInt converts a Daml decimal string to a wei big.Int with the given decimal places.
func decimalToBigInt(s string, decimals int32) (*big.Int, error) {
	d, err := decimal.NewFromString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid decimal format: %w", err)
	}
	return d.Mul(decimal.New(1, decimals)).BigInt(), nil
}
