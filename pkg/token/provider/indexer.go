// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"context"
	"fmt"

	"go.uber.org/zap"

	apperrors "github.com/chainsafe/canton-middleware/pkg/app/errors"
	cantontoken "github.com/chainsafe/canton-middleware/pkg/cantonsdk/token"
	indexerclient "github.com/chainsafe/canton-middleware/pkg/indexer/client"
)

// Indexer implements token.Provider using the indexer's HTTP client.
//
// Unlike the Canton provider — which issues live gRPC ACS scans for every
// balanceOf/totalSupply call — the Indexer provider reads from pre-materialized
// PostgreSQL tables kept current by the indexer's streaming processor.
//
// It is a thin adapter: symbol → admin lookup is handled here; all HTTP
// concerns live in the indexer client.
type Indexer struct {
	client indexerclient.Client
	// instruments maps tokenSymbol (InstrumentID) → InstrumentAdmin party.
	// Required because the indexer keys by (admin, id) but the Provider
	// interface only receives the token symbol.
	instruments map[string]string
	// registries maps the admins of instruments issued elsewhere to their
	// registry; it is empty unless WithRegistrySupply is used.
	registries     map[string]cantontoken.ExternalTokenConfig
	registrySupply *registrySupply
	// issuerParty is the admin of the instruments this deployment issues, the
	// only ones whose supply the indexer knows. Empty means it is not checked.
	issuerParty string
}

// IndexerOption configures an Indexer.
type IndexerOption func(*Indexer)

// WithRegistrySupply reports the total supply of an instrument whose admin is in
// registries as the figure that admin publishes through its registry. The
// participant sees only its own parties' holdings of such an instrument, so the
// indexer cannot know its supply.
func WithRegistrySupply(
	client *cantontoken.RegistryClient, registries map[string]cantontoken.ExternalTokenConfig, logger *zap.Logger,
) IndexerOption {
	return func(p *Indexer) {
		p.registries = registries
		p.registrySupply = newRegistrySupply(client, logger)
	}
}

// WithIssuerParty makes the total supply of an instrument an error when its admin
// is neither issuerParty nor one with a registry, instead of the indexer's
// partial view of it.
func WithIssuerParty(issuerParty string) IndexerOption {
	return func(p *Indexer) { p.issuerParty = issuerParty }
}

// NewIndexer creates an Indexer-backed token provider.
//
// instruments maps each supported token symbol to its Canton instrument admin
// party string, e.g. map[string]string{"DEMO": "admin::abc123@domain"}.
func NewIndexer(client indexerclient.Client, instruments map[string]string, opts ...IndexerOption) *Indexer {
	p := &Indexer{client: client, instruments: instruments}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// GetTotalSupply returns total supply for tokenSymbol: the figure its admin's
// registry publishes when one is configured, the indexer's otherwise.
// A not-found response from the indexer means the token has never been minted.
func (p *Indexer) GetTotalSupply(ctx context.Context, tokenSymbol string) (string, error) {
	admin, err := p.instrumentAdmin(tokenSymbol)
	if err != nil {
		return "0", err
	}
	if registry, ok := p.registries[admin]; ok {
		return p.registrySupply.get(ctx, registry.RegistryURL, admin, tokenSymbol)
	}
	if p.issuerParty != "" && admin != p.issuerParty {
		return "0", fmt.Errorf("%s is issued elsewhere and its admin has no registry configured", tokenSymbol)
	}
	supply, err := p.client.TotalSupply(ctx, admin, tokenSymbol)
	if apperrors.Is(err, apperrors.CategoryResourceNotFound) {
		return "0", nil
	}
	return supply, err
}

// GetBalance returns the token balance for the given Canton party ID.
// The partyID is resolved upstream in the service layer (from the user record),
// so no additional lookup is needed here.
// A not-found response from the indexer means the party holds zero of this token.
func (p *Indexer) GetBalance(ctx context.Context, tokenSymbol, partyID string) (string, error) {
	admin, err := p.instrumentAdmin(tokenSymbol)
	if err != nil {
		return "0", err
	}
	b, err := p.client.GetBalance(ctx, partyID, admin, tokenSymbol)
	if err != nil {
		if apperrors.Is(err, apperrors.CategoryResourceNotFound) {
			return "0", nil
		}
		return "0", err
	}
	return b.Amount, nil
}

// instrumentAdmin returns the InstrumentAdmin party for the given token symbol,
// or an error if the symbol is not in the configured instruments map.
func (p *Indexer) instrumentAdmin(tokenSymbol string) (string, error) {
	admin, ok := p.instruments[tokenSymbol]
	if !ok {
		return "", fmt.Errorf("unknown token symbol: %s", tokenSymbol)
	}
	return admin, nil
}
