// SPDX-License-Identifier: Apache-2.0

package token_test

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/chainsafe/canton-middleware/pkg/token"
)

func TestCheckCantonPrecision(t *testing.T) {
	tests := []struct {
		name     string
		amount   string
		decimals uint8
		wantErr  bool
	}{
		{name: "18 decimals: whole tokens", amount: "20000000000000000000", decimals: 18},
		{name: "18 decimals: exactly 10 decimal places", amount: "1234567890100000000", decimals: 18},
		{name: "18 decimals: 11 decimal places", amount: "1234567890110000000", decimals: 18, wantErr: true},
		{name: "18 decimals: one base unit", amount: "1", decimals: 18, wantErr: true},
		{name: "18 decimals: half a token plus one base unit", amount: "500000000000000001", decimals: 18, wantErr: true},
		{name: "18 decimals: zero", amount: "0", decimals: 18},
		{name: "11 decimals: one base unit", amount: "1", decimals: 11, wantErr: true},
		{name: "11 decimals: ten base units", amount: "10", decimals: 11},
		{name: "10 decimals: one base unit", amount: "1", decimals: 10},
		{name: "6 decimals: one base unit", amount: "1", decimals: 6},
		{name: "0 decimals: any amount", amount: "7", decimals: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			amount, ok := new(big.Int).SetString(tt.amount, 10)
			require.True(t, ok)
			err := token.CheckCantonPrecision(amount, tt.decimals)
			if tt.wantErr {
				require.ErrorIs(t, err, token.ErrAmountTooPrecise)
				return
			}
			require.NoError(t, err)
		})
	}

	t.Run("error names the amount in tokens", func(t *testing.T) {
		err := token.CheckCantonPrecision(big.NewInt(500_000_000_000_000_001), 18)
		assert.EqualError(t, err, "amount has more than 10 decimal places: 0.500000000000000001")
	})

	t.Run("nil amount is an error", func(t *testing.T) {
		require.Error(t, token.CheckCantonPrecision(nil, 18))
	})
}

func TestCheckTransferAmount(t *testing.T) {
	require.ErrorIs(t, token.CheckTransferAmount(big.NewInt(0), 18), token.ErrNonPositiveAmount)
	require.ErrorIs(t, token.CheckTransferAmount(big.NewInt(-1), 6), token.ErrNonPositiveAmount)
	require.ErrorIs(t, token.CheckTransferAmount(big.NewInt(1), 18), token.ErrAmountTooPrecise)
	require.NoError(t, token.CheckTransferAmount(big.NewInt(100_000_000), 18))
	require.NoError(t, token.CheckTransferAmount(big.NewInt(1), 6))
	require.Error(t, token.CheckTransferAmount(nil, 18))
}
