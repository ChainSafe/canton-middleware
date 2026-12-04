// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"math/big"
	"testing"
)

func TestBigIntToDecimal_TruncatesToCantonPrecision(t *testing.T) {
	tests := []struct {
		name string
		wei  string
		want string
	}{
		{name: "whole tokens", wei: "20000000000000000000", want: "20"},
		{name: "ten decimals are kept", wei: "1234567890100000000", want: "1.2345678901"},
		{name: "finer remainder is dropped", wei: "1234567890123456789", want: "1.2345678901"},
		{name: "one wei above a whole token", wei: "1000000000000000001", want: "1"},
		{name: "below Canton precision", wei: "99999999", want: "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			amount, ok := new(big.Int).SetString(tt.wei, 10)
			if !ok {
				t.Fatalf("invalid test amount %q", tt.wei)
			}
			if got := bigIntToDecimal(amount, decimalPlaces); got != tt.want {
				t.Fatalf("bigIntToDecimal(%s) = %q, want %q", tt.wei, got, tt.want)
			}
		})
	}
}
