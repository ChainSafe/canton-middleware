// SPDX-License-Identifier: Apache-2.0

package ethrpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// PendingBlock represents an atomic context for constructing a synthetic EVM block.
// All writes are grouped in a single DB transaction that also holds an exclusive
// lock on the evm_state row, serializing concurrent miners automatically.
// Call Finalize to commit; Abort is a no-op after Finalize and is safe to defer.
type PendingBlock interface {
	Number() uint64
	Hash() []byte
	// ClaimMempoolEntries atomically marks up to maxTxsPerBlock completed
	// mempool entries as mined and returns them. This caps block size to
	// prevent excessively large blocks after traffic spikes or Canton downtime.
	ClaimMempoolEntries(ctx context.Context, maxTxsPerBlock int) ([]MempoolEntry, error)
	AddEvmTransaction(ctx context.Context, tx *EvmTransaction) error
	AddEvmLog(ctx context.Context, log *EvmLog) error
	Finalize(ctx context.Context) error
	Abort(ctx context.Context) error
}

// RPCBlock represents a block in JSON-RPC format
type RPCBlock struct {
	Number           hexutil.Uint64   `json:"number"`
	Hash             common.Hash      `json:"hash"`
	ParentHash       common.Hash      `json:"parentHash"`
	Nonce            types.BlockNonce `json:"nonce"`
	Sha3Uncles       common.Hash      `json:"sha3Uncles"`
	LogsBloom        types.Bloom      `json:"logsBloom"`
	TransactionsRoot common.Hash      `json:"transactionsRoot"`
	StateRoot        common.Hash      `json:"stateRoot"`
	ReceiptsRoot     common.Hash      `json:"receiptsRoot"`
	Miner            common.Address   `json:"miner"`
	Difficulty       *hexutil.Big     `json:"difficulty"`
	TotalDifficulty  *hexutil.Big     `json:"totalDifficulty"`
	ExtraData        hexutil.Bytes    `json:"extraData"`
	Size             hexutil.Uint64   `json:"size"`
	GasLimit         hexutil.Uint64   `json:"gasLimit"`
	GasUsed          hexutil.Uint64   `json:"gasUsed"`
	Timestamp        hexutil.Uint64   `json:"timestamp"`
	Transactions     []any            `json:"transactions"`
	Uncles           []common.Hash    `json:"uncles"`
	BaseFeePerGas    *hexutil.Big     `json:"baseFeePerGas,omitempty"`
}

const (
	// MaxLogTopics is the number of indexed topic positions an EVM log carries.
	MaxLogTopics = 4
	// MaxLogResults caps one eth_getLogs response; larger queries are refused.
	MaxLogResults = 10000
	// maxFilterValues bounds the addresses, and the hashes per topic position, in one filter.
	maxFilterValues = 1000
)

// ErrTooManyLogs is returned when a log query matches more than MaxLogResults
// logs. It carries EIP-1474's -32005 "limit exceeded" code, which log-fetching
// clients take as a cue to split the block range.
var ErrTooManyLogs error = tooManyLogsError{}

type tooManyLogsError struct{}

func (tooManyLogsError) Error() string {
	return fmt.Sprintf("query returned more than %d results; narrow the block range or filters", MaxLogResults)
}

// ErrorCode implements go-ethereum's rpc.Error.
func (tooManyLogsError) ErrorCode() int { return -32005 }

// FilterQuery is the eth_getLogs filter. Addresses match as OR. Each Topics
// position matches as OR and positions match as AND; an empty list or position
// matches anything.
type FilterQuery struct {
	BlockHash *common.Hash
	FromBlock *BlockTag
	ToBlock   *BlockTag
	Addresses []common.Address
	Topics    [][]common.Hash
}

// UnmarshalJSON decodes the standard filter object: address is one address or
// an array, and each topic position is null, one hash or an array of hashes.
func (q *FilterQuery) UnmarshalJSON(data []byte) error {
	var raw struct {
		BlockHash *common.Hash      `json:"blockHash"`
		FromBlock *BlockTag         `json:"fromBlock"`
		ToBlock   *BlockTag         `json:"toBlock"`
		Address   json.RawMessage   `json:"address"`
		Topics    []json.RawMessage `json:"topics"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.BlockHash != nil && (raw.FromBlock != nil || raw.ToBlock != nil) {
		return errors.New("cannot specify both blockHash and fromBlock/toBlock")
	}

	addresses, err := decodeFilterAddresses(raw.Address)
	if err != nil {
		return err
	}

	if len(raw.Topics) > MaxLogTopics {
		return fmt.Errorf("too many topic positions: %d, the maximum is %d", len(raw.Topics), MaxLogTopics)
	}
	topics := make([][]common.Hash, len(raw.Topics))
	for i, position := range raw.Topics {
		if topics[i], err = decodeTopicPosition(position); err != nil {
			return fmt.Errorf("topics[%d]: %w", i, err)
		}
	}

	*q = FilterQuery{
		BlockHash: raw.BlockHash,
		FromBlock: raw.FromBlock,
		ToBlock:   raw.ToBlock,
		Addresses: addresses,
		Topics:    topics,
	}
	return nil
}

// decodeFilterAddresses accepts null, one address, or an array of addresses.
func decodeFilterAddresses(raw json.RawMessage) ([]common.Address, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	if !isJSONArray(raw) {
		var addr common.Address
		if err := json.Unmarshal(raw, &addr); err != nil {
			return nil, fmt.Errorf("invalid address: %w", err)
		}
		return []common.Address{addr}, nil
	}
	var addrs []common.Address
	if err := json.Unmarshal(raw, &addrs); err != nil {
		return nil, fmt.Errorf("invalid address: %w", err)
	}
	if len(addrs) > maxFilterValues {
		return nil, fmt.Errorf("too many addresses: %d, the maximum is %d", len(addrs), maxFilterValues)
	}
	return addrs, nil
}

// decodeTopicPosition accepts null, one hash, or an array of hashes. A null
// inside the array makes the whole position a wildcard, as in go-ethereum.
func decodeTopicPosition(raw json.RawMessage) ([]common.Hash, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	if !isJSONArray(raw) {
		var h common.Hash
		if err := json.Unmarshal(raw, &h); err != nil {
			return nil, fmt.Errorf("invalid topic: %w", err)
		}
		return []common.Hash{h}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("invalid topic: %w", err)
	}
	if len(items) > maxFilterValues {
		return nil, fmt.Errorf("too many topics: %d, the maximum is %d", len(items), maxFilterValues)
	}
	hashes := make([]common.Hash, 0, len(items))
	for _, item := range items {
		if isJSONNull(item) {
			return nil, nil
		}
		var h common.Hash
		if err := json.Unmarshal(item, &h); err != nil {
			return nil, fmt.Errorf("invalid topic: %w", err)
		}
		hashes = append(hashes, h)
	}
	return hashes, nil
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

func isJSONArray(raw json.RawMessage) bool {
	return strings.HasPrefix(strings.TrimSpace(string(raw)), "[")
}

// LogFilter is a resolved eth_getLogs query for the log store. Empty lists
// match anything; a non-nil BlockHash replaces the block range.
type LogFilter struct {
	Addresses [][]byte
	Topics    [MaxLogTopics][][]byte
	BlockHash []byte
	FromBlock uint64
	ToBlock   uint64
}

// BlockTag is an eth_getLogs block bound: a hex block number or a block tag.
// Number is nil for latest, pending, safe and finalized.
type BlockTag struct {
	Number *uint64
}

// UnmarshalJSON parses a hex block number or a block tag.
func (b *BlockTag) UnmarshalJSON(data []byte) error {
	var str string
	if err := json.Unmarshal(data, &str); err != nil {
		return errors.New("block number must be a hex string or a block tag")
	}
	switch str {
	case "latest", "pending", "safe", "finalized":
		return nil
	case "earliest":
		zero := uint64(0)
		b.Number = &zero
		return nil
	}
	num, err := hexutil.DecodeUint64(str)
	if err != nil {
		return fmt.Errorf("invalid block number or tag %q", str)
	}
	b.Number = &num
	return nil
}

// CallArgs represents the arguments to eth_call and eth_estimateGas
type CallArgs struct {
	From                 *common.Address `json:"from"`
	To                   *common.Address `json:"to"`
	Gas                  *hexutil.Uint64 `json:"gas"`
	GasPrice             *hexutil.Big    `json:"gasPrice"`
	MaxFeePerGas         *hexutil.Big    `json:"maxFeePerGas"`
	MaxPriorityFeePerGas *hexutil.Big    `json:"maxPriorityFeePerGas"`
	Value                *hexutil.Big    `json:"value"`
	Nonce                *hexutil.Uint64 `json:"nonce"`
	Data                 *hexutil.Bytes  `json:"data"`
	Input                *hexutil.Bytes  `json:"input"`
}

// GetData returns the input data, preferring 'input' over 'data' per EIP-2929
func (args *CallArgs) GetData() []byte {
	if args.Input != nil {
		return *args.Input
	}
	if args.Data != nil {
		return *args.Data
	}
	return nil
}

// BlockNumberOrHash represents a block number or hash parameter
type BlockNumberOrHash struct {
	BlockNumber *hexutil.Uint64 `json:"blockNumber,omitempty"`
	BlockHash   *common.Hash    `json:"blockHash,omitempty"`
}

// UnmarshalJSON implements custom unmarshaling for block parameters
// Handles: "latest", "earliest", "pending", hex block numbers, and block hashes
func (b *BlockNumberOrHash) UnmarshalJSON(data []byte) error {
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		// Handle special block tags
		switch str {
		case "latest", "earliest", "pending":
			// For now, treat all these as latest (block number will be nil)
			return nil
		default:
			// Try to parse as hex block number or hash
			if len(str) == 66 && strings.HasPrefix(str, "0x") {
				// Looks like a block hash
				hash := common.HexToHash(str)
				b.BlockHash = &hash
			} else {
				// Try to parse as block number
				var num hexutil.Uint64
				if err := num.UnmarshalText([]byte(str)); err == nil {
					b.BlockNumber = &num
				}
			}
		}
		return nil
	}

	// Try to unmarshal as object with blockNumber or blockHash fields
	type Alias BlockNumberOrHash
	aux := (*Alias)(b)
	return json.Unmarshal(data, aux)
}

// RPCReceipt represents a transaction receipt in JSON-RPC format
type RPCReceipt struct {
	TransactionHash   common.Hash     `json:"transactionHash"`
	TransactionIndex  hexutil.Uint    `json:"transactionIndex"`
	BlockHash         common.Hash     `json:"blockHash"`
	BlockNumber       hexutil.Uint64  `json:"blockNumber"`
	From              common.Address  `json:"from"`
	To                *common.Address `json:"to"`
	CumulativeGasUsed hexutil.Uint64  `json:"cumulativeGasUsed"`
	GasUsed           hexutil.Uint64  `json:"gasUsed"`
	ContractAddress   *common.Address `json:"contractAddress"`
	Logs              []*types.Log    `json:"logs"`
	LogsBloom         types.Bloom     `json:"logsBloom"`
	Status            hexutil.Uint64  `json:"status"`
	EffectiveGasPrice hexutil.Uint64  `json:"effectiveGasPrice"`
	Type              hexutil.Uint64  `json:"type"`
	// RevertReason is a non-standard, optional, human-readable failure cause
	// surfaced for status=0 receipts. Real EVM nodes don't include this — the
	// reason is encoded in revert data — but our Canton-backed receipts have
	// no on-chain revert data to encode, so we expose the Canton error message
	// directly. Standard Ethereum clients ignore unknown fields; tools that
	// care (Loop wallet, our own scripts) can render the cause to the user.
	RevertReason string `json:"revertReason,omitempty"`
	// CantonUpdateID is a non-standard, optional field with the Canton update ID
	// that settled the transfer. Omitted when unknown (e.g. transfers made before
	// it was recorded).
	CantonUpdateID string `json:"cantonUpdateId,omitempty"`
}

// RPCTransaction represents a transaction in JSON-RPC format
type RPCTransaction struct {
	Hash             common.Hash     `json:"hash"`
	Nonce            hexutil.Uint64  `json:"nonce"`
	BlockHash        *common.Hash    `json:"blockHash"`
	BlockNumber      *hexutil.Uint64 `json:"blockNumber"`
	TransactionIndex *hexutil.Uint   `json:"transactionIndex"`
	From             common.Address  `json:"from"`
	To               *common.Address `json:"to"`
	Value            *hexutil.Big    `json:"value"`
	GasPrice         *hexutil.Big    `json:"gasPrice"`
	Gas              hexutil.Uint64  `json:"gas"`
	Input            hexutil.Bytes   `json:"input"`
	V                *hexutil.Big    `json:"v"`
	R                *hexutil.Big    `json:"r"`
	S                *hexutil.Big    `json:"s"`
	Type             hexutil.Uint64  `json:"type"`
	ChainID          *hexutil.Big    `json:"chainId,omitempty"`
}

// EvmTransaction represents a synthetic EVM transaction persisted for JSON-RPC responses.
type EvmTransaction struct {
	TxHash       []byte
	FromAddress  string
	ToAddress    string
	Nonce        uint64
	Input        []byte
	ValueWei     string
	Status       uint8
	BlockNumber  uint64
	BlockHash    []byte
	TxIndex      uint
	GasUsed      uint64
	ErrorMessage string
	// CantonUpdateID is the Canton update that settled the transfer; empty when unknown.
	CantonUpdateID string
}

// EvmLog represents a synthetic EVM log persisted for JSON-RPC responses.
type EvmLog struct {
	TxHash         []byte
	LogIndex       uint
	Address        []byte   // Contract address (20 bytes)
	Topics         [][]byte // Topic hashes (each 32 bytes)
	Data           []byte
	BlockNumber    uint64
	BlockHash      []byte
	TxIndex        uint
	Removed        bool
	BlockTimestamp uint64 // Unix seconds; set by the miner at block commit time
}

// MempoolStatus is the lifecycle state of a mempool intent entry.
type MempoolStatus string

const (
	MempoolPending   MempoolStatus = "pending"   // Canton transfer submitted, not yet confirmed
	MempoolCompleted MempoolStatus = "completed" // Canton transfer succeeded; awaiting miner
	MempoolFailed    MempoolStatus = "failed"    // Canton transfer failed
	MempoolMined     MempoolStatus = "mined"     // Included in a synthetic EVM block
)

// MempoolEntry is the intent log record written by SendRawTransaction,
// processed by the submitter, and consumed by the miner.
type MempoolEntry struct {
	ID               int64
	TxHash           []byte // EVM transaction hash
	FromAddress      string // sender EVM address (hex)
	ContractAddress  string // ERC-20 contract address (hex); ToAddress in EVM tx
	RecipientAddress string // transfer target EVM address (hex); used in Transfer log
	Nonce            uint64
	Input            []byte // raw EVM calldata
	AmountData       []byte // big.Int.Bytes() of the transfer amount; used in Transfer log
	// Status is the lifecycle state observed when this record was loaded. For
	// entries returned by ClaimMempoolEntries it reflects the value the entry
	// held immediately before being sealed (completed or failed), so the miner
	// can synthesize the correct EVM transaction status (1 vs 0).
	Status         MempoolStatus
	ErrorMessage   string // populated for failed entries; surfaced via the receipt
	CantonUpdateID string // populated for completed entries; surfaced via the receipt
}

// SyncStatus represents the syncing status response
type SyncStatus struct {
	StartingBlock hexutil.Uint64 `json:"startingBlock"`
	CurrentBlock  hexutil.Uint64 `json:"currentBlock"`
	HighestBlock  hexutil.Uint64 `json:"highestBlock"`
}
