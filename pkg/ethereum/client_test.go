// SPDX-License-Identifier: Apache-2.0

package ethereum

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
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
