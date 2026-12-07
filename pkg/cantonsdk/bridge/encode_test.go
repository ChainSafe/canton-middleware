// SPDX-License-Identifier: Apache-2.0

package bridge

import "testing"

// CompleteWithdrawal takes only evmTxHash (Bridge.Contracts in canton-erc20).
// Canton rejects a command that carries any other non-optional field.
func TestEncodeCompleteWithdrawalArgs(t *testing.T) {
	fields := encodeCompleteWithdrawalArgs("0xrelease").GetFields()
	if len(fields) != 1 {
		t.Fatalf("expected exactly one argument, got %d", len(fields))
	}
	if fields[0].GetLabel() != "evmTxHash" || fields[0].GetValue().GetText() != "0xrelease" {
		t.Fatalf("unexpected argument: %v", fields[0])
	}
}
