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
