// SPDX-License-Identifier: Apache-2.0

package service_test

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	apperr "github.com/chainsafe/canton-middleware/pkg/app/errors"
	"github.com/chainsafe/canton-middleware/pkg/ethrpc"
	"github.com/chainsafe/canton-middleware/pkg/ethrpc/service"
	"github.com/chainsafe/canton-middleware/pkg/ethrpc/service/mocks"
	"github.com/chainsafe/canton-middleware/pkg/token"
	"github.com/chainsafe/canton-middleware/pkg/user/whitelist"
	wlmocks "github.com/chainsafe/canton-middleware/pkg/user/whitelist/mocks"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// defaultCfg returns a minimal EthRPCConfig suitable for unit tests.
func defaultCfg() *ethrpc.Config {
	return &ethrpc.Config{
		ChainID:        31337,
		RequestTimeout: 30 * time.Second,
	}
}

// newSvc creates a real ethService backed by the supplied (possibly nil)
// dependencies, with a whitelist that allows any sender. The expectation is
// optional (.Maybe) so tests that never reach SendRawTransaction don't need to
// set one; see newSvcWithWhitelist when the whitelist behavior is under test.
func newSvc(t *testing.T, cfg *ethrpc.Config, store service.Store, tokenSvc service.TokenService) service.Service {
	t.Helper()
	wl := wlmocks.NewChecker(t)
	wl.EXPECT().IsWhitelisted(mock.Anything, mock.Anything).Return(true, nil).Maybe()
	return service.NewService(cfg, store, tokenSvc, wl)
}

// newSvcWithWhitelist creates a service backed by the supplied whitelist checker.
func newSvcWithWhitelist(
	t *testing.T, cfg *ethrpc.Config, store service.Store, tokenSvc service.TokenService, wl whitelist.Checker,
) service.Service {
	t.Helper()
	return service.NewService(cfg, store, tokenSvc, wl)
}

// ─── ChainID ──────────────────────────────────────────────────────────────────

func TestService_ChainID(t *testing.T) {
	cfg := defaultCfg()
	cfg.ChainID = 12345
	svc := newSvc(t, cfg, nil, nil)
	assert.Equal(t, hexutil.Uint64(12345), svc.ChainID(context.Background()))
}

// ─── BlockNumber ──────────────────────────────────────────────────────────────

func TestService_BlockNumber(t *testing.T) {
	t.Run("adds 12-block confirmation buffer to latest", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(100), nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.BlockNumber(context.Background())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, uint64(got), uint64(112)) // 100 + confirmationBufferBlocks
	})

	t.Run("store error propagates", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(0), errors.New("db down"))
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.BlockNumber(context.Background())
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})
}

// ─── GasPrice ─────────────────────────────────────────────────────────────────

// Gas is fixed at 0 in code (not configurable). See TestService_ZeroGas for the
// MetaMask-compatibility rationale.
func TestService_GasPrice(t *testing.T) {
	got, err := newSvc(t, defaultCfg(), nil, nil).GasPrice(context.Background())
	require.NoError(t, err)
	assert.Equal(t, big.NewInt(0), got.ToInt())
}

// ─── MaxPriorityFeePerGas ─────────────────────────────────────────────────────

func TestService_MaxPriorityFeePerGas(t *testing.T) {
	got, err := newSvc(t, defaultCfg(), nil, nil).MaxPriorityFeePerGas(context.Background())
	require.NoError(t, err)
	assert.Equal(t, big.NewInt(0), got.ToInt())
}

// ─── Zero gas (MetaMask compatibility) ────────────────────────────────────────

// TestService_ZeroGas locks in the MetaMask-compatibility contract: gas is fixed
// at 0 across every fee surface a wallet reads, so a zero native balance
// satisfies MetaMask's `balance >= value + gas*price` pre-flight check for the
// zero-value ERC-20 transfers this facade accepts. A non-zero gas price would
// make MetaMask reject transfers with "insufficient funds for gas".
func TestService_ZeroGas(t *testing.T) {
	blockNum := hexutil.Uint64(42)
	got, err := newSvc(t, defaultCfg(), nil, nil).
		GetBlockByNumber(context.Background(), ethrpc.BlockNumberOrHash{BlockNumber: &blockNum}, false)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, big.NewInt(0), got.BaseFeePerGas.ToInt())
}

// ─── EstimateGas ──────────────────────────────────────────────────────────────

func TestService_EstimateGas(t *testing.T) {
	got, err := newSvc(t, defaultCfg(), nil, nil).EstimateGas(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, hexutil.Uint64(service.DefaultGasLimit), got)
}

// ─── GetBalance ───────────────────────────────────────────────────────────────

func TestService_GetBalance(t *testing.T) {
	addr := common.HexToAddress("0xAAAA000000000000000000000000000000000001")
	want := big.NewInt(5_000_000_000_000_000_000)

	t.Run("success", func(t *testing.T) {
		mockNative := mocks.NewNative(t)
		mockNative.EXPECT().GetBalance(mock.Anything, addr).Return(*want, nil)
		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().Native().Return(mockNative)
		svc := newSvc(t, defaultCfg(), nil, mockTokenSvc)

		got, err := svc.GetBalance(context.Background(), addr)
		require.NoError(t, err)
		assert.Equal(t, want, got.ToInt())
	})

	t.Run("token service error propagates", func(t *testing.T) {
		mockNative := mocks.NewNative(t)
		mockNative.EXPECT().GetBalance(mock.Anything, addr).Return(big.Int{}, errors.New("unavailable"))
		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().Native().Return(mockNative)
		svc := newSvc(t, defaultCfg(), nil, mockTokenSvc)

		_, err := svc.GetBalance(context.Background(), addr)
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})
}

// ─── GetTransactionCount ──────────────────────────────────────────────────────

func TestService_GetTransactionCount(t *testing.T) {
	addr := common.HexToAddress("0xAAAA000000000000000000000000000000000001")

	t.Run("returns nonce from store", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransactionCount(mock.Anything, addr.Hex()).Return(uint64(5), nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetTransactionCount(context.Background(), addr)
		require.NoError(t, err)
		assert.Equal(t, hexutil.Uint64(5), got)
	})

	t.Run("zero for new account", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransactionCount(mock.Anything, addr.Hex()).Return(uint64(0), nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetTransactionCount(context.Background(), addr)
		require.NoError(t, err)
		assert.Equal(t, hexutil.Uint64(0), got)
	})

	t.Run("store error propagates", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransactionCount(mock.Anything, addr.Hex()).Return(uint64(0), errors.New("db down"))
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetTransactionCount(context.Background(), addr)
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})
}

// ─── GetCode ──────────────────────────────────────────────────────────────────

func TestService_GetCode(t *testing.T) {
	supportedAddr := common.HexToAddress("0x1000000000000000000000000000000000000001")
	unknownAddr := common.HexToAddress("0x9999999999999999999999999999999999999999")

	t.Run("supported token address returns stub bytecode", func(t *testing.T) {
		mockERC20 := mocks.NewERC20(t)
		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(supportedAddr).Return(mockERC20, nil)
		svc := newSvc(t, defaultCfg(), nil, mockTokenSvc)

		got, err := svc.GetCode(context.Background(), supportedAddr)
		require.NoError(t, err)
		assert.Equal(t, hexutil.Bytes{0x60, 0x80}, got)
	})

	t.Run("unsupported token address returns empty", func(t *testing.T) {
		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(unknownAddr).Return(nil, errors.New("unsupported token"))
		svc := newSvc(t, defaultCfg(), nil, mockTokenSvc)

		got, err := svc.GetCode(context.Background(), unknownAddr)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("nil token service returns empty", func(t *testing.T) {
		svc := newSvc(t, defaultCfg(), nil, nil)

		got, err := svc.GetCode(context.Background(), unknownAddr)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

// ─── Syncing ──────────────────────────────────────────────────────────────────

func TestService_Syncing(t *testing.T) {
	svc := newSvc(t, defaultCfg(), nil, nil)
	assert.False(t, svc.Syncing(context.Background()))
}

// ─── SendRawTransaction ───────────────────────────────────────────────────────

// erc20WithDecimals returns an ERC20 mock that only answers Decimals, which
// SendRawTransaction reads to check the amount's precision.
func erc20WithDecimals(t *testing.T, decimals uint8) *mocks.ERC20 {
	t.Helper()
	m := mocks.NewERC20(t)
	m.EXPECT().Decimals(mock.Anything).Return(decimals)
	return m
}

func TestService_SendRawTransaction(t *testing.T) {
	chainID := big.NewInt(31337)
	tokenAddr := common.HexToAddress("0x1000000000000000000000000000000000000001")
	recipient := common.HexToAddress("0x3000000000000000000000000000000000000003")
	amount := big.NewInt(42_000_000_000_000_000)

	t.Run("returns hash immediately after inserting pending mempool entry", func(t *testing.T) {
		payload, expectedHash := buildSignedTransferTx(t, chainID, tokenAddr, recipient, amount)

		store := mocks.NewStore(t)
		store.EXPECT().InsertMempoolEntry(mock.Anything, mock.MatchedBy(func(entry *ethrpc.MempoolEntry) bool {
			return entry != nil && entry.RecipientAddress == recipient.Hex() && entry.ContractAddress == tokenAddr.Hex()
		})).Return(nil)

		// ERC20() is called only as a whitelist check; the actual TransferFrom
		// happens asynchronously in the submitter, not here.
		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(tokenAddr).Return(erc20WithDecimals(t, 18), nil)

		svc := newSvc(t, defaultCfg(), store, mockTokenSvc)
		got, err := svc.SendRawTransaction(context.Background(), hexutil.Bytes(payload))
		require.NoError(t, err)
		assert.Equal(t, expectedHash, got)
	})

	t.Run("unsupported contract returns BadRequestError without touching mempool", func(t *testing.T) {
		unsupportedAddr := common.HexToAddress("0x9999999999999999999999999999999999999999")
		payload, _ := buildSignedTransferTx(t, chainID, unsupportedAddr, recipient, amount)

		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(unsupportedAddr).Return(nil, errors.New("token not supported"))

		// Store mock with no expectations — must not be called when whitelist rejects.
		store := mocks.NewStore(t)

		svc := newSvc(t, defaultCfg(), store, mockTokenSvc)
		_, err := svc.SendRawTransaction(context.Background(), hexutil.Bytes(payload))
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDataError))
		store.AssertNotCalled(t, "InsertMempoolEntry", mock.Anything, mock.Anything)
	})

	t.Run("amount finer than Canton's 10 decimals is rejected without touching mempool", func(t *testing.T) {
		// 0.5 tokens plus one base unit of an 18-decimal token.
		fine := new(big.Int).Add(big.NewInt(500_000_000_000_000_000), big.NewInt(1))
		payload, _ := buildSignedTransferTx(t, chainID, tokenAddr, recipient, fine)

		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(tokenAddr).Return(erc20WithDecimals(t, 18), nil)

		// Store mock with no expectations: nothing may be queued.
		store := mocks.NewStore(t)

		svc := newSvc(t, defaultCfg(), store, mockTokenSvc)
		_, err := svc.SendRawTransaction(context.Background(), hexutil.Bytes(payload))
		require.ErrorIs(t, err, token.ErrAmountTooPrecise)
		assert.True(t, apperr.Is(err, apperr.CategoryDataError))
		assert.Contains(t, err.Error(), "0.500000000000000001")
	})

	t.Run("zero amount is rejected without touching mempool", func(t *testing.T) {
		payload, _ := buildSignedTransferTx(t, chainID, tokenAddr, recipient, big.NewInt(0))

		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(tokenAddr).Return(erc20WithDecimals(t, 18), nil)

		// Store mock with no expectations: nothing may be queued.
		store := mocks.NewStore(t)

		svc := newSvc(t, defaultCfg(), store, mockTokenSvc)
		_, err := svc.SendRawTransaction(context.Background(), hexutil.Bytes(payload))
		require.ErrorIs(t, err, token.ErrNonPositiveAmount)
		assert.True(t, apperr.Is(err, apperr.CategoryDataError))
	})

	t.Run("token with at most 10 decimals accepts any amount", func(t *testing.T) {
		// One base unit of a 6-decimal token such as USDCx.
		payload, expectedHash := buildSignedTransferTx(t, chainID, tokenAddr, recipient, big.NewInt(1))

		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(tokenAddr).Return(erc20WithDecimals(t, 6), nil)

		store := mocks.NewStore(t)
		store.EXPECT().InsertMempoolEntry(mock.Anything, mock.Anything).Return(nil)

		svc := newSvc(t, defaultCfg(), store, mockTokenSvc)
		got, err := svc.SendRawTransaction(context.Background(), hexutil.Bytes(payload))
		require.NoError(t, err)
		assert.Equal(t, expectedHash, got)
	})

	t.Run("InsertMempoolEntry error propagates as DependencyFailure", func(t *testing.T) {
		payload, _ := buildSignedTransferTx(t, chainID, tokenAddr, recipient, amount)

		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(tokenAddr).Return(erc20WithDecimals(t, 18), nil)

		store := mocks.NewStore(t)
		store.EXPECT().InsertMempoolEntry(mock.Anything, mock.Anything).Return(errors.New("db error"))

		svc := newSvc(t, defaultCfg(), store, mockTokenSvc)
		_, err := svc.SendRawTransaction(context.Background(), hexutil.Bytes(payload))
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})

	t.Run("whitelisted sender is accepted", func(t *testing.T) {
		payload, expectedHash := buildSignedTransferTx(t, chainID, tokenAddr, recipient, amount)

		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(tokenAddr).Return(erc20WithDecimals(t, 18), nil)

		store := mocks.NewStore(t)
		store.EXPECT().InsertMempoolEntry(mock.Anything, mock.Anything).Return(nil)

		wl := wlmocks.NewChecker(t)
		wl.EXPECT().IsWhitelisted(mock.Anything, mock.Anything).Return(true, nil).Once()

		svc := newSvcWithWhitelist(t, defaultCfg(), store, mockTokenSvc, wl)
		got, err := svc.SendRawTransaction(context.Background(), hexutil.Bytes(payload))
		require.NoError(t, err)
		assert.Equal(t, expectedHash, got)
	})

	t.Run("non-whitelisted sender is rejected without touching mempool or token service", func(t *testing.T) {
		payload, _ := buildSignedTransferTx(t, chainID, tokenAddr, recipient, amount)

		// Neither the token service nor the store may be consulted once the
		// sender fails the whitelist — leave both bare with no expectations.
		mockTokenSvc := mocks.NewTokenService(t)
		store := mocks.NewStore(t)

		wl := wlmocks.NewChecker(t)
		wl.EXPECT().IsWhitelisted(mock.Anything, mock.Anything).Return(false, nil).Once()

		svc := newSvcWithWhitelist(t, defaultCfg(), store, mockTokenSvc, wl)
		_, err := svc.SendRawTransaction(context.Background(), hexutil.Bytes(payload))
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryForbidden))
	})

	t.Run("whitelist lookup error propagates as DependencyFailure", func(t *testing.T) {
		payload, _ := buildSignedTransferTx(t, chainID, tokenAddr, recipient, amount)

		mockTokenSvc := mocks.NewTokenService(t)
		store := mocks.NewStore(t)

		wl := wlmocks.NewChecker(t)
		wl.EXPECT().IsWhitelisted(mock.Anything, mock.Anything).Return(false, errors.New("db down")).Once()

		svc := newSvcWithWhitelist(t, defaultCfg(), store, mockTokenSvc, wl)
		_, err := svc.SendRawTransaction(context.Background(), hexutil.Bytes(payload))
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})

	t.Run("does not call Canton TransferFrom synchronously", func(t *testing.T) {
		// Regression guard: the whole point of the async path is that
		// SendRawTransaction must never wait on Canton. If ERC20.TransferFrom
		// ever gets wired back in here, this test will fail because the mock
		// expects only Decimals, a config read for the precision check.
		payload, _ := buildSignedTransferTx(t, chainID, tokenAddr, recipient, amount)

		mockERC20 := erc20WithDecimals(t, 18)
		// No TransferFrom expectation — calling it would fail the mock.

		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(tokenAddr).Return(mockERC20, nil)

		store := mocks.NewStore(t)
		store.EXPECT().InsertMempoolEntry(mock.Anything, mock.Anything).Return(nil)

		svc := newSvc(t, defaultCfg(), store, mockTokenSvc)
		_, err := svc.SendRawTransaction(context.Background(), hexutil.Bytes(payload))
		require.NoError(t, err)
	})
}

// ─── GetTransactionReceipt ────────────────────────────────────────────────────

func TestService_GetTransactionReceipt(t *testing.T) {
	txHash := common.HexToHash("0xaabb000000000000000000000000000000000000000000000000000000000001")
	from := common.HexToAddress("0xAAAA000000000000000000000000000000000001")
	to := common.HexToAddress("0xBBBB000000000000000000000000000000000001")
	blockHashBytes := common.HexToHash("0x1111000000000000000000000000000000000000000000000000000000000001").Bytes()

	row := &ethrpc.EvmTransaction{
		TxHash:      txHash.Bytes(),
		FromAddress: from.Hex(),
		ToAddress:   to.Hex(),
		Nonce:       3,
		Status:      1,
		BlockNumber: 42,
		BlockHash:   blockHashBytes,
		TxIndex:     0,
		GasUsed:     21000,
	}

	t.Run("found returns receipt with correct fields", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransaction(mock.Anything, txHash.Bytes()).Return(row, nil)
		store.EXPECT().GetEvmLogsByTxHash(mock.Anything, txHash.Bytes()).Return(nil, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetTransactionReceipt(context.Background(), txHash)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, txHash, got.TransactionHash)
		assert.Equal(t, hexutil.Uint64(42), got.BlockNumber)
		assert.Equal(t, hexutil.Uint64(1), got.Status)
		assert.Equal(t, hexutil.Uint64(21000), got.GasUsed)
		assert.Equal(t, from, got.From)
		assert.Equal(t, &to, got.To)
		assert.Empty(t, got.Logs)
	})

	t.Run("includes canton update id when known", func(t *testing.T) {
		withUpdate := *row
		withUpdate.CantonUpdateID = "canton-update-1"
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransaction(mock.Anything, txHash.Bytes()).Return(&withUpdate, nil)
		store.EXPECT().GetEvmLogsByTxHash(mock.Anything, txHash.Bytes()).Return(nil, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetTransactionReceipt(context.Background(), txHash)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "canton-update-1", got.CantonUpdateID)
	})

	t.Run("not found returns nil", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransaction(mock.Anything, txHash.Bytes()).Return(nil, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetTransactionReceipt(context.Background(), txHash)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("failed mined entry returns status=0 receipt with revert reason", func(t *testing.T) {
		// After the async refactor, failed mempool entries get mined as status=0
		// EVM transactions with ErrorMessage set. The receipt must surface both
		// the failure status and the human-readable cause so wallets can show
		// it to the user instead of polling forever.
		failedRow := &ethrpc.EvmTransaction{
			TxHash:       txHash.Bytes(),
			FromAddress:  from.Hex(),
			ToAddress:    to.Hex(),
			Nonce:        4,
			Status:       0,
			BlockNumber:  43,
			BlockHash:    blockHashBytes,
			TxIndex:      0,
			GasUsed:      21000,
			ErrorMessage: "canton transfer failed: insufficient balance",
		}

		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransaction(mock.Anything, txHash.Bytes()).Return(failedRow, nil)
		store.EXPECT().GetEvmLogsByTxHash(mock.Anything, txHash.Bytes()).Return(nil, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetTransactionReceipt(context.Background(), txHash)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, hexutil.Uint64(0), got.Status)
		assert.Equal(t, failedRow.ErrorMessage, got.RevertReason)
	})

	t.Run("store error propagates", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransaction(mock.Anything, txHash.Bytes()).Return(nil, errors.New("db error"))
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetTransactionReceipt(context.Background(), txHash)
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})

	t.Run("GetEvmLogsByTxHash error propagates", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransaction(mock.Anything, txHash.Bytes()).Return(row, nil)
		store.EXPECT().GetEvmLogsByTxHash(mock.Anything, txHash.Bytes()).Return(nil, errors.New("db error"))
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetTransactionReceipt(context.Background(), txHash)
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})
}

// ─── GetTransactionByHash ─────────────────────────────────────────────────────

func TestService_GetTransactionByHash(t *testing.T) {
	txHash := common.HexToHash("0xaabb000000000000000000000000000000000000000000000000000000000002")
	from := common.HexToAddress("0xAAAA000000000000000000000000000000000002")
	to := common.HexToAddress("0xBBBB000000000000000000000000000000000002")
	blockHashBytes := common.HexToHash("0x2222000000000000000000000000000000000000000000000000000000000002").Bytes()

	row := &ethrpc.EvmTransaction{
		TxHash:      txHash.Bytes(),
		FromAddress: from.Hex(),
		ToAddress:   to.Hex(),
		Nonce:       7,
		Status:      1,
		BlockNumber: 99,
		BlockHash:   blockHashBytes,
		TxIndex:     2,
		GasUsed:     21000,
		Input:       []byte{0x01, 0x02, 0x03},
	}

	t.Run("found returns transaction with correct fields", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransaction(mock.Anything, txHash.Bytes()).Return(row, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetTransactionByHash(context.Background(), txHash)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, txHash, got.Hash)
		assert.Equal(t, hexutil.Uint64(7), got.Nonce)
		assert.Equal(t, hexutil.Uint64(99), *got.BlockNumber)
		assert.Equal(t, from, got.From)
		assert.Equal(t, &to, got.To)
	})

	t.Run("not found returns nil", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransaction(mock.Anything, txHash.Bytes()).Return(nil, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetTransactionByHash(context.Background(), txHash)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("store error propagates", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmTransaction(mock.Anything, txHash.Bytes()).Return(nil, errors.New("db error"))
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetTransactionByHash(context.Background(), txHash)
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})
}

// ─── Call ─────────────────────────────────────────────────────────────────────

func TestService_Call(t *testing.T) {
	contractAddr := common.HexToAddress("0x1000000000000000000000000000000000000001")
	accountAddr := common.HexToAddress("0x2000000000000000000000000000000000000002")
	spenderAddr := common.HexToAddress("0x3000000000000000000000000000000000000003")
	parsedABI := mustParseERC20ABI(t)

	// callArgs wraps raw calldata into a CallArgs targeting contractAddr.
	makeCallArgs := func(calldata []byte) *ethrpc.CallArgs {
		data := hexutil.Bytes(calldata)
		return &ethrpc.CallArgs{To: &contractAddr, Data: &data}
	}

	// setupCallSvc creates a service whose TokenService.ERC20() returns mockERC20.
	setupCallSvc := func(t *testing.T, mockERC20 *mocks.ERC20) service.Service {
		t.Helper()
		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(contractAddr).Return(mockERC20, nil)
		return newSvc(t, defaultCfg(), nil, mockTokenSvc)
	}

	t.Run("balanceOf returns ABI-encoded balance", func(t *testing.T) {
		balance := big.NewInt(123_000_000_000_000_000)
		calldata, err := parsedABI.Pack("balanceOf", accountAddr)
		require.NoError(t, err)

		mockERC20 := mocks.NewERC20(t)
		mockERC20.EXPECT().BalanceOf(mock.Anything, accountAddr).Return(*balance)
		svc := setupCallSvc(t, mockERC20)

		got, err := svc.Call(context.Background(), makeCallArgs(calldata))
		require.NoError(t, err)
		require.NotEmpty(t, got)
	})

	t.Run("decimals returns ABI-encoded uint8", func(t *testing.T) {
		calldata, err := parsedABI.Pack("decimals")
		require.NoError(t, err)

		mockERC20 := mocks.NewERC20(t)
		mockERC20.EXPECT().Decimals(mock.Anything).Return(uint8(18))
		svc := setupCallSvc(t, mockERC20)

		got, err := svc.Call(context.Background(), makeCallArgs(calldata))
		require.NoError(t, err)
		require.NotEmpty(t, got)
	})

	t.Run("symbol returns ABI-encoded string", func(t *testing.T) {
		calldata, err := parsedABI.Pack("symbol")
		require.NoError(t, err)

		mockERC20 := mocks.NewERC20(t)
		mockERC20.EXPECT().Symbol(mock.Anything).Return("PROMPT")
		svc := setupCallSvc(t, mockERC20)

		got, err := svc.Call(context.Background(), makeCallArgs(calldata))
		require.NoError(t, err)
		require.NotEmpty(t, got)
	})

	t.Run("name returns ABI-encoded string", func(t *testing.T) {
		calldata, err := parsedABI.Pack("name")
		require.NoError(t, err)

		mockERC20 := mocks.NewERC20(t)
		mockERC20.EXPECT().Name(mock.Anything).Return("Prompt Token")
		svc := setupCallSvc(t, mockERC20)

		got, err := svc.Call(context.Background(), makeCallArgs(calldata))
		require.NoError(t, err)
		require.NotEmpty(t, got)
	})

	t.Run("totalSupply returns ABI-encoded uint256", func(t *testing.T) {
		supply := big.NewInt(1_000_000_000_000_000_000)
		calldata, err := parsedABI.Pack("totalSupply")
		require.NoError(t, err)

		mockERC20 := mocks.NewERC20(t)
		mockERC20.EXPECT().TotalSupply(mock.Anything).Return(*supply, nil)
		svc := setupCallSvc(t, mockERC20)

		got, err := svc.Call(context.Background(), makeCallArgs(calldata))
		require.NoError(t, err)
		require.NotEmpty(t, got)
	})

	t.Run("totalSupply that is not known is an error, not zero", func(t *testing.T) {
		calldata, err := parsedABI.Pack("totalSupply")
		require.NoError(t, err)

		mockERC20 := mocks.NewERC20(t)
		cause := errors.New(`Get "http://usdcx-registry:8090/...": connection refused`)
		mockERC20.EXPECT().TotalSupply(mock.Anything).Return(big.Int{}, cause)
		svc := setupCallSvc(t, mockERC20)

		got, err := svc.Call(context.Background(), makeCallArgs(calldata))
		assert.Nil(t, got)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
		// The caller is not told which internal host failed.
		require.EqualError(t, err, "dependency failure: total supply unavailable")
	})

	t.Run("allowance returns ABI-encoded uint256", func(t *testing.T) {
		allowance := big.NewInt(500_000_000)
		calldata, err := parsedABI.Pack("allowance", accountAddr, spenderAddr)
		require.NoError(t, err)

		mockERC20 := mocks.NewERC20(t)
		mockERC20.EXPECT().Allowance(mock.Anything, accountAddr, spenderAddr).Return(*allowance)
		svc := setupCallSvc(t, mockERC20)

		got, err := svc.Call(context.Background(), makeCallArgs(calldata))
		require.NoError(t, err)
		require.NotEmpty(t, got)
	})

	t.Run("unsupported contract returns BadRequestError", func(t *testing.T) {
		unsupportedAddr := common.HexToAddress("0x9999999999999999999999999999999999999999")
		data := hexutil.Bytes([]byte{0x01, 0x02, 0x03, 0x04})
		args := &ethrpc.CallArgs{To: &unsupportedAddr, Data: &data}

		mockTokenSvc := mocks.NewTokenService(t)
		mockTokenSvc.EXPECT().ERC20(unsupportedAddr).Return(nil, errors.New("token not supported"))
		svc := newSvc(t, defaultCfg(), nil, mockTokenSvc)

		_, err := svc.Call(context.Background(), args)
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDataError))
	})

	t.Run("nil args returns error", func(t *testing.T) {
		// No tokenService needed: nil check fires before ERC20() is called.
		svc := newSvc(t, defaultCfg(), nil, nil)
		_, err := svc.Call(context.Background(), nil)
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDataError))
	})

	t.Run("calldata shorter than selector returns error", func(t *testing.T) {
		// tokenService.ERC20 is called before length check in service.go.
		mockERC20 := mocks.NewERC20(t)
		svc := setupCallSvc(t, mockERC20)
		_, err := svc.Call(context.Background(), makeCallArgs([]byte{0x01, 0x02}))
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDataError))
	})

	t.Run("unsupported ERC20 method returns error", func(t *testing.T) {
		// `approve` is in the ABI but not in the service's switch.
		calldata, err := parsedABI.Pack("approve", spenderAddr, big.NewInt(100))
		require.NoError(t, err)

		mockERC20 := mocks.NewERC20(t)
		svc := setupCallSvc(t, mockERC20)
		_, err = svc.Call(context.Background(), makeCallArgs(calldata))
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryNotSupported))
	})
}

// ─── GetLogs ──────────────────────────────────────────────────────────────────

func TestService_GetLogs(t *testing.T) {
	contractAddr := common.HexToAddress("0x1000000000000000000000000000000000000001")
	from, to := uint64(0), uint64(100)
	query := ethrpc.FilterQuery{
		FromBlock: &ethrpc.BlockTag{Number: &from},
		ToBlock:   &ethrpc.BlockTag{Number: &to},
		Addresses: []common.Address{contractAddr},
	}
	inRange := func(from, to uint64) any {
		return mock.MatchedBy(func(f *ethrpc.LogFilter) bool { return f.FromBlock == from && f.ToBlock == to })
	}

	t.Run("empty result encodes as an empty list", func(t *testing.T) {
		// Explicit bounds need no latest-block lookup; the strict mock fails on one.
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmLogs(mock.Anything, inRange(0, 100)).Return(nil, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetLogs(context.Background(), query)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("logs are converted and returned", func(t *testing.T) {
		txHash := common.HexToHash("0xaaaa000000000000000000000000000000000000000000000000000000000001")
		blockHash := common.HexToHash("0xbbbb000000000000000000000000000000000000000000000000000000000001")
		dbLog := &ethrpc.EvmLog{
			TxHash:      txHash.Bytes(),
			LogIndex:    0,
			Address:     contractAddr.Bytes(),
			BlockNumber: 50,
			BlockHash:   blockHash.Bytes(),
			TxIndex:     0,
		}

		store := mocks.NewStore(t)
		store.EXPECT().GetEvmLogs(mock.Anything, inRange(0, 100)).Return([]*ethrpc.EvmLog{dbLog}, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetLogs(context.Background(), query)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, contractAddr, got[0].Address)
		assert.Equal(t, txHash, got[0].TxHash)
		assert.Equal(t, uint64(50), got[0].BlockNumber)
	})

	t.Run("addresses and every topic position reach the store", func(t *testing.T) {
		other := common.HexToAddress("0x2000000000000000000000000000000000000002")
		transfer := common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")
		sender := common.HexToHash("0x000000000000000000000000000000000000000000000000000000000000dead")
		recipientA := common.HexToHash("0x00000000000000000000000000000000000000000000000000000000000000aa")
		recipientB := common.HexToHash("0x00000000000000000000000000000000000000000000000000000000000000bb")
		q := ethrpc.FilterQuery{
			Addresses: []common.Address{contractAddr, other},
			Topics:    [][]common.Hash{{transfer}, {sender}, {recipientA, recipientB}},
		}
		want := &ethrpc.LogFilter{
			Addresses: [][]byte{contractAddr.Bytes(), other.Bytes()},
			Topics:    [ethrpc.MaxLogTopics][][]byte{{transfer.Bytes()}, {sender.Bytes()}, {recipientA.Bytes(), recipientB.Bytes()}},
			FromBlock: 0,
			ToBlock:   50,
		}

		store := mocks.NewStore(t)
		store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(50), nil)
		store.EXPECT().GetEvmLogs(mock.Anything, want).Return(nil, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetLogs(context.Background(), q)
		require.NoError(t, err)
	})

	t.Run("a wildcard topic position stays empty", func(t *testing.T) {
		recipient := common.HexToHash("0x000000000000000000000000000000000000000000000000000000000000dead")
		store := mocks.NewStore(t)
		store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(50), nil)
		store.EXPECT().GetEvmLogs(mock.Anything, mock.MatchedBy(func(f *ethrpc.LogFilter) bool {
			return len(f.Topics[0]) == 0 && len(f.Topics[1]) == 0 && len(f.Topics[2]) == 1 && len(f.Topics[3]) == 0
		})).Return(nil, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetLogs(context.Background(), ethrpc.FilterQuery{Topics: [][]common.Hash{nil, nil, {recipient}}})
		require.NoError(t, err)
	})

	t.Run("blockHash replaces the block range", func(t *testing.T) {
		blockHash := common.HexToHash("0xbbbb000000000000000000000000000000000000000000000000000000000001")
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmLogs(mock.Anything, &ethrpc.LogFilter{BlockHash: blockHash.Bytes()}).Return(nil, nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetLogs(context.Background(), ethrpc.FilterQuery{BlockHash: &blockHash})
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("explicit fromBlock after toBlock is a bad request", func(t *testing.T) {
		hi, lo := uint64(32), uint64(16)
		store := mocks.NewStore(t)
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetLogs(context.Background(), ethrpc.FilterQuery{
			FromBlock: &ethrpc.BlockTag{Number: &hi},
			ToBlock:   &ethrpc.BlockTag{Number: &lo},
		})
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDataError))
		assert.Contains(t, err.Error(), "invalid block range")
	})

	// eth_blockNumber runs ahead of the latest mined block (50 here), so clients
	// send ranges like this one; they hold no logs yet rather than being invalid.
	t.Run("range ending at a tag past the latest mined block is empty", func(t *testing.T) {
		from := uint64(1000)
		store := mocks.NewStore(t)
		store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(50), nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetLogs(context.Background(), ethrpc.FilterQuery{FromBlock: &ethrpc.BlockTag{Number: &from}})
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("too many results is returned unwrapped with -32005", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(50), nil)
		store.EXPECT().GetEvmLogs(mock.Anything, mock.Anything).Return(nil, ethrpc.ErrTooManyLogs)
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetLogs(context.Background(), ethrpc.FilterQuery{})
		require.Equal(t, ethrpc.ErrTooManyLogs, err)
		coded, ok := err.(interface{ ErrorCode() int })
		require.True(t, ok)
		assert.Equal(t, -32005, coded.ErrorCode())
	})

	t.Run("direct callers get the same checks as JSON callers", func(t *testing.T) {
		blockHash := common.HexToHash("0xbbbb000000000000000000000000000000000000000000000000000000000001")
		ten := uint64(10)
		for name, q := range map[string]ethrpc.FilterQuery{
			"five topic positions":   {Topics: make([][]common.Hash, 5)},
			"blockHash with a range": {BlockHash: &blockHash, FromBlock: &ethrpc.BlockTag{Number: &ten}},
		} {
			svc := newSvc(t, defaultCfg(), mocks.NewStore(t), nil)
			_, err := svc.GetLogs(context.Background(), q)
			require.Error(t, err, name)
			assert.True(t, apperr.Is(err, apperr.CategoryDataError), name)
		}
	})

	t.Run("store error propagates", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetEvmLogs(mock.Anything, inRange(0, 100)).Return(nil, errors.New("db error"))
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetLogs(context.Background(), query)
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})

	ten := uint64(10)
	bounds := []struct {
		name             string
		query            ethrpc.FilterQuery
		wantFrom, wantTo uint64
	}{
		{"omitted bounds cover the whole chain", ethrpc.FilterQuery{}, 0, 50},
		{"latest tags resolve to the latest mined block", ethrpc.FilterQuery{FromBlock: &ethrpc.BlockTag{}, ToBlock: &ethrpc.BlockTag{}}, 50, 50},
		{"explicit fromBlock up to latest", ethrpc.FilterQuery{FromBlock: &ethrpc.BlockTag{Number: &ten}, ToBlock: &ethrpc.BlockTag{}}, 10, 50},
	}
	for _, tc := range bounds {
		t.Run(tc.name, func(t *testing.T) {
			store := mocks.NewStore(t)
			store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(50), nil)
			store.EXPECT().GetEvmLogs(mock.Anything, inRange(tc.wantFrom, tc.wantTo)).Return(nil, nil)
			svc := newSvc(t, defaultCfg(), store, nil)

			_, err := svc.GetLogs(context.Background(), tc.query)
			require.NoError(t, err)
		})
	}

	t.Run("latest block lookup error propagates", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(0), errors.New("db down"))
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetLogs(context.Background(), ethrpc.FilterQuery{})
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})
}

// ─── GetBlockByNumber ─────────────────────────────────────────────────────────

func TestService_GetBlockByNumber(t *testing.T) {
	t.Run("specific block number returns synthetic block", func(t *testing.T) {
		blockNum := hexutil.Uint64(42)
		svc := newSvc(t, defaultCfg(), nil, nil)

		got, err := svc.GetBlockByNumber(context.Background(), ethrpc.BlockNumberOrHash{BlockNumber: &blockNum}, false)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, hexutil.Uint64(42), got.Number)
		// Hash must be non-zero and deterministic from chain+block
		assert.NotEqual(t, common.Hash{}, got.Hash)
		// go-ethereum clients reject blocks whose roots do not match their empty lists.
		assert.Empty(t, got.Transactions)
		assert.Empty(t, got.Uncles)
		assert.Equal(t, types.EmptyUncleHash, got.Sha3Uncles)
		assert.Equal(t, types.EmptyTxsHash, got.TransactionsRoot)
		assert.Equal(t, types.EmptyReceiptsHash, got.ReceiptsRoot)
		assert.Equal(t, types.EmptyRootHash, got.StateRoot)
	})

	t.Run("block zero returns nil", func(t *testing.T) {
		zero := hexutil.Uint64(0)
		svc := newSvc(t, defaultCfg(), nil, nil)

		got, err := svc.GetBlockByNumber(context.Background(), ethrpc.BlockNumberOrHash{BlockNumber: &zero}, false)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("nil block number resolves to latest with confirmation buffer", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(77), nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetBlockByNumber(context.Background(), ethrpc.BlockNumberOrHash{}, false)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.GreaterOrEqual(t, uint64(got.Number), uint64(89)) // 77 + 12
	})

	t.Run("store error when resolving latest", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(0), errors.New("db down"))
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetBlockByNumber(context.Background(), ethrpc.BlockNumberOrHash{}, false)
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})
}

// ─── GetBlockByHash ───────────────────────────────────────────────────────────

func TestService_GetBlockByHash(t *testing.T) {
	blockHash := common.HexToHash("0x6666000000000000000000000000000000000000000000000000000000000001")

	t.Run("found returns block for stored number", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetBlockNumberByHash(mock.Anything, blockHash.Bytes()).Return(uint64(55), nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetBlockByHash(context.Background(), blockHash, false)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, hexutil.Uint64(55), got.Number)
	})

	t.Run("hash not in store falls back to latest block", func(t *testing.T) {
		// blockNum=0 means not found; service falls back to GetBlockByNumber("latest")
		store := mocks.NewStore(t)
		store.EXPECT().GetBlockNumberByHash(mock.Anything, blockHash.Bytes()).Return(uint64(0), nil)
		store.EXPECT().GetLatestEvmBlockNumber(mock.Anything).Return(uint64(50), nil)
		svc := newSvc(t, defaultCfg(), store, nil)

		got, err := svc.GetBlockByHash(context.Background(), blockHash, false)
		require.NoError(t, err)
		require.NotNil(t, got)                                   // returns latest, not nil
		assert.GreaterOrEqual(t, uint64(got.Number), uint64(62)) // 50 + 12
	})

	t.Run("store error propagates", func(t *testing.T) {
		store := mocks.NewStore(t)
		store.EXPECT().GetBlockNumberByHash(mock.Anything, blockHash.Bytes()).Return(uint64(0), errors.New("db error"))
		svc := newSvc(t, defaultCfg(), store, nil)

		_, err := svc.GetBlockByHash(context.Background(), blockHash, false)
		require.Error(t, err)
		assert.True(t, apperr.Is(err, apperr.CategoryDependencyFailure))
	})
}
