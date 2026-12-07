// SPDX-License-Identifier: Apache-2.0

package token

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/shopspring/decimal"

	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/values"
)

// ErrAmountTooPrecise reports an amount with more decimal places than a Canton
// Decimal holds.
var ErrAmountTooPrecise = fmt.Errorf("amount has more than %d decimal places", values.DecimalScale)

// ErrNonPositiveAmount reports a transfer of zero or less. A CIP-56 transfer must
// move a positive amount, although ERC-20 allows zero.
var ErrNonPositiveAmount = errors.New("amount must be greater than zero")

// CheckTransferAmount returns an error for an amount Canton would reject on every
// attempt: zero or less, or finer than its Decimal.
func CheckTransferAmount(amount *big.Int, decimals uint8) error {
	if amount == nil {
		return errors.New("amount is required")
	}
	if amount.Sign() <= 0 {
		return ErrNonPositiveAmount
	}
	return CheckCantonPrecision(amount, decimals)
}

// CheckCantonPrecision returns ErrAmountTooPrecise if amount, in base units of a
// token with the given decimals, has more decimal places than Canton holds.
// Canton rejects such an amount, and truncating it would move less than the
// holder signed for.
func CheckCantonPrecision(amount *big.Int, decimals uint8) error {
	if amount == nil {
		return errors.New("amount is required")
	}
	if int(decimals) <= values.DecimalScale {
		return nil
	}
	const base = 10
	step := new(big.Int).Exp(big.NewInt(base), big.NewInt(int64(decimals)-values.DecimalScale), nil)
	if new(big.Int).Rem(amount, step).Sign() != 0 {
		return fmt.Errorf("%w: %s", ErrAmountTooPrecise, decimal.NewFromBigInt(amount, -int32(decimals)).String())
	}
	return nil
}
