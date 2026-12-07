// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/chainsafe/canton-middleware/pkg/indexer/reconcile"
)

func TestShortenParties(t *testing.T) {
	const (
		issuer = "issuer::1220aaaabbbbccccddddeeeeffff0000111122223333444455556666777788889999"
		alice  = "alice::1220123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"
	)
	demo := reconcile.Instrument{Admin: issuer, ID: "DEMO"}
	rep := &reconcile.Report{
		Instruments: []reconcile.InstrumentResult{{Instrument: demo}},
		Mismatches: []reconcile.Mismatch{
			{Instrument: demo, Party: alice, Ledger: decimal.NewFromInt(1), Indexer: decimal.Zero},
			{Instrument: demo, Ledger: decimal.NewFromInt(1), Indexer: decimal.Zero},
		},
	}

	short := shortenParties(rep)
	out, err := json.Marshal(short)
	require.NoError(t, err)
	assert.NotContains(t, string(out), issuer[len("issuer::"):])
	assert.NotContains(t, string(out), alice[len("alice::"):])
	assert.Equal(t, "issuer::1220aaaabbbb…", short.Instruments[0].Instrument.Admin)
	assert.Equal(t, "alice::122012345678…", short.Mismatches[0].Party)
	assert.Empty(t, short.Mismatches[1].Party, "a supply mismatch has no party")

	assert.Equal(t, issuer, rep.Instruments[0].Instrument.Admin, "the original report is unchanged")
	assert.Equal(t, alice, rep.Mismatches[0].Party)
}
