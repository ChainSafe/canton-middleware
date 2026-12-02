// SPDX-License-Identifier: Apache-2.0

package engine_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"go.uber.org/zap"

	bridgesdk "github.com/chainsafe/canton-middleware/pkg/cantonsdk/bridge"
	"github.com/chainsafe/canton-middleware/pkg/ethereum"
	"github.com/chainsafe/canton-middleware/pkg/relayer"
	"github.com/chainsafe/canton-middleware/pkg/relayer/engine"
	relayermocks "github.com/chainsafe/canton-middleware/pkg/relayer/engine/mocks"
)

func TestCantonDestination_SubmitTransfer_AlreadyProcessed(t *testing.T) {
	ctx := context.Background()
	bridgeClient := relayermocks.NewCantonBridge(t)
	bridgeClient.EXPECT().IsDepositProcessed(ctx, "0xsource").Return(true, nil)

	destination := engine.NewCantonDestination(bridgeClient, relayer.ChainCanton, zap.NewNop())
	txHash, skipped, err := destination.SubmitTransfer(ctx, &relayer.Event{
		SourceTxHash: "0xsource",
		Recipient:    "fingerprint-1",
		Amount:       "1000000000000000000",
	})
	if err != nil {
		t.Fatalf("SubmitTransfer() failed: %v", err)
	}
	if !skipped {
		t.Fatalf("expected skipped=true")
	}
	if txHash != "" {
		t.Fatalf("expected empty tx hash when skipped, got %s", txHash)
	}
}

func TestCantonDestination_SubmitTransfer_Success(t *testing.T) {
	ctx := context.Background()
	bridgeClient := relayermocks.NewCantonBridge(t)

	event := &relayer.Event{
		SourceTxHash: "0xsource",
		Recipient:    "fingerprint-1",
		Amount:       "1000000000000000000",
	}

	bridgeClient.EXPECT().IsDepositProcessed(ctx, event.SourceTxHash).Return(false, nil)
	bridgeClient.EXPECT().GetPendingDeposit(ctx, event.SourceTxHash).Return(nil, nil)
	bridgeClient.EXPECT().
		CreatePendingDeposit(ctx, bridgesdk.CreatePendingDepositRequest{
			Fingerprint: event.Recipient,
			Amount:      "1",
			EvmTxHash:   event.SourceTxHash,
		}).
		Return(&bridgesdk.PendingDeposit{ContractID: "deposit-cid", MappingCID: "mapping-cid"}, nil)
	bridgeClient.EXPECT().
		ProcessDepositAndMint(ctx, bridgesdk.ProcessDepositRequest{DepositCID: "deposit-cid", MappingCID: "mapping-cid"}).
		Return(&bridgesdk.ProcessedDeposit{ContractID: "mint-cid"}, nil)

	destination := engine.NewCantonDestination(bridgeClient, relayer.ChainCanton, zap.NewNop())
	txHash, skipped, err := destination.SubmitTransfer(ctx, event)
	if err != nil {
		t.Fatalf("SubmitTransfer() failed: %v", err)
	}
	if skipped {
		t.Fatalf("expected skipped=false")
	}
	if txHash != "mint-cid" {
		t.Fatalf("unexpected tx hash: got %s want mint-cid", txHash)
	}
}

func TestCantonDestination_SubmitTransfer_CreatePendingDepositError(t *testing.T) {
	ctx := context.Background()
	bridgeClient := relayermocks.NewCantonBridge(t)

	bridgeClient.EXPECT().IsDepositProcessed(ctx, "0xsource").Return(false, nil)
	bridgeClient.EXPECT().GetPendingDeposit(ctx, "0xsource").Return(nil, nil)
	bridgeClient.EXPECT().
		CreatePendingDeposit(ctx, bridgesdk.CreatePendingDepositRequest{Fingerprint: "fp", Amount: "0", EvmTxHash: "0xsource"}).
		Return(nil, errors.New("boom"))

	destination := engine.NewCantonDestination(bridgeClient, relayer.ChainCanton, zap.NewNop())
	_, _, err := destination.SubmitTransfer(ctx, &relayer.Event{SourceTxHash: "0xsource", Recipient: "fp", Amount: "0"})
	if err == nil || !strings.Contains(err.Error(), "create pending deposit") {
		t.Fatalf("expected wrapped create pending deposit error, got %v", err)
	}
}

func TestCantonDestination_SubmitTransfer_ResumesPendingDeposit(t *testing.T) {
	ctx := context.Background()
	bridgeClient := relayermocks.NewCantonBridge(t)

	// An earlier attempt created the PendingDeposit but its mint failed: the retry
	// must mint from that PendingDeposit instead of reporting the deposit as done.
	bridgeClient.EXPECT().IsDepositProcessed(ctx, "0xsource").Return(false, nil)
	bridgeClient.EXPECT().GetPendingDeposit(ctx, "0xsource").
		Return(&bridgesdk.PendingDeposit{ContractID: "deposit-cid", MappingCID: "mapping-cid"}, nil)
	bridgeClient.EXPECT().
		ProcessDepositAndMint(ctx, bridgesdk.ProcessDepositRequest{DepositCID: "deposit-cid", MappingCID: "mapping-cid"}).
		Return(&bridgesdk.ProcessedDeposit{ContractID: "mint-cid"}, nil)

	destination := engine.NewCantonDestination(bridgeClient, relayer.ChainCanton, zap.NewNop())
	txHash, skipped, err := destination.SubmitTransfer(ctx, &relayer.Event{
		SourceTxHash: "0xsource",
		Recipient:    "fingerprint-1",
		Amount:       "1000000000000000000",
	})
	if err != nil {
		t.Fatalf("SubmitTransfer() failed: %v", err)
	}
	if skipped {
		t.Fatalf("expected skipped=false when resuming a pending deposit")
	}
	if txHash != "mint-cid" {
		t.Fatalf("unexpected tx hash: got %s want mint-cid", txHash)
	}
}

func TestCantonDestination_SubmitTransfer_ReceiptCheckErrorFailsClosed(t *testing.T) {
	ctx := context.Background()
	bridgeClient := relayermocks.NewCantonBridge(t)
	bridgeClient.EXPECT().IsDepositProcessed(ctx, "0xsource").Return(false, errors.New("ledger unavailable"))

	destination := engine.NewCantonDestination(bridgeClient, relayer.ChainCanton, zap.NewNop())
	_, skipped, err := destination.SubmitTransfer(ctx, &relayer.Event{SourceTxHash: "0xsource", Recipient: "fp", Amount: "1"})
	if err == nil || !strings.Contains(err.Error(), "check deposit receipt") {
		t.Fatalf("expected wrapped receipt check error, got %v", err)
	}
	if skipped {
		t.Fatalf("expected skipped=false on error")
	}
}

func TestCantonDestination_SubmitTransfer_PendingCheckErrorFailsClosed(t *testing.T) {
	ctx := context.Background()
	bridgeClient := relayermocks.NewCantonBridge(t)
	bridgeClient.EXPECT().IsDepositProcessed(ctx, "0xsource").Return(false, nil)
	bridgeClient.EXPECT().GetPendingDeposit(ctx, "0xsource").Return(nil, errors.New("ledger unavailable"))

	destination := engine.NewCantonDestination(bridgeClient, relayer.ChainCanton, zap.NewNop())
	_, _, err := destination.SubmitTransfer(ctx, &relayer.Event{SourceTxHash: "0xsource", Recipient: "fp", Amount: "1"})
	if err == nil || !strings.Contains(err.Error(), "check pending deposit") {
		t.Fatalf("expected wrapped pending deposit check error, got %v", err)
	}
}

func TestEthereumDestination_SubmitTransfer_InvalidAmount(t *testing.T) {
	ctx := context.Background()
	ethClient := relayermocks.NewEthereumBridgeClient(t)
	destination := engine.NewEthereumDestination(ethClient, relayer.ChainEthereum, zap.NewNop())

	_, _, err := destination.SubmitTransfer(ctx, &relayer.Event{Amount: "not-a-decimal"})
	if err == nil || !strings.Contains(err.Error(), "parse amount") {
		t.Fatalf("expected parse amount error, got %v", err)
	}
}

func TestEthereumDestination_SubmitTransfer_InvalidSourceTxHash(t *testing.T) {
	ctx := context.Background()
	ethClient := relayermocks.NewEthereumBridgeClient(t)
	destination := engine.NewEthereumDestination(ethClient, relayer.ChainEthereum, zap.NewNop())

	_, _, err := destination.SubmitTransfer(ctx, &relayer.Event{
		Amount:       "1",
		SourceTxHash: "zz",
		Recipient:    "0x1111111111111111111111111111111111111111",
		TokenAddress: "0x2222222222222222222222222222222222222222",
	})
	if err == nil || !strings.Contains(err.Error(), "decode source tx hash") {
		t.Fatalf("expected decode source tx hash error, got %v", err)
	}
}

func TestEthereumDestination_SubmitTransfer_AlreadyProcessed(t *testing.T) {
	ctx := context.Background()
	ethClient := relayermocks.NewEthereumBridgeClient(t)

	sourceHash := strings.Repeat("ab", 32)
	var cantonTxHash [32]byte
	for i := range cantonTxHash {
		cantonTxHash[i] = 0xab
	}

	ethClient.EXPECT().IsWithdrawalProcessed(ctx, cantonTxHash).Return(true, nil)

	destination := engine.NewEthereumDestination(ethClient, relayer.ChainEthereum, zap.NewNop())
	txHash, skipped, err := destination.SubmitTransfer(ctx, &relayer.Event{
		TokenAddress: "0x2222222222222222222222222222222222222222",
		Recipient:    "0x1111111111111111111111111111111111111111",
		Amount:       "1",
		Nonce:        7,
		SourceTxHash: sourceHash,
	})
	if err != nil {
		t.Fatalf("SubmitTransfer() failed: %v", err)
	}
	if !skipped {
		t.Fatalf("expected skipped=true")
	}
	if txHash != "" {
		t.Fatalf("expected empty tx hash for skipped transfer, got %s", txHash)
	}
}

// TestEthereumDestination_SubmitTransfer_ZeroNonceIsForwarded pins the shape a
// real Canton withdrawal has: no nonce upstream, so zero is forwarded. Replay
// protection is the cantonTxHash, covered by the AlreadyProcessed test above.
func TestEthereumDestination_SubmitTransfer_ZeroNonceIsForwarded(t *testing.T) {
	ctx := context.Background()
	ethClient := relayermocks.NewEthereumBridgeClient(t)

	sourceHash := strings.Repeat("ab", 32)
	var cantonTxHash [32]byte
	for i := range cantonTxHash {
		cantonTxHash[i] = 0xab
	}

	ethClient.EXPECT().IsWithdrawalProcessed(ctx, cantonTxHash).Return(false, nil)
	ethClient.EXPECT().
		WithdrawFromCanton(
			ctx,
			common.HexToAddress("0x2222222222222222222222222222222222222222"),
			common.HexToAddress("0x1111111111111111111111111111111111111111"),
			new(big.Int).SetUint64(1000000000000000000),
			big.NewInt(0),
			cantonTxHash,
		).Return(common.HexToHash("0xbeef"), nil)

	destination := engine.NewEthereumDestination(ethClient, relayer.ChainEthereum, zap.NewNop())

	// Nonce deliberately omitted, as the Canton source leaves it.
	txHash, skipped, err := destination.SubmitTransfer(ctx, &relayer.Event{
		TokenAddress: "0x2222222222222222222222222222222222222222",
		Recipient:    "0x1111111111111111111111111111111111111111",
		Amount:       "1.0",
		SourceTxHash: sourceHash,
	})
	if err != nil {
		t.Fatalf("SubmitTransfer() with no nonce failed: %v", err)
	}
	if skipped {
		t.Fatal("SubmitTransfer() reported skipped for a fresh withdrawal")
	}
	if txHash == "" {
		t.Fatal("SubmitTransfer() returned an empty tx hash")
	}
}

func TestEthereumDestination_SubmitTransfer_Success(t *testing.T) {
	ctx := context.Background()
	ethClient := relayermocks.NewEthereumBridgeClient(t)

	sourceHash := strings.Repeat("01", 32)
	var cantonTxHash [32]byte
	for i := range cantonTxHash {
		cantonTxHash[i] = 0x01
	}

	wantAmount := new(big.Int).SetUint64(1500000000000000000)

	ethClient.EXPECT().IsWithdrawalProcessed(ctx, cantonTxHash).Return(false, nil)
	ethClient.EXPECT().
		WithdrawFromCanton(
			ctx,
			common.HexToAddress("0x2222222222222222222222222222222222222222"),
			common.HexToAddress("0x1111111111111111111111111111111111111111"),
			wantAmount,
			big.NewInt(9),
			cantonTxHash,
		).Return(common.HexToHash("0x1234"), nil)

	destination := engine.NewEthereumDestination(ethClient, relayer.ChainEthereum, zap.NewNop())
	txHash, skipped, err := destination.SubmitTransfer(ctx, &relayer.Event{
		TokenAddress: "0x2222222222222222222222222222222222222222",
		Recipient:    "0x1111111111111111111111111111111111111111",
		Amount:       "1.5",
		Nonce:        9,
		SourceTxHash: sourceHash,
	})
	if err != nil {
		t.Fatalf("SubmitTransfer() failed: %v", err)
	}
	if skipped {
		t.Fatalf("expected skipped=false")
	}
	if txHash != common.HexToHash("0x1234").Hex() {
		t.Fatalf("unexpected tx hash: got %s want %s", txHash, common.HexToHash("0x1234").Hex())
	}
}

func TestEthereumDestination_SubmitTransfer_PendingReleaseReturnsHash(t *testing.T) {
	ctx := context.Background()
	ethClient := relayermocks.NewEthereumBridgeClient(t)

	var cantonTxHash [32]byte
	for i := range cantonTxHash {
		cantonTxHash[i] = 0xab
	}
	release := common.HexToHash("0xbeef")

	ethClient.EXPECT().IsWithdrawalProcessed(ctx, cantonTxHash).Return(false, nil)
	ethClient.EXPECT().WithdrawFromCanton(ctx, mock.Anything, mock.Anything, mock.Anything, mock.Anything, cantonTxHash).
		Return(release, &ethereum.PendingReleaseError{TxHash: release, Err: context.DeadlineExceeded})

	destination := engine.NewEthereumDestination(ethClient, relayer.ChainEthereum, zap.NewNop())
	txHash, skipped, err := destination.SubmitTransfer(ctx, &relayer.Event{
		TokenAddress: "0x2222222222222222222222222222222222222222",
		Recipient:    "0x1111111111111111111111111111111111111111",
		Amount:       "1",
		SourceTxHash: strings.Repeat("ab", 32),
	})
	if err == nil || skipped {
		t.Fatalf("expected an error for an unconfirmed release, got skipped=%v err=%v", skipped, err)
	}
	if txHash != release.Hex() {
		t.Fatalf("expected the pending release hash %s, got %q", release.Hex(), txHash)
	}
}
