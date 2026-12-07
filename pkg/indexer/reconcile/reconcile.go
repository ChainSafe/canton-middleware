// SPDX-License-Identifier: Apache-2.0

// Package reconcile compares the indexer's balances and total supply with the
// active holdings on the participant's ledger.
package reconcile

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/shopspring/decimal"
)

// Kind says how the indexer derives an instrument's state.
type Kind string

const (
	// KindCIP56 instruments are indexed from TokenTransferEvent: balances and supply.
	KindCIP56 Kind = "cip56"
	// KindRegistry instruments (e.g. USDCx) are indexed from Utility.Registry holdings:
	// unlocked balances only. The indexer does not track their supply.
	KindRegistry Kind = "registry"
)

// Instrument is a token's InstrumentId.
type Instrument struct {
	Admin string `json:"admin"`
	ID    string `json:"id"`
}

// Holding is one active holding contract on the ledger.
type Holding struct {
	Instrument Instrument
	Kind       Kind
	Owner      string
	Amount     decimal.Decimal
	Locked     bool
}

// IndexerState is what the indexer reports. Supply only has instruments with a token row.
type IndexerState struct {
	Supply   map[Instrument]decimal.Decimal
	Balances map[Instrument]map[string]decimal.Decimal
}

// Mismatch is one value the indexer and the ledger disagree on. Party is empty for supply.
type Mismatch struct {
	Instrument Instrument      `json:"instrument"`
	Party      string          `json:"party,omitempty"`
	Ledger     decimal.Decimal `json:"ledger"`
	Indexer    decimal.Decimal `json:"indexer"`
}

// InstrumentResult summarizes one instrument.
type InstrumentResult struct {
	Instrument    Instrument       `json:"instrument"`
	Kind          Kind             `json:"kind"`
	Holdings      int              `json:"holdings"`
	LedgerSupply  decimal.Decimal  `json:"ledger_supply"`
	IndexerSupply *decimal.Decimal `json:"indexer_supply,omitempty"`
	SupplyChecked bool             `json:"supply_checked"`
	LockedAmount  decimal.Decimal  `json:"locked_amount"`
	Parties       int              `json:"parties"`
	PartiesMatch  int              `json:"parties_match"`
}

// Report is the outcome of one comparison.
type Report struct {
	LedgerOffset int64              `json:"ledger_offset"`
	Attempt      int                `json:"attempt"`
	Instruments  []InstrumentResult `json:"instruments"`
	Mismatches   []Mismatch         `json:"mismatches"`
	// SkippedHoldings counts holdings with no owner or instrument, which aren't compared.
	SkippedHoldings int `json:"skipped_holdings"`
}

// OK reports whether every compared value matched.
func (r *Report) OK() bool { return len(r.Mismatches) == 0 }

type ledgerInstrument struct {
	kind     Kind
	holdings int
	supply   decimal.Decimal
	locked   decimal.Decimal
	balances map[string]decimal.Decimal
}

// Compare checks the indexer against the ledger holdings. CIP-56 balances count every
// holding, since TokenTransferEvent doesn't model locks; registry balances count only
// unlocked holdings, as the indexer does. Supply is compared for CIP-56 only.
func Compare(holdings []Holding, idx *IndexerState) *Report {
	ledger := aggregate(holdings)

	instruments := map[Instrument]struct{}{}
	for in := range ledger {
		instruments[in] = struct{}{}
	}
	for in := range idx.Supply {
		instruments[in] = struct{}{}
	}
	for in := range idx.Balances {
		instruments[in] = struct{}{}
	}

	rep := &Report{}
	for _, in := range sortedInstruments(instruments) {
		li := ledger[in]
		if li == nil {
			// Indexed but no active holdings left: everything should read zero.
			li = &ledgerInstrument{kind: KindCIP56, balances: map[string]decimal.Decimal{}}
		}
		res, mismatches := compareInstrument(in, li, idx)
		rep.Instruments = append(rep.Instruments, res)
		rep.Mismatches = append(rep.Mismatches, mismatches...)
	}
	return rep
}

func aggregate(holdings []Holding) map[Instrument]*ledgerInstrument {
	ledger := map[Instrument]*ledgerInstrument{}
	for _, h := range holdings {
		li := ledger[h.Instrument]
		if li == nil {
			li = &ledgerInstrument{kind: h.Kind, balances: map[string]decimal.Decimal{}}
			ledger[h.Instrument] = li
		}
		li.holdings++
		li.supply = li.supply.Add(h.Amount)
		if h.Locked {
			li.locked = li.locked.Add(h.Amount)
			if h.Kind == KindRegistry {
				continue
			}
		}
		li.balances[h.Owner] = li.balances[h.Owner].Add(h.Amount)
	}
	return ledger
}

func compareInstrument(in Instrument, li *ledgerInstrument, idx *IndexerState) (InstrumentResult, []Mismatch) {
	res := InstrumentResult{
		Instrument:   in,
		Kind:         li.kind,
		Holdings:     li.holdings,
		LedgerSupply: li.supply,
		LockedAmount: li.locked,
	}
	var mismatches []Mismatch

	if supply, ok := idx.Supply[in]; ok {
		res.IndexerSupply = &supply
	}
	if li.kind == KindCIP56 {
		res.SupplyChecked = true
		indexed := decimal.Zero
		if res.IndexerSupply != nil {
			indexed = *res.IndexerSupply
		}
		if !indexed.Equal(li.supply) {
			mismatches = append(mismatches, Mismatch{Instrument: in, Ledger: li.supply, Indexer: indexed})
		}
	}

	parties := map[string]struct{}{}
	for p := range li.balances {
		parties[p] = struct{}{}
	}
	for p := range idx.Balances[in] {
		parties[p] = struct{}{}
	}
	for _, p := range sortedKeys(parties) {
		onLedger := li.balances[p]
		indexed := idx.Balances[in][p]
		// A zero balance on both sides isn't a holder; don't count it.
		if onLedger.IsZero() && indexed.IsZero() {
			continue
		}
		res.Parties++
		if onLedger.Equal(indexed) {
			res.PartiesMatch++
			continue
		}
		mismatches = append(mismatches, Mismatch{Instrument: in, Party: p, Ledger: onLedger, Indexer: indexed})
	}
	return res, mismatches
}

// LedgerSnapshot is the ledger's active holdings at one offset.
type LedgerSnapshot struct {
	Offset   int64
	Holdings []Holding
	Skipped  int // holdings with no owner or instrument
}

// LedgerSource reads the active holdings at the current ledger end.
type LedgerSource interface {
	Snapshot(ctx context.Context) (*LedgerSnapshot, error)
}

// IndexerSource reads the indexer's state for the given instruments plus every
// instrument the indexer knows about.
type IndexerSource interface {
	State(ctx context.Context, instruments []Instrument) (*IndexerState, error)
}

// Options control retries. The indexer follows the ledger asynchronously, so a
// difference can be lag; only differences that persist across attempts are reported.
type Options struct {
	Attempts int
	Interval time.Duration
}

// Run compares until everything matches or the attempts run out, and returns the
// last report.
func Run(ctx context.Context, ledger LedgerSource, idx IndexerSource, opts Options) (*Report, error) {
	if opts.Attempts < 1 {
		opts.Attempts = 1
	}
	for attempt := 1; ; attempt++ {
		snap, err := ledger.Snapshot(ctx)
		if err != nil {
			return nil, fmt.Errorf("read ledger: %w", err)
		}
		state, err := idx.State(ctx, instrumentsOf(snap.Holdings))
		if err != nil {
			return nil, fmt.Errorf("read indexer: %w", err)
		}
		rep := Compare(snap.Holdings, state)
		rep.LedgerOffset = snap.Offset
		rep.SkippedHoldings = snap.Skipped
		rep.Attempt = attempt
		if rep.OK() || attempt >= opts.Attempts {
			return rep, nil
		}
		select {
		case <-ctx.Done():
			return rep, ctx.Err()
		case <-time.After(opts.Interval):
		}
	}
}

func instrumentsOf(holdings []Holding) []Instrument {
	set := map[Instrument]struct{}{}
	for _, h := range holdings {
		set[h.Instrument] = struct{}{}
	}
	return sortedInstruments(set)
}

func sortedInstruments(set map[Instrument]struct{}) []Instrument {
	out := make([]Instrument, 0, len(set))
	for in := range set {
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Admin < out[j].Admin
	})
	return out
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
