// SPDX-License-Identifier: Apache-2.0

package reconcile

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lapiv2 "github.com/chainsafe/canton-middleware/pkg/cantonsdk/lapi/v2"
	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/values"
	"github.com/chainsafe/canton-middleware/pkg/indexer"
)

var (
	demo  = Instrument{Admin: "issuer::1220aa", ID: "DEMO"}
	usdcx = Instrument{Admin: "registrar::1220bb", ID: "USDCx"}
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func holding(in Instrument, kind Kind, owner, amount string, locked bool) Holding {
	return Holding{Instrument: in, Kind: kind, Owner: owner, Amount: d(amount), Locked: locked}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		name     string
		holdings []Holding
		idx      *IndexerState
		want     []Mismatch
	}{
		{
			name: "CIP-56 supply and balances match, including equal values with different scale",
			holdings: []Holding{
				holding(demo, KindCIP56, "alice", "10", false),
				holding(demo, KindCIP56, "alice", "5.5", false),
				holding(demo, KindCIP56, "bob", "4.5", false),
			},
			idx: &IndexerState{
				Supply:   map[Instrument]decimal.Decimal{demo: d("20.000000000000000000")},
				Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("15.5"), "bob": d("4.50")}},
			},
		},
		{
			name:     "CIP-56 supply differs",
			holdings: []Holding{holding(demo, KindCIP56, "alice", "10", false)},
			idx: &IndexerState{
				Supply:   map[Instrument]decimal.Decimal{demo: d("9")},
				Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("10")}},
			},
			want: []Mismatch{{Instrument: demo, Ledger: d("10"), Indexer: d("9")}},
		},
		{
			name:     "CIP-56 with no token row in the indexer",
			holdings: []Holding{holding(demo, KindCIP56, "alice", "1", false)},
			idx:      &IndexerState{Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("1")}}},
			want:     []Mismatch{{Instrument: demo, Ledger: d("1"), Indexer: d("0")}},
		},
		{
			name: "balances missing on either side",
			holdings: []Holding{
				holding(demo, KindCIP56, "alice", "3", false),
			},
			idx: &IndexerState{
				Supply:   map[Instrument]decimal.Decimal{demo: d("3")},
				Balances: map[Instrument]map[string]decimal.Decimal{demo: {"bob": d("3")}},
			},
			want: []Mismatch{
				{Instrument: demo, Party: "alice", Ledger: d("3"), Indexer: d("0")},
				{Instrument: demo, Party: "bob", Ledger: d("0"), Indexer: d("3")},
			},
		},
		{
			name:     "zero balance rows are not holders",
			holdings: []Holding{holding(demo, KindCIP56, "alice", "3", false)},
			idx: &IndexerState{
				Supply:   map[Instrument]decimal.Decimal{demo: d("3")},
				Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("3"), "bob": d("0")}},
			},
		},
		{
			name: "registry balances exclude locked holdings and supply isn't compared",
			holdings: []Holding{
				holding(usdcx, KindRegistry, "alice", "2", false),
				holding(usdcx, KindRegistry, "alice", "1", true),
			},
			idx: &IndexerState{
				Supply:   map[Instrument]decimal.Decimal{usdcx: d("0")},
				Balances: map[Instrument]map[string]decimal.Decimal{usdcx: {"alice": d("2")}},
			},
		},
		{
			name: "CIP-56 balances include locked holdings",
			holdings: []Holding{
				holding(demo, KindCIP56, "alice", "2", false),
				holding(demo, KindCIP56, "alice", "1", true),
			},
			idx: &IndexerState{
				Supply:   map[Instrument]decimal.Decimal{demo: d("3")},
				Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("3")}},
			},
		},
		{
			name: "indexed instrument with no holdings left must read zero",
			idx: &IndexerState{
				Supply:   map[Instrument]decimal.Decimal{demo: d("5")},
				Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("5")}},
			},
			want: []Mismatch{
				{Instrument: demo, Ledger: d("0"), Indexer: d("5")},
				{Instrument: demo, Party: "alice", Ledger: d("0"), Indexer: d("5")},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep := Compare(tt.holdings, tt.idx)
			require.Len(t, rep.Mismatches, len(tt.want), "mismatches: %+v", rep.Mismatches)
			for i, want := range tt.want {
				got := rep.Mismatches[i]
				assert.Equal(t, want.Instrument, got.Instrument)
				assert.Equal(t, want.Party, got.Party)
				assert.True(t, want.Ledger.Equal(got.Ledger), "ledger %s != %s", got.Ledger, want.Ledger)
				assert.True(t, want.Indexer.Equal(got.Indexer), "indexer %s != %s", got.Indexer, want.Indexer)
			}
			assert.Equal(t, len(tt.want) == 0, rep.OK())
		})
	}
}

func TestCompare_Summary(t *testing.T) {
	rep := Compare(
		[]Holding{
			holding(demo, KindCIP56, "alice", "10", false),
			holding(demo, KindCIP56, "bob", "5", false),
			holding(usdcx, KindRegistry, "alice", "1", true),
		},
		&IndexerState{
			Supply:   map[Instrument]decimal.Decimal{demo: d("15")},
			Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("10"), "bob": d("4")}},
		},
	)
	require.Len(t, rep.Instruments, 2)

	got := rep.Instruments[0]
	assert.Equal(t, demo, got.Instrument)
	assert.True(t, got.SupplyChecked)
	assert.Equal(t, 2, got.Holdings)
	assert.Equal(t, 2, got.Parties)
	assert.Equal(t, 1, got.PartiesMatch)

	got = rep.Instruments[1]
	assert.Equal(t, usdcx, got.Instrument)
	assert.False(t, got.SupplyChecked)
	assert.True(t, got.LockedAmount.Equal(d("1")))
	assert.Equal(t, 0, got.Parties, "a fully locked registry balance isn't a holder")
}

type fakeLedger struct {
	snapshots [][]Holding
	skipped   int
}

func (f *fakeLedger) Snapshot(context.Context) (*LedgerSnapshot, error) {
	s := f.snapshots[0]
	if len(f.snapshots) > 1 {
		f.snapshots = f.snapshots[1:]
	}
	return &LedgerSnapshot{Offset: 42, Holdings: s, Skipped: f.skipped}, nil
}

type fakeIndexer struct{ states []*IndexerState }

func (f *fakeIndexer) State(context.Context, []Instrument) (*IndexerState, error) {
	s := f.states[0]
	if len(f.states) > 1 {
		f.states = f.states[1:]
	}
	return s, nil
}

func TestRun_RetriesUntilTheIndexerCatchesUp(t *testing.T) {
	ledger := &fakeLedger{snapshots: [][]Holding{{holding(demo, KindCIP56, "alice", "10", false)}}}
	lagging := &IndexerState{
		Supply:   map[Instrument]decimal.Decimal{demo: d("5")},
		Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("5")}},
	}
	caughtUp := &IndexerState{
		Supply:   map[Instrument]decimal.Decimal{demo: d("10")},
		Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("10")}},
	}

	rep, err := Run(context.Background(), ledger, &fakeIndexer{states: []*IndexerState{lagging, caughtUp}},
		Options{Attempts: 3, Interval: time.Millisecond})
	require.NoError(t, err)
	assert.True(t, rep.OK())
	assert.Equal(t, 2, rep.Attempt)
	assert.Equal(t, int64(42), rep.LedgerOffset)
}

func TestRun_ReportsAPersistentMismatch(t *testing.T) {
	ledger := &fakeLedger{snapshots: [][]Holding{{holding(demo, KindCIP56, "alice", "10", false)}}}
	stale := &IndexerState{
		Supply:   map[Instrument]decimal.Decimal{demo: d("5")},
		Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("5")}},
	}

	rep, err := Run(context.Background(), ledger, &fakeIndexer{states: []*IndexerState{stale}},
		Options{Attempts: 3, Interval: time.Millisecond})
	require.NoError(t, err)
	assert.False(t, rep.OK())
	assert.Equal(t, 3, rep.Attempt)
	assert.Len(t, rep.Mismatches, 2)
}

func TestRun_ReportsSkippedHoldings(t *testing.T) {
	ledger := &fakeLedger{snapshots: [][]Holding{{holding(demo, KindCIP56, "alice", "10", false)}}, skipped: 2}
	state := &IndexerState{
		Supply:   map[Instrument]decimal.Decimal{demo: d("10")},
		Balances: map[Instrument]map[string]decimal.Decimal{demo: {"alice": d("10")}},
	}

	rep, err := Run(context.Background(), ledger, &fakeIndexer{states: []*IndexerState{state}}, Options{Attempts: 1})
	require.NoError(t, err)
	assert.True(t, rep.OK(), "skipped holdings aren't compared, so they don't cause a mismatch")
	assert.Equal(t, 2, rep.SkippedHoldings)
}

type fakeACS struct{ events []*lapiv2.CreatedEvent }

func (*fakeACS) GetLedgerEnd(context.Context) (int64, error) { return 7, nil }

func (f *fakeACS) GetActiveContractsForAnyParty(context.Context, int64, ...*lapiv2.Identifier) ([]*lapiv2.CreatedEvent, error) {
	return f.events, nil
}

func TestLedger_Snapshot_SkipsHoldingsWithoutAnInstrument(t *testing.T) {
	tid := &lapiv2.Identifier{ModuleName: cip56HoldingModule, EntityName: cip56HoldingEntity}
	current := &lapiv2.CreatedEvent{ContractId: "c1", TemplateId: tid, CreateArguments: record(map[string]*lapiv2.Value{
		"owner":        values.PartyValue("alice"),
		"instrumentId": values.EncodeInstrumentId(demo.Admin, demo.ID),
		"amount":       values.NumericValue("5"),
		"lock":         none(),
	})}
	// A CIP-56 holding from before 2.0 has no instrumentId.
	pre20 := &lapiv2.CreatedEvent{ContractId: "c0", TemplateId: tid, CreateArguments: record(map[string]*lapiv2.Value{
		"owner":  values.PartyValue("bob"),
		"amount": values.NumericValue("3"),
		"lock":   none(),
	})}

	snap, err := NewLedger(&fakeACS{events: []*lapiv2.CreatedEvent{pre20, current}}, "pkg", "", nil).Snapshot(context.Background())
	require.NoError(t, err)
	assert.Equal(t, int64(7), snap.Offset)
	assert.Equal(t, 1, snap.Skipped)
	require.Len(t, snap.Holdings, 1)
	assert.Equal(t, "alice", snap.Holdings[0].Owner)
}

type fakeIndexerClient struct {
	tokens   []*indexer.Token
	balances map[Instrument][]*indexer.Balance
}

func paginate[T any](items []T, p indexer.Pagination) *indexer.Page[T] {
	start := (p.Page - 1) * p.Limit
	end := start + p.Limit
	if start > len(items) {
		start = len(items)
	}
	if end > len(items) {
		end = len(items)
	}
	return &indexer.Page[T]{Items: items[start:end], Total: int64(len(items)), Page: p.Page, Limit: p.Limit}
}

func (f *fakeIndexerClient) ListTokens(_ context.Context, p indexer.Pagination) (*indexer.Page[*indexer.Token], error) {
	return paginate(f.tokens, p), nil
}

func (f *fakeIndexerClient) ListBalancesForToken(
	_ context.Context, admin, id string, p indexer.Pagination,
) (*indexer.Page[*indexer.Balance], error) {
	return paginate(f.balances[Instrument{Admin: admin, ID: id}], p), nil
}

func TestIndexer_State_PagesAndIncludesInstrumentsWithoutATokenRow(t *testing.T) {
	client := &fakeIndexerClient{
		tokens:   []*indexer.Token{{InstrumentAdmin: demo.Admin, InstrumentID: demo.ID, TotalSupply: "450"}},
		balances: map[Instrument][]*indexer.Balance{},
	}
	for i := range 450 {
		client.balances[demo] = append(client.balances[demo],
			&indexer.Balance{PartyID: fmt.Sprintf("p%03d", i), InstrumentAdmin: demo.Admin, InstrumentID: demo.ID, Amount: "1"})
	}
	client.balances[usdcx] = []*indexer.Balance{{PartyID: "alice", Amount: "2.5"}}

	state, err := NewIndexer(client).State(context.Background(), []Instrument{usdcx})
	require.NoError(t, err)
	assert.Len(t, state.Balances[demo], 450, "all three pages read")
	assert.True(t, state.Supply[demo].Equal(d("450")))
	assert.True(t, state.Balances[usdcx]["alice"].Equal(d("2.5")))
	_, hasUSDCxSupply := state.Supply[usdcx]
	assert.False(t, hasUSDCxSupply)
}

func record(fields map[string]*lapiv2.Value) *lapiv2.Record {
	r := &lapiv2.Record{}
	for label, v := range fields {
		r.Fields = append(r.Fields, &lapiv2.RecordField{Label: label, Value: v})
	}
	return r
}

func none() *lapiv2.Value {
	return &lapiv2.Value{Sum: &lapiv2.Value_Optional{Optional: &lapiv2.Optional{}}}
}

func some(v *lapiv2.Value) *lapiv2.Value {
	return &lapiv2.Value{Sum: &lapiv2.Value_Optional{Optional: &lapiv2.Optional{Value: v}}}
}

func TestDecodeHolding(t *testing.T) {
	cip56 := &lapiv2.CreatedEvent{
		ContractId: "c1",
		TemplateId: &lapiv2.Identifier{ModuleName: cip56HoldingModule, EntityName: cip56HoldingEntity},
		CreateArguments: record(map[string]*lapiv2.Value{
			"owner":        values.PartyValue("alice"),
			"instrumentId": values.EncodeInstrumentId(demo.Admin, demo.ID),
			"amount":       values.NumericValue("12.5000000000"),
			"lock":         none(),
		}),
	}
	h, ok, err := decodeHolding(cip56)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, KindCIP56, h.Kind)
	assert.Equal(t, demo, h.Instrument)
	assert.Equal(t, "alice", h.Owner)
	assert.True(t, h.Amount.Equal(d("12.5")))
	assert.False(t, h.Locked)

	registry := &lapiv2.CreatedEvent{
		ContractId: "c2",
		TemplateId: &lapiv2.Identifier{ModuleName: registryHoldingModule, EntityName: registryHoldingEntity},
		CreateArguments: record(map[string]*lapiv2.Value{
			"owner":     values.PartyValue("bob"),
			"registrar": values.PartyValue(usdcx.Admin),
			"instrument": {Sum: &lapiv2.Value_Record{Record: record(map[string]*lapiv2.Value{
				"source": values.PartyValue("someone-else"),
				"id":     values.TextValue(usdcx.ID),
			})}},
			"amount": values.NumericValue("1"),
			"lock":   some(values.TextValue("held")),
		}),
	}
	h, ok, err = decodeHolding(registry)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, KindRegistry, h.Kind)
	assert.Equal(t, usdcx, h.Instrument, "admin is the registrar, as the indexer keys it")
	assert.True(t, h.Locked)

	_, ok, err = decodeHolding(&lapiv2.CreatedEvent{TemplateId: &lapiv2.Identifier{ModuleName: "Other", EntityName: "Thing"}})
	require.NoError(t, err)
	assert.False(t, ok)

	cip56.CreateArguments = record(map[string]*lapiv2.Value{"owner": values.PartyValue("alice")})
	_, _, err = decodeHolding(cip56)
	require.ErrorIs(t, err, errUnreadable)

	// A readable holding with a malformed amount is still an error, not a skip.
	cip56.CreateArguments = record(map[string]*lapiv2.Value{
		"owner":        values.PartyValue("alice"),
		"instrumentId": values.EncodeInstrumentId(demo.Admin, demo.ID),
		"amount":       values.NumericValue("not-a-number"),
		"lock":         none(),
	})
	_, _, err = decodeHolding(cip56)
	require.Error(t, err)
	assert.NotErrorIs(t, err, errUnreadable)
}
