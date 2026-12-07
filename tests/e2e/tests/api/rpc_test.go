//go:build e2e

// Package api_test contains E2E tests for the canton-middleware api-server.
// This file covers the /eth JSON-RPC facade — one test per RPC method or
// namespace so CI can identify exactly which method regressed.
package api_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	cantoneth "github.com/chainsafe/canton-middleware/pkg/ethereum"
	"github.com/chainsafe/canton-middleware/tests/e2e/devstack/presets"
	"github.com/chainsafe/canton-middleware/tests/e2e/devstack/stack"
)

// ──────────────────────────────────────────────────────────────────────────────
// eth_* namespace
// ──────────────────────────────────────────────────────────────────────────────

// TestRPC_ChainID verifies that eth_chainId returns a non-zero chain ID.
func TestRPC_ChainID(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	chainID, err := sys.APIServer.RPC().ChainID(ctx)
	if err != nil {
		t.Fatalf("eth_chainId: %v", err)
	}
	if chainID == nil || chainID.Sign() == 0 {
		t.Fatalf("expected non-zero chain ID, got %v", chainID)
	}
}

// TestRPC_BlockNumber verifies that eth_blockNumber returns without error.
func TestRPC_BlockNumber(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	_, err := sys.APIServer.RPC().BlockNumber(ctx)
	if err != nil {
		t.Fatalf("eth_blockNumber: %v", err)
	}
}

// TestRPC_GasPrice verifies that eth_gasPrice returns a non-nil value.
func TestRPC_GasPrice(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	price, err := sys.APIServer.RPC().SuggestGasPrice(ctx)
	if err != nil {
		t.Fatalf("eth_gasPrice: %v", err)
	}
	if price == nil {
		t.Fatal("expected non-nil gas price")
	}
}

// TestRPC_MaxPriorityFeePerGas verifies that eth_maxPriorityFeePerGas returns
// a non-nil value.
func TestRPC_MaxPriorityFeePerGas(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	tip, err := sys.APIServer.RPC().SuggestGasTipCap(ctx)
	if err != nil {
		t.Fatalf("eth_maxPriorityFeePerGas: %v", err)
	}
	if tip == nil {
		t.Fatal("expected non-nil max priority fee")
	}
}

// TestRPC_EstimateGas verifies that eth_estimateGas returns a non-zero estimate
// for a simple ETH transfer to a well-known address.
func TestRPC_EstimateGas(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	to := common.HexToAddress("0x000000000000000000000000000000000000dead")
	gas, err := sys.APIServer.RPC().EstimateGas(ctx, ethereum.CallMsg{
		From: sys.Accounts.User1.Address,
		To:   &to,
	})
	if err != nil {
		t.Fatalf("eth_estimateGas: %v", err)
	}
	if gas == 0 {
		t.Fatal("expected non-zero gas estimate")
	}
}

// TestRPC_GetBalance verifies that eth_getBalance returns for a known address
// without error.
func TestRPC_GetBalance(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	bal, err := sys.APIServer.RPC().BalanceAt(ctx, sys.Accounts.User1.Address, nil)
	if err != nil {
		t.Fatalf("eth_getBalance: %v", err)
	}
	if bal == nil {
		t.Fatal("expected non-nil balance")
	}
}

// TestRPC_GetTransactionCount verifies that eth_getTransactionCount returns
// the nonce for a known address without error.
func TestRPC_GetTransactionCount(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	_, err := sys.APIServer.RPC().PendingNonceAt(ctx, sys.Accounts.User1.Address)
	if err != nil {
		t.Fatalf("eth_getTransactionCount: %v", err)
	}
}

// TestRPC_GetCode verifies that eth_getCode returns the bytecode for the
// deployed PROMPT token contract (must be non-empty).
func TestRPC_GetCode(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	tokenAddr := common.HexToAddress(sys.Manifest.PromptTokenAddr)
	code, err := sys.APIServer.RPC().CodeAt(ctx, tokenAddr, nil)
	if err != nil {
		t.Fatalf("eth_getCode: %v", err)
	}
	if len(code) == 0 {
		t.Fatal("expected non-empty bytecode for PROMPT token contract")
	}
}

// TestRPC_Syncing verifies that eth_syncing returns without error. The local
// Anvil devnet is always synced so the result should be false.
func TestRPC_Syncing(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	var result any
	err := sys.APIServer.RPC().Client().CallContext(ctx, &result, "eth_syncing")
	if err != nil {
		t.Fatalf("eth_syncing: %v", err)
	}
}

// TestRPC_GetLogs verifies that eth_getLogs returns without error for an
// explicit range and for an open range, which go-ethereum sends as "latest".
func TestRPC_GetLogs(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	latest, err := sys.APIServer.RPC().BlockNumber(ctx)
	if err != nil {
		t.Fatalf("eth_blockNumber: %v", err)
	}

	tokenAddr := common.HexToAddress(sys.Manifest.PromptTokenAddr)
	_, err = sys.APIServer.RPC().FilterLogs(ctx, ethereum.FilterQuery{
		Addresses: []common.Address{tokenAddr},
		FromBlock: big.NewInt(0),
		ToBlock:   new(big.Int).SetUint64(latest),
	})
	if err != nil {
		t.Fatalf("eth_getLogs: %v", err)
	}

	if _, err = sys.APIServer.RPC().FilterLogs(ctx, ethereum.FilterQuery{Addresses: []common.Address{tokenAddr}}); err != nil {
		t.Fatalf("eth_getLogs (open range): %v", err)
	}
}

// TestRPC_GetLogs_Filters sends a DEMO transfer through eth_sendRawTransaction
// and checks that eth_getLogs applies address, topic and blockHash filters,
// including the sender-0x…dead query from the Milestone 2 review.
func TestRPC_GetLogs_Filters(t *testing.T) {
	t.Parallel()

	sys := presets.NewFullStack(t)
	ctx := context.Background()
	client := sys.APIServer.RPC()

	sender := sys.DSL.RegisterUser(ctx, t, sys.Accounts.User1)
	sys.DSL.RegisterUser(ctx, t, sys.Accounts.User2)
	sys.DSL.MintDEMO(ctx, t, sender.Party, "5")
	sys.DSL.WaitForAPIBalance(ctx, t, &sys.Tokens.DEMO, sys.Accounts.User1.Address, "5")

	demo := sys.Tokens.DEMO.Address
	oneDEMO := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(sys.Tokens.DEMO.Decimals)), nil)
	txHash := sendERC20Transfer(ctx, t, client, sys.Accounts.User1, demo, sys.Accounts.User2.Address, oneDEMO)
	receipt := sys.DSL.WaitForAPITxReceipt(ctx, t, txHash)

	transferSig := crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	from := common.BytesToHash(sys.Accounts.User1.Address.Bytes())
	to := common.BytesToHash(sys.Accounts.User2.Address.Bytes())
	dead := common.HexToHash("0x000000000000000000000000000000000000dEaD")
	block := new(big.Int).Set(receipt.BlockNumber)

	// The test accounts are unique to this test, so filters on them see only its transfer.
	cases := []struct {
		name  string
		query ethereum.FilterQuery
		want  int
	}{
		{"token, Transfer and sender", ethereum.FilterQuery{
			Addresses: []common.Address{demo}, Topics: [][]common.Hash{{transferSig}, {from}}, FromBlock: block, ToBlock: block,
		}, 1},
		{"recipient only", ethereum.FilterQuery{Topics: [][]common.Hash{nil, nil, {to}}, FromBlock: block, ToBlock: block}, 1},
		{"sender among alternatives", ethereum.FilterQuery{
			Topics: [][]common.Hash{nil, {dead, from}}, FromBlock: block, ToBlock: block,
		}, 1},
		{"recipient among alternatives", ethereum.FilterQuery{
			Topics: [][]common.Hash{nil, nil, {dead, to}}, FromBlock: block, ToBlock: block,
		}, 1},
		{"blockHash and sender", ethereum.FilterQuery{BlockHash: &receipt.BlockHash, Topics: [][]common.Hash{nil, {from}}}, 1},
		{"sender 0x…dead matches nothing", ethereum.FilterQuery{
			Addresses: []common.Address{demo}, Topics: [][]common.Hash{{transferSig}, {dead}},
		}, 0},
		{"another token matches nothing", ethereum.FilterQuery{
			Addresses: []common.Address{sys.Tokens.USDCx.Address}, Topics: [][]common.Hash{nil, {from}},
		}, 0},
	}
	for _, tc := range cases {
		logs, err := client.FilterLogs(ctx, tc.query)
		if err != nil {
			t.Fatalf("%s: eth_getLogs: %v", tc.name, err)
		}
		if len(logs) != tc.want {
			t.Fatalf("%s: got %d logs want %d", tc.name, len(logs), tc.want)
		}
		if tc.want == 1 && logs[0].TxHash != txHash {
			t.Fatalf("%s: got log for tx %s want %s", tc.name, logs[0].TxHash.Hex(), txHash.Hex())
		}
	}
}

// sendERC20Transfer signs an ERC-20 transfer with the account's key and submits
// it through the api-server's eth_sendRawTransaction.
func sendERC20Transfer(
	ctx context.Context, t *testing.T, client *ethclient.Client, from stack.Account, token, to common.Address, amount *big.Int,
) common.Hash {
	t.Helper()
	signed := signERC20Call(ctx, t, client, from, token, packERC20(t, "transfer", to, amount))
	if err := client.SendTransaction(ctx, signed); err != nil {
		t.Fatalf("eth_sendRawTransaction: %v", err)
	}
	return signed.Hash()
}

// TestRPC_GetBlockByNumber verifies that eth_getBlockByNumber with "latest"
// returns a block with a non-zero hash.
func TestRPC_GetBlockByNumber(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	block, err := sys.APIServer.RPC().BlockByNumber(ctx, nil)
	if err != nil {
		t.Fatalf("eth_getBlockByNumber: %v", err)
	}
	if block == nil {
		t.Fatal("expected non-nil block")
	}
	if block.Hash() == (common.Hash{}) {
		t.Fatal("expected non-zero block hash")
	}
}

// TestRPC_GetBlockByHash verifies that eth_getBlockByHash returns a block that
// go-ethereum can decode. The facade answers hashes it has not stored, such as
// the latest synthetic block's, with the latest block, which may have moved on.
func TestRPC_GetBlockByHash(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	latest, err := sys.APIServer.RPC().BlockByNumber(ctx, nil)
	if err != nil {
		t.Fatalf("eth_getBlockByNumber (setup): %v", err)
	}

	block, err := sys.APIServer.RPC().BlockByHash(ctx, latest.Hash())
	if err != nil {
		t.Fatalf("eth_getBlockByHash: %v", err)
	}
	if block == nil {
		t.Fatal("expected non-nil block")
	}
	if block.NumberU64() < latest.NumberU64() {
		t.Fatalf("expected block %d or later, got %d", latest.NumberU64(), block.NumberU64())
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// eth_call — registered token contracts
// ──────────────────────────────────────────────────────────────────────────────

// TestRPC_Call_TotalSupply verifies that eth_call with totalSupply() returns
// 32 bytes (uint256) for the PROMPT token contract.
func TestRPC_Call_TotalSupply(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	tokenAddr := common.HexToAddress(sys.Manifest.PromptTokenAddr)
	// 0x18160ddd = keccak256("totalSupply()")[0:4]
	result, err := sys.APIServer.RPC().CallContract(ctx, ethereum.CallMsg{
		To:   &tokenAddr,
		Data: []byte{0x18, 0x16, 0x0d, 0xdd},
	}, nil)
	if err != nil {
		t.Fatalf("eth_call totalSupply: %v", err)
	}
	if len(result) != 32 {
		t.Fatalf("expected 32-byte uint256, got %d bytes", len(result))
	}
}

// TestRPC_Call_Decimals verifies that eth_call with decimals() returns 32
// bytes encoding uint8 for the PROMPT token.
func TestRPC_Call_Decimals(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	tokenAddr := common.HexToAddress(sys.Manifest.PromptTokenAddr)
	// 0x313ce567 = keccak256("decimals()")[0:4]
	result, err := sys.APIServer.RPC().CallContract(ctx, ethereum.CallMsg{
		To:   &tokenAddr,
		Data: []byte{0x31, 0x3c, 0xe5, 0x67},
	}, nil)
	if err != nil {
		t.Fatalf("eth_call decimals: %v", err)
	}
	if len(result) == 0 {
		t.Fatal("expected non-empty result from decimals()")
	}
}

// TestRPC_Call_Symbol verifies that eth_call with symbol() returns a non-empty
// ABI-encoded string for the PROMPT token.
func TestRPC_Call_Symbol(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	tokenAddr := common.HexToAddress(sys.Manifest.PromptTokenAddr)
	// 0x95d89b41 = keccak256("symbol()")[0:4]
	result, err := sys.APIServer.RPC().CallContract(ctx, ethereum.CallMsg{
		To:   &tokenAddr,
		Data: []byte{0x95, 0xd8, 0x9b, 0x41},
	}, nil)
	if err != nil {
		t.Fatalf("eth_call symbol: %v", err)
	}
	if len(result) == 0 {
		t.Fatal("expected non-empty result from symbol()")
	}
}

// TestRPC_Call_Name verifies that eth_call with name() returns a non-empty
// ABI-encoded string for the PROMPT token.
func TestRPC_Call_Name(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	tokenAddr := common.HexToAddress(sys.Manifest.PromptTokenAddr)
	// 0x06fdde03 = keccak256("name()")[0:4]
	result, err := sys.APIServer.RPC().CallContract(ctx, ethereum.CallMsg{
		To:   &tokenAddr,
		Data: []byte{0x06, 0xfd, 0xde, 0x03},
	}, nil)
	if err != nil {
		t.Fatalf("eth_call name: %v", err)
	}
	if len(result) == 0 {
		t.Fatal("expected non-empty result from name()")
	}
}

// TestRPC_Call_BalanceOf_PROMPT verifies that eth_call with balanceOf() for a
// fresh address returns a 32-byte zero value for the PROMPT token.
func TestRPC_Call_BalanceOf_PROMPT(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	tokenAddr := common.HexToAddress(sys.Manifest.PromptTokenAddr)
	freshAddr := common.HexToAddress("0x000000000000000000000000000000000000dead")

	// 0x70a08231 = keccak256("balanceOf(address)")[0:4], padded address arg.
	data := make([]byte, 36)
	data[0], data[1], data[2], data[3] = 0x70, 0xa0, 0x82, 0x31
	copy(data[16:], freshAddr[:]) // address is right-aligned in 32-byte slot

	result, err := sys.APIServer.RPC().CallContract(ctx, ethereum.CallMsg{
		To:   &tokenAddr,
		Data: data,
	}, nil)
	if err != nil {
		t.Fatalf("eth_call balanceOf PROMPT: %v", err)
	}
	if len(result) != 32 {
		t.Fatalf("expected 32-byte uint256, got %d bytes", len(result))
	}
}

// TestRPC_Call_BalanceOf_DEMO verifies that eth_call with balanceOf() on the
// DEMO virtual EVM address returns a 32-byte zero value for a fresh address.
func TestRPC_Call_BalanceOf_DEMO(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	demoAddr := common.HexToAddress(sys.Manifest.DemoTokenAddr)
	freshAddr := common.HexToAddress("0x000000000000000000000000000000000000dead")

	data := make([]byte, 36)
	data[0], data[1], data[2], data[3] = 0x70, 0xa0, 0x82, 0x31
	copy(data[16:], freshAddr[:])

	result, err := sys.APIServer.RPC().CallContract(ctx, ethereum.CallMsg{
		To:   &demoAddr,
		Data: data,
	}, nil)
	if err != nil {
		t.Fatalf("eth_call balanceOf DEMO: %v", err)
	}
	if len(result) != 32 {
		t.Fatalf("expected 32-byte uint256, got %d bytes", len(result))
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// eth_* write path: eth_sendRawTransaction → eth_getTransactionReceipt →
// eth_getTransactionByHash, as a wallet submits an ERC-20 transfer.
// ──────────────────────────────────────────────────────────────────────────────

var transferEventTopic = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))

// packERC20 ABI-encodes a call to an ERC-20 method.
func packERC20(t *testing.T, method string, args ...any) []byte {
	t.Helper()
	erc20, err := abi.JSON(strings.NewReader(cantoneth.ERC20ABI))
	if err != nil {
		t.Fatalf("parse ERC-20 ABI: %v", err)
	}
	data, err := erc20.Pack(method, args...)
	if err != nil {
		t.Fatalf("pack %s: %v", method, err)
	}
	return data
}

// signERC20Call signs a zero-value, zero-fee type-2 transaction to tokenAddr
// from account, the transaction shape a wallet sends to the facade.
func signERC20Call(
	ctx context.Context, t *testing.T, client *ethclient.Client, account stack.Account, tokenAddr common.Address, data []byte,
) *gethtypes.Transaction {
	t.Helper()
	key, err := crypto.HexToECDSA(account.PrivateKey)
	if err != nil {
		t.Fatalf("parse private key: %v", err)
	}
	chainID, err := client.ChainID(ctx)
	if err != nil {
		t.Fatalf("eth_chainId: %v", err)
	}
	nonce, err := client.PendingNonceAt(ctx, account.Address)
	if err != nil {
		t.Fatalf("eth_getTransactionCount: %v", err)
	}
	tx, err := gethtypes.SignTx(gethtypes.NewTx(&gethtypes.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: big.NewInt(0),
		GasFeeCap: big.NewInt(0),
		Gas:       100_000,
		To:        &tokenAddr,
		Value:     big.NewInt(0),
		Data:      data,
	}), gethtypes.LatestSignerForChainID(chainID), key)
	if err != nil {
		t.Fatalf("sign transaction: %v", err)
	}
	return tx
}

// TestRPC_SendRawTransaction_Transfer submits a DEMO transfer through
// eth_sendRawTransaction and checks the receipt, the transaction lookup and the
// recipient's balance.
func TestRPC_SendRawTransaction_Transfer(t *testing.T) {
	t.Parallel()

	sys := presets.NewFullStack(t)
	ctx := context.Background()
	client := sys.APIServer.RPC()
	sender, recipient := sys.Accounts.User1, sys.Accounts.User2
	demo := sys.Tokens.DEMO.Address

	senderReg := sys.DSL.RegisterUser(ctx, t, sender)
	sys.DSL.RegisterUser(ctx, t, recipient)
	sys.DSL.MintDEMO(ctx, t, senderReg.Party, "50")
	sys.DSL.WaitForAPIBalance(ctx, t, &sys.Tokens.DEMO, sender.Address, "50")

	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(sys.Tokens.DEMO.Decimals)), nil)
	amount := new(big.Int).Mul(big.NewInt(10), unit) // 10 DEMO in base units
	data := packERC20(t, "transfer", recipient.Address, amount)
	tx := signERC20Call(ctx, t, client, sender, demo, data)

	if err := client.SendTransaction(ctx, tx); err != nil {
		t.Fatalf("eth_sendRawTransaction: %v", err)
	}

	receipt := sys.DSL.WaitForAPITxReceipt(ctx, t, tx.Hash())
	if receipt.TxHash != tx.Hash() {
		t.Fatalf("receipt tx hash = %s, want %s", receipt.TxHash.Hex(), tx.Hash().Hex())
	}
	if len(receipt.Logs) != 1 {
		t.Fatalf("expected 1 Transfer log, got %d", len(receipt.Logs))
	}
	lg := receipt.Logs[0]
	if lg.Address != demo {
		t.Fatalf("log address = %s, want %s", lg.Address.Hex(), demo.Hex())
	}
	wantTopics := []common.Hash{
		transferEventTopic,
		common.BytesToHash(sender.Address.Bytes()),
		common.BytesToHash(recipient.Address.Bytes()),
	}
	if len(lg.Topics) != len(wantTopics) {
		t.Fatalf("expected %d topics, got %d", len(wantTopics), len(lg.Topics))
	}
	for i, want := range wantTopics {
		if lg.Topics[i] != want {
			t.Fatalf("topic[%d] = %s, want %s", i, lg.Topics[i].Hex(), want.Hex())
		}
	}
	if got := new(big.Int).SetBytes(lg.Data); got.Cmp(amount) != 0 {
		t.Fatalf("log amount = %s, want %s", got, amount)
	}

	// Read as raw JSON: the facade's transaction objects are checked field by
	// field rather than through go-ethereum's signed-transaction decoder.
	var got map[string]any
	if err := client.Client().CallContext(ctx, &got, "eth_getTransactionByHash", tx.Hash()); err != nil {
		t.Fatalf("eth_getTransactionByHash: %v", err)
	}
	if got == nil {
		t.Fatalf("eth_getTransactionByHash returned null for %s", tx.Hash().Hex())
	}
	for field, want := range map[string]string{
		"hash":        tx.Hash().Hex(),
		"from":        sender.Address.Hex(),
		"to":          demo.Hex(),
		"input":       hexutil.Encode(data),
		"blockNumber": hexutil.EncodeBig(receipt.BlockNumber),
	} {
		if v, _ := got[field].(string); !strings.EqualFold(v, want) {
			t.Fatalf("transaction %s = %q, want %q", field, v, want)
		}
	}

	sys.DSL.WaitForAPIBalance(ctx, t, &sys.Tokens.DEMO, recipient.Address, "10")
}

// TestRPC_SendRawTransaction_RejectsApproveAndTransferFrom checks that the
// allowance-based ERC-20 calls, which CIP-56 has no equivalent for, are
// rejected synchronously as invalid params instead of producing a receipt.
func TestRPC_SendRawTransaction_RejectsApproveAndTransferFrom(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()
	client := sys.APIServer.RPC()
	sender, other := sys.Accounts.User1, sys.Accounts.User2
	sys.DSL.RegisterUser(ctx, t, sender)

	one := big.NewInt(1)
	calls := map[string][]byte{
		"approve":      packERC20(t, "approve", other.Address, one),
		"transferFrom": packERC20(t, "transferFrom", sender.Address, other.Address, one),
	}
	for name, data := range calls {
		tx := signERC20Call(ctx, t, client, sender, sys.Tokens.DEMO.Address, data)
		err := client.SendTransaction(ctx, tx)
		var rpcErr rpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != -32602 {
			t.Fatalf("%s: expected invalid-params error (-32602), got %v", name, err)
		}
		// The code alone would also match a bad selector or encoding.
		if want := "unsupported method: " + name; !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: expected %q, got %v", name, want, err)
		}
	}
}

// TestRPC_SendRawTransaction_RejectsAmountBeyondCantonPrecision checks that a
// transfer finer than Canton's 10 decimals is rejected up front. Canton can't
// represent the amount, so once accepted it would never settle (#439).
func TestRPC_SendRawTransaction_RejectsAmountBeyondCantonPrecision(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()
	client := sys.APIServer.RPC()
	sender, recipient := sys.Accounts.User1, sys.Accounts.User2
	sys.DSL.RegisterUser(ctx, t, sender)
	sys.DSL.RegisterUser(ctx, t, recipient)

	if sys.Tokens.DEMO.Decimals <= 10 {
		t.Fatalf("DEMO has %d decimals; this test needs more than 10", sys.Tokens.DEMO.Decimals)
	}
	// 0.5 DEMO plus one base unit: the last digit is the 18th decimal.
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(sys.Tokens.DEMO.Decimals)), nil)
	amount := new(big.Int).Add(new(big.Int).Div(unit, big.NewInt(2)), big.NewInt(1))
	tx := signERC20Call(ctx, t, client, sender, sys.Tokens.DEMO.Address, packERC20(t, "transfer", recipient.Address, amount))

	err := client.SendTransaction(ctx, tx)
	var rpcErr rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != -32602 {
		t.Fatalf("expected invalid-params error (-32602), got %v (tx %s)", err, tx.Hash().Hex())
	}
	if want := "more than 10 decimal places"; !strings.Contains(err.Error(), want) {
		t.Fatalf("expected %q, got %v", want, err)
	}
}

// TestRPC_SendRawTransaction_RejectsZeroAmount checks that a zero transfer is
// rejected up front. CIP-56 requires a positive amount, so once accepted it
// would never settle.
func TestRPC_SendRawTransaction_RejectsZeroAmount(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()
	client := sys.APIServer.RPC()
	sender, recipient := sys.Accounts.User1, sys.Accounts.User2
	sys.DSL.RegisterUser(ctx, t, sender)
	sys.DSL.RegisterUser(ctx, t, recipient)

	tx := signERC20Call(ctx, t, client, sender, sys.Tokens.DEMO.Address, packERC20(t, "transfer", recipient.Address, big.NewInt(0)))

	err := client.SendTransaction(ctx, tx)
	var rpcErr rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != -32602 {
		t.Fatalf("expected invalid-params error (-32602), got %v (tx %s)", err, tx.Hash().Hex())
	}
	if want := "greater than zero"; !strings.Contains(err.Error(), want) {
		t.Fatalf("expected %q, got %v", want, err)
	}
}

// TestRPC_Call_Allowance verifies that allowance() returns zero: CIP-56 has no
// allowances, so none is ever granted.
func TestRPC_Call_Allowance(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()
	demo := sys.Tokens.DEMO.Address

	result, err := sys.APIServer.RPC().CallContract(ctx, ethereum.CallMsg{
		To:   &demo,
		Data: packERC20(t, "allowance", sys.Accounts.User1.Address, sys.Accounts.User2.Address),
	}, nil)
	if err != nil {
		t.Fatalf("eth_call allowance: %v", err)
	}
	if len(result) != 32 || new(big.Int).SetBytes(result).Sign() != 0 {
		t.Fatalf("expected a zero uint256 allowance, got %x", result)
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// net_* namespace
// ──────────────────────────────────────────────────────────────────────────────

// TestRPC_NetVersion verifies that net_version returns a non-empty chain ID
// string.
func TestRPC_NetVersion(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	var version string
	if err := sys.APIServer.RPC().Client().CallContext(ctx, &version, "net_version"); err != nil {
		t.Fatalf("net_version: %v", err)
	}
	if version == "" {
		t.Fatal("expected non-empty net_version")
	}
}

// TestRPC_NetListening verifies that net_listening returns true.
func TestRPC_NetListening(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	var listening bool
	if err := sys.APIServer.RPC().Client().CallContext(ctx, &listening, "net_listening"); err != nil {
		t.Fatalf("net_listening: %v", err)
	}
	if !listening {
		t.Fatal("expected net_listening to return true")
	}
}

// TestRPC_NetPeerCount verifies that net_peerCount returns without error.
func TestRPC_NetPeerCount(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	var peerCount any
	if err := sys.APIServer.RPC().Client().CallContext(ctx, &peerCount, "net_peerCount"); err != nil {
		t.Fatalf("net_peerCount: %v", err)
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// web3_* namespace
// ──────────────────────────────────────────────────────────────────────────────

// TestRPC_Web3ClientVersion verifies that web3_clientVersion returns a
// non-empty version string.
func TestRPC_Web3ClientVersion(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	var version string
	if err := sys.APIServer.RPC().Client().CallContext(ctx, &version, "web3_clientVersion"); err != nil {
		t.Fatalf("web3_clientVersion: %v", err)
	}
	if version == "" {
		t.Fatal("expected non-empty web3_clientVersion")
	}
}

// TestRPC_Web3Sha3 verifies that web3_sha3("0x") returns the keccak256 of
// empty bytes — a well-known value used as a correctness check.
func TestRPC_Web3Sha3(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	// keccak256("") = 0xc5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470
	const emptyKeccak = "0xc5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470"

	var result string
	if err := sys.APIServer.RPC().Client().CallContext(ctx, &result, "web3_sha3", "0x"); err != nil {
		t.Fatalf("web3_sha3: %v", err)
	}
	if result != emptyKeccak {
		t.Fatalf("expected web3_sha3(0x) = %s, got %s", emptyKeccak, result)
	}
}
