// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"

	cantontoken "github.com/chainsafe/canton-middleware/pkg/cantonsdk/token"
)

const (
	// supplyTTL is how long a supply read from a registry is served before it is read again.
	supplyTTL = time.Hour
	// supplyRetryDelay is how long a failed registry read is not repeated.
	supplyRetryDelay = time.Minute
	// supplyFetchTimeout bounds one registry read, and so how long a caller can wait for it.
	supplyFetchTimeout = 3 * time.Second
	// maxSupplyDigits is the number of digits a uint256 can hold.
	maxSupplyDigits = 78
)

// registrySupply reads and caches the total supply that instrument admins
// publish through their registries.
type registrySupply struct {
	client       *cantontoken.RegistryClient
	logger       *zap.Logger
	now          func() time.Time
	fetchTimeout time.Duration

	flights singleflight.Group
	mu      sync.Mutex
	entries map[string]supplyEntry // by instrument ID
}

type supplyEntry struct {
	value     string // last supply read; empty until a read succeeds
	err       error  // why the last read failed; nil after a success
	refreshAt time.Time
}

func newRegistrySupply(client *cantontoken.RegistryClient, logger *zap.Logger) *registrySupply {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &registrySupply{
		client:       client,
		logger:       logger,
		now:          time.Now,
		fetchTimeout: supplyFetchTimeout,
		entries:      make(map[string]supplyEntry),
	}
}

// get returns the supply the registry publishes for the instrument. An expired
// value is read again first, which takes at most the fetch timeout; if that read
// fails, the last value read keeps being served. It returns an error only while
// no value has ever been read.
func (s *registrySupply) get(ctx context.Context, registryURL, admin, instrumentID string) (string, error) {
	entry, fresh := s.entry(instrumentID)
	if !fresh {
		// Concurrent callers share one read.
		_, _, _ = s.flights.Do(instrumentID, func() (any, error) {
			s.refresh(ctx, registryURL, admin, instrumentID)
			return nil, nil
		})
		entry, _ = s.entry(instrumentID)
	}

	if entry.value == "" {
		return "0", entry.err
	}
	return entry.value, nil
}

// entry returns the cached entry and whether it is still fresh.
func (s *registrySupply) entry(instrumentID string) (supplyEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[instrumentID]
	return entry, ok && s.now().Before(entry.refreshAt)
}

// refresh reads the supply from the registry unless another caller just did.
func (s *registrySupply) refresh(ctx context.Context, registryURL, admin, instrumentID string) {
	if _, fresh := s.entry(instrumentID); fresh {
		return
	}

	// The read serves every waiting caller, so it must outlive the one that started it.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.fetchTimeout)
	defer cancel()
	supply, err := s.fetch(fetchCtx, registryURL, admin, instrumentID)

	s.mu.Lock()
	entry := s.entries[instrumentID]
	if err != nil {
		entry.err = err
		entry.refreshAt = s.now().Add(supplyRetryDelay)
	} else {
		entry = supplyEntry{value: supply, refreshAt: s.now().Add(supplyTTL)}
	}
	s.entries[instrumentID] = entry
	s.mu.Unlock()

	if err != nil {
		s.logger.Warn("Failed to read total supply from registry",
			zap.String("instrument_id", instrumentID), zap.String("last_known_total_supply", entry.value), zap.Error(err))
	}
}

func (s *registrySupply) fetch(ctx context.Context, registryURL, admin, instrumentID string) (string, error) {
	md, err := s.client.GetInstrumentMetadata(ctx, registryURL, admin, instrumentID)
	if err != nil {
		return "", err
	}
	if md.ID != instrumentID {
		return "", fmt.Errorf("registry answered for instrument %.100q", md.ID)
	}
	if md.TotalSupply == "" {
		return "", errors.New("registry publishes no total supply")
	}
	supply, err := decimal.NewFromString(md.TotalSupply)
	if err != nil || supply.IsNegative() || !fitsUint256(supply) {
		return "", fmt.Errorf("registry published an invalid total supply %.100q", md.TotalSupply)
	}
	return supply.String(), nil
}

// fitsUint256 rejects a value whose exponent or length would be expanded into a
// huge integer downstream.
func fitsUint256(d decimal.Decimal) bool {
	exp := int(d.Exponent())
	if exp < -maxSupplyDigits || exp > maxSupplyDigits {
		return false
	}
	return d.NumDigits()+max(exp, 0) <= maxSupplyDigits
}
