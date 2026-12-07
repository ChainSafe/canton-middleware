//go:build e2e

package api_test

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"

	"github.com/chainsafe/canton-middleware/tests/e2e/devstack/presets"
)

// usdcxRegistrySupply is the total supply the devstack registry publishes for
// USDCx (scripts/setup/usdcx-registry.go, -total-supply), in base units.
const usdcxRegistrySupply = 8136448420462

// TestRPC_Call_TotalSupply_USDCx verifies that totalSupply() of a token issued
// on another participant is the figure its registry publishes, scaled to the
// token's 6 decimals rather than the 10 the registry reports.
func TestRPC_Call_TotalSupply_USDCx(t *testing.T) {
	t.Parallel()

	sys := presets.NewAPIStack(t)
	ctx := context.Background()

	tokenAddr := sys.Tokens.USDCx.Address
	// A failed registry read is not repeated for a minute, so allow for one.
	deadline := time.Now().Add(90 * time.Second)
	for {
		// 0x18160ddd = keccak256("totalSupply()")[0:4]
		result, err := sys.APIServer.RPC().CallContract(ctx, ethereum.CallMsg{
			To:   &tokenAddr,
			Data: []byte{0x18, 0x16, 0x0d, 0xdd},
		}, nil)
		if err == nil {
			if got := new(big.Int).SetBytes(result); got.Cmp(big.NewInt(usdcxRegistrySupply)) != 0 {
				t.Fatalf("USDCx totalSupply = %s, want %d", got, int64(usdcxRegistrySupply))
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("eth_call totalSupply: %v", err)
		}
		time.Sleep(2 * time.Second)
	}
}
