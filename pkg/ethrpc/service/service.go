// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	apperr "github.com/chainsafe/canton-middleware/pkg/app/errors"
	"github.com/chainsafe/canton-middleware/pkg/ethereum"
	"github.com/chainsafe/canton-middleware/pkg/ethrpc"
	"github.com/chainsafe/canton-middleware/pkg/token"
	"github.com/chainsafe/canton-middleware/pkg/user/whitelist"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// Store is the narrow data-access interface consumed by the EthRPC service.
//
//go:generate mockery --name Store --output mocks --outpkg mocks --filename mock_store.go --with-expecter
//go:generate mockery --srcpkg github.com/chainsafe/canton-middleware/pkg/ethrpc --name PendingBlock --output mocks --outpkg mocks --filename mock_pending_block.go --with-expecter
type Store interface {
	// Read-only queries used by JSON-RPC handlers.
	GetLatestEvmBlockNumber(ctx context.Context) (uint64, error)
	GetEvmTransactionCount(ctx context.Context, fromAddress string) (uint64, error)
	GetEvmTransaction(ctx context.Context, txHash []byte) (*ethrpc.EvmTransaction, error)
	GetEvmLogsByTxHash(ctx context.Context, txHash []byte) ([]*ethrpc.EvmLog, error)
	GetEvmLogs(ctx context.Context, filter *ethrpc.LogFilter) ([]*ethrpc.EvmLog, error)
	GetBlockNumberByHash(ctx context.Context, blockHash []byte) (uint64, error)

	// InsertMempoolEntry records a new transfer intent with status=pending.
	// SendRawTransaction returns immediately after this insert; the submitter
	// worker drives pending → completed/failed asynchronously, and the miner
	// then seals the entry into a synthetic EVM block.
	InsertMempoolEntry(ctx context.Context, entry *ethrpc.MempoolEntry) error
}

// TokenService is the narrow token-service interface consumed by the EthRPC service.
//
//go:generate mockery --name TokenService --output mocks --outpkg mocks --filename mock_token_service.go --with-expecter
//go:generate mockery --srcpkg github.com/chainsafe/canton-middleware/pkg/token --name ERC20 --output mocks --outpkg mocks --filename mock_erc20.go --with-expecter
//go:generate mockery --srcpkg github.com/chainsafe/canton-middleware/pkg/token --name Native --output mocks --outpkg mocks --filename mock_native.go --with-expecter
type TokenService interface {
	ERC20(address common.Address) (token.ERC20, error)
	Native() token.Native
}

// Service defines the Ethereum JSON-RPC business logic interface.
//
//go:generate mockery --name Service --output mocks --outpkg mocks --filename mock_service.go --with-expecter
type Service interface {
	ChainID(ctx context.Context) hexutil.Uint64
	BlockNumber(ctx context.Context) (hexutil.Uint64, error)
	GasPrice(ctx context.Context) (*hexutil.Big, error)
	MaxPriorityFeePerGas(ctx context.Context) (*hexutil.Big, error)
	EstimateGas(ctx context.Context, args *ethrpc.CallArgs) (hexutil.Uint64, error)
	GetBalance(ctx context.Context, address common.Address) (*hexutil.Big, error)
	GetTransactionCount(ctx context.Context, address common.Address) (hexutil.Uint64, error)
	GetCode(ctx context.Context, address common.Address) (hexutil.Bytes, error)
	Syncing(ctx context.Context) bool
	SendRawTransaction(ctx context.Context, data hexutil.Bytes) (common.Hash, error)
	GetTransactionReceipt(ctx context.Context, hash common.Hash) (*ethrpc.RPCReceipt, error)
	GetTransactionByHash(ctx context.Context, hash common.Hash) (*ethrpc.RPCTransaction, error)
	Call(ctx context.Context, args *ethrpc.CallArgs) (hexutil.Bytes, error)
	GetLogs(ctx context.Context, query ethrpc.FilterQuery) ([]*types.Log, error)
	GetBlockByNumber(ctx context.Context, blockNr ethrpc.BlockNumberOrHash, fullTx bool) (*ethrpc.RPCBlock, error)
	GetBlockByHash(ctx context.Context, hash common.Hash, fullTx bool) (*ethrpc.RPCBlock, error)
}

// ethService is the concrete implementation of Service.
type ethService struct {
	cfg          ethrpc.Config
	store        Store
	tokenService TokenService
	whitelist    whitelist.Checker
	chainID      *big.Int
	erc20ABI     abi.ABI
	startTime    time.Time
}

const (
	functionSelectorSize      = 4
	confirmationBufferBlocks  = uint64(12)
	syntheticBlockTimeSeconds = uint64(12)
	// DefaultGasLimit is the cosmetic gas limit the facade reports (eth_estimateGas,
	// block gasLimit, tx gas, synthetic block gasUsed). The facade executes
	// transfers on Canton rather than an EVM, so gas is never metered — and the
	// gas price is fixed at 0 — making this value purely informational for wallets.
	DefaultGasLimit = 21_000
)

// NewService creates a new ethService. whitelist authorizes transaction senders
// in SendRawTransaction and must be non-nil; pass whitelist.New(store, true) to
// disable the gate (skip_whitelist_check).
func NewService(
	cfg *ethrpc.Config,
	evmStore Store,
	tokenSvc TokenService,
	whitelist whitelist.Checker,
) Service {
	if cfg == nil {
		panic("ethrpc: config is nil")
	}
	if whitelist == nil {
		panic("ethrpc: whitelist checker is required (use whitelist.New to construct one)")
	}

	parsedABI, err := abi.JSON(strings.NewReader(ethereum.ERC20ABI))
	if err != nil {
		// ERC20ABI is a hard-coded constant — this can never happen unless a programming error.
		panic("ethrpc: failed to parse ERC20 ABI: " + err.Error())
	}

	return &ethService{
		cfg:          *cfg,
		store:        evmStore,
		tokenService: tokenSvc,
		whitelist:    whitelist,
		erc20ABI:     parsedABI,
		startTime:    time.Now(),
		chainID:      new(big.Int).SetUint64(cfg.ChainID),
	}
}

func (s *ethService) ChainID(_ context.Context) hexutil.Uint64 {
	return hexutil.Uint64(s.cfg.ChainID)
}

func (s *ethService) BlockNumber(ctx context.Context) (hexutil.Uint64, error) {
	n, err := s.store.GetLatestEvmBlockNumber(ctx)
	if err != nil {
		return 0, apperr.DependencyError(err, "get latest EVM block number")
	}
	// Add time-based block progression to simulate block production
	// This ensures MetaMask sees confirmations accumulating over time
	// Simulates ~1 block per second since we don't have real block production
	timeSinceStart := time.Since(s.startTime).Seconds()
	timeBasedBlocks := uint64(timeSinceStart)

	// Return max of: (latest tx block + 12) or (time-based blocks)
	// This ensures both old transactions and new ones appear confirmed
	baseBlock := n + confirmationBufferBlocks

	return hexutil.Uint64(max(baseBlock, timeBasedBlocks)), nil
}

// GasPrice always reports 0, and so do maxPriorityFeePerGas, block
// baseFeePerGas, and receipt effectiveGasPrice. The facade never charges gas,
// and MetaMask's client-side pre-flight check is
// `balance >= value + gasLimit*gasPrice`. Since eth_getBalance reports a zero
// native balance and this facade only accepts zero-value ERC-20 transfers, the
// check collapses to `0 >= 0` only while gas is 0 — any non-zero gas price would
// make MetaMask reject transfers with "insufficient funds for gas". Gas is
// therefore fixed at 0 in code rather than exposed as config.
func (*ethService) GasPrice(_ context.Context) (*hexutil.Big, error) {
	return (*hexutil.Big)(big.NewInt(0)), nil
}

func (*ethService) MaxPriorityFeePerGas(_ context.Context) (*hexutil.Big, error) {
	return (*hexutil.Big)(big.NewInt(0)), nil
}

func (*ethService) EstimateGas(_ context.Context, _ *ethrpc.CallArgs) (hexutil.Uint64, error) {
	return hexutil.Uint64(DefaultGasLimit), nil
}

func (s *ethService) GetBalance(ctx context.Context, address common.Address) (*hexutil.Big, error) {
	bal, err := s.tokenService.Native().GetBalance(ctx, address)
	if err != nil {
		return nil, apperr.DependencyError(err, "get balance")
	}
	return (*hexutil.Big)(&bal), nil
}

func (s *ethService) GetTransactionCount(ctx context.Context, address common.Address) (hexutil.Uint64, error) {
	count, err := s.store.GetEvmTransactionCount(ctx, address.Hex())
	if err != nil {
		return 0, apperr.DependencyError(err, fmt.Sprintf("get transaction count for %s", address.Hex()))
	}
	return hexutil.Uint64(count), nil
}

func (s *ethService) GetCode(_ context.Context, address common.Address) (hexutil.Bytes, error) {
	if s.tokenService == nil {
		return hexutil.Bytes{}, nil
	}
	if _, err := s.tokenService.ERC20(address); err == nil {
		// Return minimal non-empty bytecode for supported ERC20 contracts.
		return hexutil.Bytes{0x60, 0x80}, nil
	}
	return hexutil.Bytes{}, nil
}

func (*ethService) Syncing(_ context.Context) bool {
	return false
}

// SendRawTransaction validates an EVM-encoded ERC-20 transfer, records the
// intent in the mempool as pending, and returns the tx hash immediately. The
// Canton transfer is executed asynchronously by the submitter worker, which
// transitions the entry to completed or failed. The miner then seals the entry
// into a synthetic EVM block, at which point eth_getTransactionReceipt yields a
// terminal status=0x1 (success) or status=0x0 (failure) receipt.
//
// This matches standard Ethereum semantics where the node accepts a signed
// transaction synchronously and clients poll the receipt — avoiding 5-15s+ HTTP
// stalls under Canton load that previously broke MetaMask compatibility.
// checkWhitelist authorizes a transaction sender against the registration
// whitelist.
func (s *ethService) checkWhitelist(ctx context.Context, from common.Address) error {
	addr := strings.ToLower(from.Hex())
	whitelisted, err := s.whitelist.IsWhitelisted(ctx, addr)
	if err != nil {
		return apperr.DependencyError(err, "whitelist check")
	}
	if !whitelisted {
		// Pass the detail as the wrapped error too: ServiceError.Error() returns
		// the wrapped err, so without this the log line shows only the generic
		// "request forbidden" and drops which address was rejected.
		msg := fmt.Sprintf("sender not whitelisted: %s", addr)
		return apperr.ForbiddenError(errors.New(msg), msg)
	}
	return nil
}

func (s *ethService) SendRawTransaction(ctx context.Context, data hexutil.Bytes) (common.Hash, error) {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(data); err != nil {
		return common.Hash{}, apperr.BadRequestError(err, "invalid transaction encoding")
	}

	signer := types.LatestSignerForChainID(s.chainID)
	from, err := types.Sender(signer, &tx)
	if err != nil {
		return common.Hash{}, apperr.BadRequestError(err, "invalid transaction signature")
	}

	// Authorize the sender before doing any work: only whitelisted addresses
	// may submit transfers through the facade. Rejected synchronously so the
	// wallet gets an immediate error instead of an eventual failed receipt.
	if err = s.checkWhitelist(ctx, from); err != nil {
		return common.Hash{}, err
	}

	contractAddress := tx.To()
	if contractAddress == nil {
		// Contract deploy transactions have no To address and are not supported.
		return common.Hash{}, apperr.BadRequestError(nil, "contract deploy transactions not supported")
	}

	if tx.Value().Sign() != 0 {
		// Only zero-value ERC20 transfer calls are supported; native ETH sends are not.
		return common.Hash{}, apperr.NotSupportedError(nil, "native ETH transfers not supported")
	}

	input := tx.Data()
	toAddr, amount, err := s.decodeTransferCall(input)
	if err != nil {
		return common.Hash{}, apperr.BadRequestError(err, "invalid transaction data")
	}

	// Reject unsupported contracts synchronously so wallets surface the error
	// before they ever start polling for a receipt that will never arrive.
	erc20, err := s.tokenService.ERC20(*contractAddress)
	if err != nil {
		return common.Hash{}, apperr.BadRequestError(err, fmt.Sprintf("contract not supported: %s", contractAddress.Hex()))
	}

	// Canton would reject a zero amount, or one finer than its Decimal, on every
	// attempt, so a queued transfer would never settle.
	if err = token.CheckTransferAmount(amount, erc20.Decimals(ctx)); err != nil {
		return common.Hash{}, apperr.BadRequestError(err, "invalid transaction data")
	}

	txHash := tx.Hash()
	entry := &ethrpc.MempoolEntry{
		TxHash:           txHash.Bytes(),
		FromAddress:      from.Hex(),
		ContractAddress:  contractAddress.Hex(),
		RecipientAddress: toAddr.Hex(),
		Nonce:            tx.Nonce(),
		Input:            input,
		AmountData:       amount.Bytes(),
	}
	if err = s.store.InsertMempoolEntry(ctx, entry); err != nil {
		return common.Hash{}, apperr.DependencyError(err, "insert mempool entry")
	}
	return txHash, nil
}

func (s *ethService) decodeTransferCall(input []byte) (common.Address, *big.Int, error) {
	if len(input) < functionSelectorSize {
		return common.Address{}, nil, fmt.Errorf("missing function selector")
	}

	method, err := s.erc20ABI.MethodById(input[:functionSelectorSize])
	if err != nil {
		return common.Address{}, nil, fmt.Errorf("decode method selector: %w", err)
	}
	if method.Name != "transfer" {
		return common.Address{}, nil, fmt.Errorf("unsupported method: %s", method.Name)
	}

	args := make(map[string]any)
	if err = method.Inputs.UnpackIntoMap(args, input[functionSelectorSize:]); err != nil {
		return common.Address{}, nil, fmt.Errorf("failed to decode transfer args: %w", err)
	}

	toAddr, ok := args["to"].(common.Address)
	if !ok {
		return common.Address{}, nil, fmt.Errorf("invalid 'to' address in transfer")
	}
	amount, ok := args["value"].(*big.Int)
	if !ok {
		return common.Address{}, nil, fmt.Errorf("invalid 'value' in transfer")
	}
	return toAddr, amount, nil
}

func (s *ethService) GetTransactionReceipt(ctx context.Context, hash common.Hash) (*ethrpc.RPCReceipt, error) {
	row, err := s.store.GetEvmTransaction(ctx, hash.Bytes())
	if err != nil {
		return nil, apperr.DependencyError(err, fmt.Sprintf("get transaction receipt for %s", hash.Hex()))
	}
	if row == nil {
		return nil, nil
	}

	from := common.HexToAddress(row.FromAddress)
	to := common.HexToAddress(row.ToAddress)

	dbLogs, err := s.store.GetEvmLogsByTxHash(ctx, hash.Bytes())
	if err != nil {
		return nil, apperr.DependencyError(err, fmt.Sprintf("get logs for transaction receipt %s", hash.Hex()))
	}

	logs := make([]*types.Log, 0)
	for _, dbLog := range dbLogs {
		log := &types.Log{
			Address:        common.BytesToAddress(dbLog.Address),
			Data:           dbLog.Data,
			BlockNumber:    dbLog.BlockNumber,
			BlockTimestamp: dbLog.BlockTimestamp,
			TxHash:         hash,
			TxIndex:        dbLog.TxIndex,
			BlockHash:      common.BytesToHash(dbLog.BlockHash),
			Index:          dbLog.LogIndex,
			Removed:        dbLog.Removed,
		}
		for _, topic := range dbLog.Topics {
			log.Topics = append(log.Topics, common.BytesToHash(topic))
		}
		logs = append(logs, log)
	}
	bloom := types.CreateBloom(&types.Receipt{Logs: logs})

	return &ethrpc.RPCReceipt{
		TransactionHash:   hash,
		TransactionIndex:  hexutil.Uint(row.TxIndex),
		BlockHash:         common.BytesToHash(row.BlockHash),
		BlockNumber:       hexutil.Uint64(row.BlockNumber),
		From:              from,
		To:                &to,
		CumulativeGasUsed: hexutil.Uint64(row.GasUsed),
		GasUsed:           hexutil.Uint64(row.GasUsed),
		ContractAddress:   nil,
		Logs:              logs,
		LogsBloom:         bloom,
		Status:            hexutil.Uint64(row.Status),
		EffectiveGasPrice: hexutil.Uint64(0),
		Type:              hexutil.Uint64(2),
		// RevertReason is omitted when empty (omitempty), so successful
		// receipts keep the standard JSON shape.
		RevertReason:   row.ErrorMessage,
		CantonUpdateID: row.CantonUpdateID,
	}, nil
}

func (s *ethService) GetTransactionByHash(ctx context.Context, hash common.Hash) (*ethrpc.RPCTransaction, error) {
	row, err := s.store.GetEvmTransaction(ctx, hash.Bytes())
	if err != nil {
		return nil, apperr.DependencyError(err, fmt.Sprintf("get transaction by hash %s", hash.Hex()))
	}
	if row == nil {
		return nil, nil
	}

	from := common.HexToAddress(row.FromAddress)
	to := common.HexToAddress(row.ToAddress)
	blockHash := common.BytesToHash(row.BlockHash)
	blockNum := hexutil.Uint64(row.BlockNumber)
	txIndex := hexutil.Uint(row.TxIndex)
	gasPrice := big.NewInt(0)

	return &ethrpc.RPCTransaction{
		Hash:             hash,
		Nonce:            hexutil.Uint64(row.Nonce),
		BlockHash:        &blockHash,
		BlockNumber:      &blockNum,
		TransactionIndex: &txIndex,
		From:             from,
		To:               &to,
		Value:            (*hexutil.Big)(big.NewInt(0)),
		GasPrice:         (*hexutil.Big)(gasPrice),
		Gas:              hexutil.Uint64(DefaultGasLimit),
		Input:            row.Input,
		Type:             hexutil.Uint64(2),
		ChainID:          (*hexutil.Big)(new(big.Int).Set(s.chainID)),
	}, nil
}

func (s *ethService) Call(ctx context.Context, args *ethrpc.CallArgs) (hexutil.Bytes, error) {
	if args == nil || args.To == nil {
		return nil, apperr.BadRequestError(nil, "unsupported 'contract' address")
	}
	erc20, err := s.tokenService.ERC20(*args.To)
	if err != nil {
		return nil, apperr.BadRequestError(err, fmt.Sprintf("contract not supported: %s", args.To.Hex()))
	}

	input := args.GetData()
	if len(input) < functionSelectorSize {
		return nil, apperr.BadRequestError(nil, "missing function selector")
	}

	method, err := s.erc20ABI.MethodById(input[:functionSelectorSize])
	if err != nil {
		return nil, apperr.BadRequestError(nil, "unknown method")
	}

	switch method.Name {
	case "balanceOf":
		return s.callBalanceOf(ctx, input[functionSelectorSize:], erc20)
	case "decimals":
		return callDecimals(ctx, erc20)
	case "symbol":
		return callSymbol(ctx, erc20)
	case "name":
		return callName(ctx, erc20)
	case "totalSupply":
		return callTotalSupply(ctx, erc20)
	case "allowance":
		return s.callAllowance(ctx, input[functionSelectorSize:], erc20)
	default:
		return nil, apperr.NotSupportedError(nil, fmt.Sprintf("unsupported method: %s", method.Name))
	}
}

func (s *ethService) callBalanceOf(ctx context.Context, data []byte, erc20 token.ERC20) (hexutil.Bytes, error) {
	method := s.erc20ABI.Methods["balanceOf"]
	args := make(map[string]any)
	if err := method.Inputs.UnpackIntoMap(args, data); err != nil {
		return nil, fmt.Errorf("decode balanceOf args: %w", err)
	}

	addr, ok := args["account"].(common.Address)
	if !ok {
		return nil, fmt.Errorf("invalid account address")
	}

	bal := erc20.BalanceOf(ctx, addr)
	return encodeUint256(&bal)
}

func callDecimals(ctx context.Context, erc20 token.ERC20) (hexutil.Bytes, error) {
	return encodeUint8(erc20.Decimals(ctx))
}

func callSymbol(ctx context.Context, erc20 token.ERC20) (hexutil.Bytes, error) {
	return encodeString(erc20.Symbol(ctx))
}

func callName(ctx context.Context, erc20 token.ERC20) (hexutil.Bytes, error) {
	return encodeString(erc20.Name(ctx))
}

func callTotalSupply(ctx context.Context, erc20 token.ERC20) (hexutil.Bytes, error) {
	supply, err := erc20.TotalSupply(ctx)
	if err != nil {
		// The cause names internal hosts and parties; it is logged where it occurs.
		return nil, apperr.DependencyError(nil, "total supply unavailable")
	}
	return encodeUint256(&supply)
}

func (s *ethService) callAllowance(ctx context.Context, data []byte, erc20 token.ERC20) (hexutil.Bytes, error) {
	method := s.erc20ABI.Methods["allowance"]
	args := make(map[string]any)
	if err := method.Inputs.UnpackIntoMap(args, data); err != nil {
		return nil, fmt.Errorf("decode allowance args: %w", err)
	}

	owner, ok := args["owner"].(common.Address)
	if !ok {
		return nil, fmt.Errorf("invalid owner address")
	}
	spender, ok := args["spender"].(common.Address)
	if !ok {
		return nil, fmt.Errorf("invalid spender address")
	}

	allowance := erc20.Allowance(ctx, owner, spender)
	return encodeUint256(&allowance)
}

func (s *ethService) GetLogs(ctx context.Context, query ethrpc.FilterQuery) ([]*types.Log, error) {
	// JSON decoding enforces these too; repeat them for direct Go callers.
	if len(query.Topics) > ethrpc.MaxLogTopics {
		err := fmt.Errorf("too many topic positions: %d, the maximum is %d", len(query.Topics), ethrpc.MaxLogTopics)
		return nil, apperr.BadRequestError(err, err.Error())
	}
	if query.BlockHash != nil && (query.FromBlock != nil || query.ToBlock != nil) {
		err := errors.New("cannot specify both blockHash and fromBlock/toBlock")
		return nil, apperr.BadRequestError(err, err.Error())
	}

	var filter ethrpc.LogFilter
	for _, addr := range query.Addresses {
		filter.Addresses = append(filter.Addresses, addr.Bytes())
	}
	for i, position := range query.Topics {
		for _, topic := range position {
			filter.Topics[i] = append(filter.Topics[i], topic.Bytes())
		}
	}

	if query.BlockHash != nil {
		// An unknown hash matches nothing. Blocks without transactions have valid
		// hashes but no stored row, so they can't be told apart from unknown ones.
		filter.BlockHash = query.BlockHash.Bytes()
	} else {
		empty, err := s.resolveLogRange(ctx, query.FromBlock, query.ToBlock, &filter)
		if err != nil {
			return nil, err
		}
		if empty {
			return []*types.Log{}, nil
		}
	}

	dbLogs, err := s.store.GetEvmLogs(ctx, &filter)
	if errors.Is(err, ethrpc.ErrTooManyLogs) {
		// Unwrapped, because the RPC server reads the -32005 code by type assertion.
		return nil, ethrpc.ErrTooManyLogs
	}
	if err != nil {
		return nil, apperr.DependencyError(err, "get EVM logs")
	}

	// Never nil, so an empty result encodes as [] rather than null.
	logs := make([]*types.Log, 0, len(dbLogs))
	for _, dbLog := range dbLogs {
		log := &types.Log{
			Address:        common.BytesToAddress(dbLog.Address),
			Data:           dbLog.Data,
			BlockNumber:    dbLog.BlockNumber,
			BlockTimestamp: dbLog.BlockTimestamp,
			TxHash:         common.BytesToHash(dbLog.TxHash),
			TxIndex:        dbLog.TxIndex,
			BlockHash:      common.BytesToHash(dbLog.BlockHash),
			Index:          dbLog.LogIndex,
			Removed:        dbLog.Removed,
		}
		for _, topic := range dbLog.Topics {
			log.Topics = append(log.Topics, common.BytesToHash(topic))
		}
		logs = append(logs, log)
	}
	return logs, nil
}

// resolveLogRange sets the filter's block range and reports whether it can hold
// no logs. An omitted fromBlock covers the whole chain; tags and an omitted
// toBlock resolve to the latest mined block, the last one with logs.
func (s *ethService) resolveLogRange(ctx context.Context, from, to *ethrpc.BlockTag, filter *ethrpc.LogFilter) (bool, error) {
	usesTag := to == nil || to.Number == nil || (from != nil && from.Number == nil)
	var latest uint64
	if usesTag {
		var err error
		if latest, err = s.store.GetLatestEvmBlockNumber(ctx); err != nil {
			return false, apperr.DependencyError(err, "get latest EVM block number for logs")
		}
	}
	if from != nil {
		filter.FromBlock = resolveBlockTag(from, latest)
	}
	filter.ToBlock = resolveBlockTag(to, latest)
	if filter.FromBlock <= filter.ToBlock {
		return false, nil
	}
	// eth_blockNumber runs ahead of the latest mined block, so a range that ends
	// at a tag can look inverted. It holds no logs yet, which isn't an error.
	if usesTag {
		return true, nil
	}
	err := fmt.Errorf("invalid block range: fromBlock %d is after toBlock %d", filter.FromBlock, filter.ToBlock)
	return false, apperr.BadRequestError(err, err.Error())
}

// resolveBlockTag returns the block number of an eth_getLogs bound; tags and an
// omitted bound resolve to latest.
func resolveBlockTag(tag *ethrpc.BlockTag, latest uint64) uint64 {
	if tag == nil || tag.Number == nil {
		return latest
	}
	return *tag.Number
}

func (s *ethService) GetBlockByNumber(ctx context.Context, block ethrpc.BlockNumberOrHash, _ bool) (*ethrpc.RPCBlock, error) {
	var blockNum uint64
	if block.BlockNumber != nil {
		blockNum = uint64(*block.BlockNumber)
	} else {
		latestBlockNum, err := s.BlockNumber(ctx)
		if err != nil {
			return nil, err
		}
		blockNum = uint64(latestBlockNum)
	}

	if blockNum == 0 {
		return nil, nil
	}

	blockHash := common.BytesToHash(ethereum.ComputeBlockHash(s.chainID.Uint64(), blockNum))
	parentHash := common.Hash{}
	if blockNum > 1 {
		parentHash = common.BytesToHash(ethereum.ComputeBlockHash(s.chainID.Uint64(), blockNum-1))
	}

	// Synthetic blocks list no transactions, so they carry the empty-list hashes
	// that go-ethereum clients validate against.
	return &ethrpc.RPCBlock{
		Number:           hexutil.Uint64(blockNum),
		Hash:             blockHash,
		ParentHash:       parentHash,
		Nonce:            types.BlockNonce{},
		Sha3Uncles:       types.EmptyUncleHash,
		LogsBloom:        types.Bloom{},
		TransactionsRoot: types.EmptyTxsHash,
		StateRoot:        types.EmptyRootHash,
		ReceiptsRoot:     types.EmptyReceiptsHash,
		Miner:            common.Address{},
		Difficulty:       (*hexutil.Big)(big.NewInt(0)),
		TotalDifficulty:  (*hexutil.Big)(big.NewInt(0)),
		ExtraData:        []byte{},
		Size:             hexutil.Uint64(0),
		GasLimit:         hexutil.Uint64(DefaultGasLimit),
		GasUsed:          hexutil.Uint64(0),
		Timestamp:        hexutil.Uint64(blockNum * syntheticBlockTimeSeconds),
		Transactions:     []any{},
		Uncles:           []common.Hash{},
		BaseFeePerGas:    (*hexutil.Big)(big.NewInt(0)),
	}, nil
}

func (s *ethService) GetBlockByHash(ctx context.Context, hash common.Hash, fullTx bool) (*ethrpc.RPCBlock, error) {
	blockNum, err := s.store.GetBlockNumberByHash(ctx, hash.Bytes())
	if err != nil {
		return nil, apperr.DependencyError(err, fmt.Sprintf("get block number by hash %s", hash.Hex()))
	}

	if blockNum > 0 {
		blockNumHex := hexutil.Uint64(blockNum)
		return s.GetBlockByNumber(ctx, ethrpc.BlockNumberOrHash{BlockNumber: &blockNumHex}, fullTx)
	}

	return s.GetBlockByNumber(ctx, ethrpc.BlockNumberOrHash{}, fullTx)
}

func encodeUint256(v *big.Int) (hexutil.Bytes, error) {
	uint256Type, err := abi.NewType("uint256", "", nil)
	if err != nil {
		return nil, fmt.Errorf("create uint256 ABI type: %w", err)
	}
	args := abi.Arguments{{Type: uint256Type}}
	return args.Pack(v)
}

func encodeUint8(v uint8) (hexutil.Bytes, error) {
	uint8Type, err := abi.NewType("uint8", "", nil)
	if err != nil {
		return nil, fmt.Errorf("create uint8 ABI type: %w", err)
	}
	args := abi.Arguments{{Type: uint8Type}}
	return args.Pack(v)
}

func encodeString(s string) (hexutil.Bytes, error) {
	stringType, err := abi.NewType("string", "", nil)
	if err != nil {
		return nil, fmt.Errorf("create string ABI type: %w", err)
	}
	args := abi.Arguments{{Type: stringType}}
	return args.Pack(s)
}
