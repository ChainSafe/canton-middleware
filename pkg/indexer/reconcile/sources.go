// SPDX-License-Identifier: Apache-2.0

package reconcile

import (
	"context"
	"errors"
	"fmt"

	"github.com/shopspring/decimal"

	lapiv2 "github.com/chainsafe/canton-middleware/pkg/cantonsdk/lapi/v2"
	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/values"
	"github.com/chainsafe/canton-middleware/pkg/indexer"
)

const (
	cip56HoldingModule    = "CIP56.Token"
	cip56HoldingEntity    = "CIP56Holding"
	registryHoldingModule = "Utility.Registry.Holding.V0.Holding"
	registryHoldingEntity = "Holding"

	// pageLimit is the indexer's maximum page size.
	pageLimit = 200
)

// errUnreadable marks a holding with no owner or instrument, such as a CIP-56 holding
// created before 2.0, which has no instrumentId. These are counted and skipped.
var errUnreadable = errors.New("no owner or instrument")

// ACSReader is the part of the ledger client the ledger source needs.
type ACSReader interface {
	GetLedgerEnd(ctx context.Context) (int64, error)
	GetActiveContractsForAnyParty(ctx context.Context, offset int64, templateIDs ...*lapiv2.Identifier) ([]*lapiv2.CreatedEvent, error)
}

// Ledger reads the holding templates the indexer tracks, across every party on the
// participant, so it sees what the indexer's stream sees.
type Ledger struct {
	acs                      ACSReader
	cip56PackageID           string
	registryHoldingPackageID string
	trackedCIP56             map[Instrument]bool // nil = every CIP-56 instrument
}

// NewLedger takes the package references from the indexer config (cip56_package_id,
// utility_registry_holding_package_id). An empty registry package skips registry holdings.
// A non-nil whitelist limits CIP-56 holdings to those instruments, as filter_mode: whitelist does.
func NewLedger(acs ACSReader, cip56PackageID, registryHoldingPackageID string, whitelist []Instrument) *Ledger {
	l := &Ledger{acs: acs, cip56PackageID: cip56PackageID, registryHoldingPackageID: registryHoldingPackageID}
	if whitelist != nil {
		l.trackedCIP56 = map[Instrument]bool{}
		for _, in := range whitelist {
			l.trackedCIP56[in] = true
		}
	}
	return l
}

// Snapshot returns the ledger end and the holdings active at it.
func (l *Ledger) Snapshot(ctx context.Context) (*LedgerSnapshot, error) {
	end, err := l.acs.GetLedgerEnd(ctx)
	if err != nil {
		return nil, err
	}
	if end == 0 {
		return &LedgerSnapshot{}, nil
	}

	templates := []*lapiv2.Identifier{{
		PackageId: l.cip56PackageID, ModuleName: cip56HoldingModule, EntityName: cip56HoldingEntity,
	}}
	if l.registryHoldingPackageID != "" {
		templates = append(templates, &lapiv2.Identifier{
			PackageId: l.registryHoldingPackageID, ModuleName: registryHoldingModule, EntityName: registryHoldingEntity,
		})
	}
	events, err := l.acs.GetActiveContractsForAnyParty(ctx, end, templates...)
	if err != nil {
		return nil, err
	}

	snap := &LedgerSnapshot{Offset: end, Holdings: make([]Holding, 0, len(events))}
	for _, ce := range events {
		h, ok, err := decodeHolding(ce)
		if errors.Is(err, errUnreadable) {
			snap.Skipped++
			continue
		}
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if h.Kind == KindCIP56 && l.trackedCIP56 != nil && !l.trackedCIP56[h.Instrument] {
			continue
		}
		snap.Holdings = append(snap.Holdings, h)
	}
	return snap, nil
}

// decodeHolding maps either holding template to a Holding. Registry holdings use
// registrar as the instrument admin, as the indexer does.
func decodeHolding(ce *lapiv2.CreatedEvent) (Holding, bool, error) {
	tid := ce.GetTemplateId()
	fields := values.RecordToMap(ce.GetCreateArguments())

	var h Holding
	switch {
	case tid.GetModuleName() == cip56HoldingModule && tid.GetEntityName() == cip56HoldingEntity:
		h.Kind = KindCIP56
		h.Instrument.Admin, h.Instrument.ID = values.DecodeInstrumentId(fields["instrumentId"])
	case tid.GetModuleName() == registryHoldingModule && tid.GetEntityName() == registryHoldingEntity:
		h.Kind = KindRegistry
		h.Instrument = Instrument{Admin: values.Party(fields["registrar"]), ID: values.NestedTextField(fields["instrument"], "id")}
	default:
		return Holding{}, false, nil
	}

	h.Owner = values.Party(fields["owner"])
	if h.Owner == "" || h.Instrument.ID == "" {
		return Holding{}, false, fmt.Errorf("holding %s: %w", ce.GetContractId(), errUnreadable)
	}
	h.Locked = !values.IsNone(fields["lock"])
	amount, err := decimal.NewFromString(values.Numeric(fields["amount"]))
	if err != nil {
		return Holding{}, false, fmt.Errorf("holding %s: amount: %w", ce.GetContractId(), err)
	}
	h.Amount = amount
	return h, true, nil
}

// IndexerClient is the part of the indexer HTTP client the indexer source needs.
type IndexerClient interface {
	ListTokens(ctx context.Context, p indexer.Pagination) (*indexer.Page[*indexer.Token], error)
	ListBalancesForToken(ctx context.Context, admin, id string, p indexer.Pagination) (*indexer.Page[*indexer.Balance], error)
}

// Indexer reads supply and balances through the indexer's query API.
type Indexer struct {
	client IndexerClient
}

// NewIndexer wraps an indexer client.
func NewIndexer(client IndexerClient) *Indexer { return &Indexer{client: client} }

// State returns the supply of every indexed token and the balances of those tokens
// plus the given instruments, which may have balances but no token row.
func (x *Indexer) State(ctx context.Context, instruments []Instrument) (*IndexerState, error) {
	state := &IndexerState{
		Supply:   map[Instrument]decimal.Decimal{},
		Balances: map[Instrument]map[string]decimal.Decimal{},
	}

	all := map[Instrument]struct{}{}
	for _, in := range instruments {
		all[in] = struct{}{}
	}
	for page := 1; ; page++ {
		res, err := x.client.ListTokens(ctx, indexer.Pagination{Page: page, Limit: pageLimit})
		if err != nil {
			return nil, fmt.Errorf("list tokens: %w", err)
		}
		for _, t := range res.Items {
			in := Instrument{Admin: t.InstrumentAdmin, ID: t.InstrumentID}
			supply, err := decimal.NewFromString(t.TotalSupply)
			if err != nil {
				return nil, fmt.Errorf("token %s supply: %w", in.ID, err)
			}
			state.Supply[in] = supply
			all[in] = struct{}{}
		}
		if int64(page*pageLimit) >= res.Total || len(res.Items) == 0 {
			break
		}
	}

	for _, in := range sortedInstruments(all) {
		balances := map[string]decimal.Decimal{}
		for page := 1; ; page++ {
			res, err := x.client.ListBalancesForToken(ctx, in.Admin, in.ID, indexer.Pagination{Page: page, Limit: pageLimit})
			if err != nil {
				return nil, fmt.Errorf("list balances for %s: %w", in.ID, err)
			}
			for _, b := range res.Items {
				amount, err := decimal.NewFromString(b.Amount)
				if err != nil {
					return nil, fmt.Errorf("balance of %s in %s: %w", b.PartyID, in.ID, err)
				}
				balances[b.PartyID] = amount
			}
			if int64(page*pageLimit) >= res.Total || len(res.Items) == 0 {
				break
			}
		}
		if len(balances) > 0 {
			state.Balances[in] = balances
		}
	}
	return state, nil
}
