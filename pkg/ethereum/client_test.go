// SPDX-License-Identifier: Apache-2.0

package ethereum

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"go.uber.org/zap"

	"github.com/chainsafe/canton-middleware/pkg/ethereum/contracts"
)

func TestChunkRange(t *testing.T) {
	tests := []struct {
		name     string
		start    uint64
		end      uint64
		maxRange uint64
		want     []blockRange
	}{
		{
			name:  "single chunk fits exactly",
			start: 1, end: 5, maxRange: 5,
			want: []blockRange{{1, 5}},
		},
		{
			name:  "range smaller than max",
			start: 10, end: 12, maxRange: 100,
			want: []blockRange{{10, 12}},
		},
		{
			name:  "splits into multiple chunks",
			start: 1, end: 25, maxRange: 10,
			want: []blockRange{{1, 10}, {11, 20}, {21, 25}},
		},
		{
			name:  "exact multiple of maxRange",
			start: 1, end: 30, maxRange: 10,
			want: []blockRange{{1, 10}, {11, 20}, {21, 30}},
		},
		{
			name:  "single block range",
			start: 42, end: 42, maxRange: 100,
			want: []blockRange{{42, 42}},
		},
		{
			name:  "start greater than end returns nil",
			start: 10, end: 5, maxRange: 10,
			want: nil,
		},
		{
			name:  "zero maxRange returns nil",
			start: 1, end: 10, maxRange: 0,
			want: nil,
		},
		{
			name:  "maxRange of one yields single-block chunks",
			start: 7, end: 9, maxRange: 1,
			want: []blockRange{{7, 7}, {8, 8}, {9, 9}},
		},
		{
			name:  "large maxRange avoids overflow",
			start: 2, end: 10, maxRange: ^uint64(0),
			want: []blockRange{{2, 10}},
		},
		{
			name:  "range ending at uint64 max terminates",
			start: ^uint64(0) - 1, end: ^uint64(0), maxRange: 1,
			want: []blockRange{{^uint64(0) - 1, ^uint64(0) - 1}, {^uint64(0), ^uint64(0)}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := chunkRange(tt.start, tt.end, tt.maxRange)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("chunkRange(%d,%d,%d) = %v, want %v",
					tt.start, tt.end, tt.maxRange, got, tt.want)
			}
		})
	}
}

func TestSearchFloor(t *testing.T) {
	tests := []struct {
		name       string
		head       uint64
		startBlock int64
		window     uint64
		want       uint64
	}{
		{name: "window below head", head: 50_000, window: 10_000, want: 40_000},
		{name: "start block above window", head: 50_000, startBlock: 45_000, window: 10_000, want: 45_000},
		{name: "head inside window", head: 5_000, window: 10_000, want: 0},
		{name: "head inside window with start block", head: 5_000, startBlock: 1_000, window: 10_000, want: 1_000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := searchFloor(tt.head, tt.startBlock, tt.window); got != tt.want {
				t.Fatalf("searchFloor() = %d, want %d", got, tt.want)
			}
		})
	}
}

type fakeReceiptBackend struct {
	receipt *types.Receipt
	err     error
}

func (f *fakeReceiptBackend) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	return f.receipt, f.err
}

func (*fakeReceiptBackend) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return nil, nil
}

func TestWaitForSuccess(t *testing.T) {
	tx := types.NewTx(&types.LegacyTx{Nonce: 1})

	tests := []struct {
		name    string
		backend *fakeReceiptBackend
		timeout time.Duration
		wantErr string
	}{
		{
			name:    "successful receipt",
			backend: &fakeReceiptBackend{receipt: &types.Receipt{Status: types.ReceiptStatusSuccessful, BlockNumber: big.NewInt(7)}},
			timeout: time.Second,
		},
		{
			name:    "reverted receipt",
			backend: &fakeReceiptBackend{receipt: &types.Receipt{Status: types.ReceiptStatusFailed, BlockNumber: big.NewInt(7)}},
			timeout: time.Second,
			wantErr: "reverted in block 7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := waitForSuccess(context.Background(), tt.backend, tx, tt.timeout)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestWaitForSuccess_NotMinedBeforeTimeout(t *testing.T) {
	tx := types.NewTx(&types.LegacyTx{Nonce: 1})
	err := waitForSuccess(context.Background(), &fakeReceiptBackend{err: ethereum.NotFound}, tx, 10*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	var pending *PendingReleaseError
	if !errors.As(err, &pending) || pending.TxHash != tx.Hash() {
		t.Fatalf("expected a PendingReleaseError for %s, got %v", tx.Hash().Hex(), err)
	}
}

func TestWaitForSuccess_RevertIsNotPending(t *testing.T) {
	tx := types.NewTx(&types.LegacyTx{Nonce: 1})
	backend := &fakeReceiptBackend{receipt: &types.Receipt{Status: types.ReceiptStatusFailed, BlockNumber: big.NewInt(7)}}
	var pending *PendingReleaseError
	if err := waitForSuccess(context.Background(), backend, tx, time.Second); errors.As(err, &pending) {
		t.Fatalf("a reverted release must not be reported as pending: %v", err)
	}
}

// fakePauseBackend answers the bridge's paused() call. Other ContractBackend
// methods panic through the nil embedded interface.
type fakePauseBackend struct {
	bind.ContractBackend
	paused bool
	err    error
}

func (f fakePauseBackend) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make([]byte, 32)
	if f.paused {
		out[31] = 1
	}
	return out, nil
}

func TestRevertError(t *testing.T) {
	cause := errors.New("execution reverted")
	tests := []struct {
		name       string
		backend    fakePauseBackend
		wantPaused bool
	}{
		{name: "paused bridge", backend: fakePauseBackend{paused: true}, wantPaused: true},
		{name: "other revert", backend: fakePauseBackend{}},
		{name: "pause state unknown", backend: fakePauseBackend{err: errors.New("rpc down")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bridge, err := contracts.NewCantonBridge(common.Address{}, tt.backend)
			if err != nil {
				t.Fatalf("bind bridge: %v", err)
			}
			c := &Client{bridge: bridge, metrics: NewNopMetrics(), logger: zap.NewNop()}

			got := c.revertError(context.Background(), cause)
			if !errors.Is(got, cause) {
				t.Fatalf("revertError() = %v, want it to wrap the cause", got)
			}
			if errors.Is(got, ErrBridgePaused) != tt.wantPaused || errors.Is(got, ErrReleaseWouldRevert) == tt.wantPaused {
				t.Fatalf("revertError() = %v, want paused=%v", got, tt.wantPaused)
			}
		})
	}
}

// fakeLogBackend serves logs by block range. Other ContractBackend methods
// panic through the nil embedded interface.
type fakeLogBackend struct {
	bind.ContractBackend
	logs    []types.Log
	queried [][2]uint64
}

func (f *fakeLogBackend) FilterLogs(_ context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	from, to := q.FromBlock.Uint64(), q.ToBlock.Uint64()
	f.queried = append(f.queried, [2]uint64{from, to})
	var out []types.Log
	for _, l := range f.logs {
		if l.BlockNumber >= from && l.BlockNumber <= to && matchesTopics(l, q.Topics) {
			out = append(out, l)
		}
	}
	return out, nil
}

// matchesTopics applies an eth_getLogs topic filter: each non-empty position
// must contain the log's topic at that position.
func matchesTopics(l types.Log, filter [][]common.Hash) bool {
	for i, allowed := range filter {
		if len(allowed) == 0 {
			continue
		}
		if i >= len(l.Topics) || !slices.Contains(allowed, l.Topics[i]) {
			return false
		}
	}
	return true
}

func withdrawLog(t *testing.T, block uint64, txHash common.Hash, token, recipient common.Address, key [32]byte) types.Log {
	t.Helper()
	parsed, err := contracts.CantonBridgeMetaData.GetAbi()
	if err != nil {
		t.Fatalf("bridge ABI: %v", err)
	}
	ev := parsed.Events["WithdrawFromCanton"]
	data, err := ev.Inputs.NonIndexed().Pack(big.NewInt(1), big.NewInt(0), key)
	if err != nil {
		t.Fatalf("pack event data: %v", err)
	}
	return types.Log{
		Topics:      []common.Hash{ev.ID, common.BytesToHash(token.Bytes()), common.BytesToHash(recipient.Bytes())},
		Data:        data,
		BlockNumber: block,
		TxHash:      txHash,
	}
}

func newSearchClient(t *testing.T, backend *fakeLogBackend) *Client {
	t.Helper()
	bridge, err := contracts.NewCantonBridge(common.Address{}, backend)
	if err != nil {
		t.Fatalf("bind bridge: %v", err)
	}
	return &Client{
		config:  &Config{MaxBlockRange: 100},
		bridge:  bridge,
		metrics: NewNopMetrics(),
		logger:  zap.NewNop(),
	}
}

func TestFindWithdrawalFrom_NewestFirstAndStopsOnMatch(t *testing.T) {
	token := common.HexToAddress("0x2222222222222222222222222222222222222222")
	recipient := common.HexToAddress("0x1111111111111111111111111111111111111111")
	key := [32]byte{0xab}
	other := [32]byte{0xcd}
	release := common.HexToHash("0xbeef")

	// The first log carries the key but pays another recipient: the recipient
	// filter must exclude it.
	backend := &fakeLogBackend{logs: []types.Log{
		withdrawLog(t, 220, common.HexToHash("0x02"), token, common.HexToAddress("0x3333"), key),
		withdrawLog(t, 150, common.HexToHash("0x01"), token, recipient, other),
		withdrawLog(t, 120, release, token, recipient, key),
	}}
	c := newSearchClient(t, backend)

	got, found, err := c.findWithdrawalFrom(context.Background(), 250, token, recipient, key)
	if err != nil || !found || got != release {
		t.Fatalf("expected release %s, got %s found=%v err=%v", release.Hex(), got.Hex(), found, err)
	}
	// Chunks [200,250] then [100,199]; the match stops the search before [0,99].
	want := [][2]uint64{{200, 250}, {100, 199}}
	if !reflect.DeepEqual(backend.queried, want) {
		t.Fatalf("queried ranges = %v, want %v", backend.queried, want)
	}
}

func TestFindWithdrawalFrom_NotFound(t *testing.T) {
	token := common.HexToAddress("0x2222222222222222222222222222222222222222")
	recipient := common.HexToAddress("0x1111111111111111111111111111111111111111")
	backend := &fakeLogBackend{logs: []types.Log{
		withdrawLog(t, 150, common.HexToHash("0x01"), token, recipient, [32]byte{0xcd}),
	}}
	c := newSearchClient(t, backend)

	_, found, err := c.findWithdrawalFrom(context.Background(), 250, token, recipient, [32]byte{0xab})
	if err != nil || found {
		t.Fatalf("expected not found, got found=%v err=%v", found, err)
	}
	if len(backend.queried) != 3 {
		t.Fatalf("expected all 3 chunks searched, got %v", backend.queried)
	}
}

type fakeRPCError struct {
	code int
	msg  string
}

func (e fakeRPCError) Error() string  { return e.msg }
func (e fakeRPCError) ErrorCode() int { return e.code }

func TestIsExecutionRevert(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "revert by code", err: fakeRPCError{code: executionRevertedCode, msg: "Pausable: paused"}, want: true},
		{name: "revert by message", err: errors.New("execution reverted: Amount exceeds maximum"), want: true},
		{name: "wrapped revert", err: fmt.Errorf("estimate gas: %w", fakeRPCError{code: executionRevertedCode, msg: "paused"}), want: true},
		{name: "other rpc error", err: fakeRPCError{code: -32000, msg: "header not found"}, want: false},
		{name: "transport error", err: context.DeadlineExceeded, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isExecutionRevert(tt.err); got != tt.want {
				t.Fatalf("isExecutionRevert(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
