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
	supplyTTL = time.Minute
	// supplyRetryDelay is how long a failed registry read is not repeated.
	supplyRetryDelay = 10 * time.Second
	// supplyFetchTimeout bounds one registry read.
	supplyFetchTimeout = 10 * time.Second
)

// registrySupply reads and caches the total supply that instrument admins
// publish through their registries.
type registrySupply struct {
	client *cantontoken.RegistryClient
	logger *zap.Logger
	now    func() time.Time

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
	return &registrySupply{
		client:  client,
		logger:  logger,
		now:     time.Now,
		entries: make(map[string]supplyEntry),
	}
}

// get returns the supply the registry publishes for the instrument. After a
// failed read it keeps serving the last value it read, and returns the error
// only while it has none.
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
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), supplyFetchTimeout)
	defer cancel()
	supply, err := s.fetch(fetchCtx, registryURL, admin, instrumentID)

	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[instrumentID]
	if err != nil {
		entry.err = err
		entry.refreshAt = s.now().Add(supplyRetryDelay)
		if entry.value != "" {
			s.logger.Warn("Failed to refresh total supply from registry; serving the last known value",
				zap.String("instrument_id", instrumentID), zap.String("total_supply", entry.value), zap.Error(err))
		}
	} else {
		entry = supplyEntry{value: supply, refreshAt: s.now().Add(supplyTTL)}
	}
	s.entries[instrumentID] = entry
}

func (s *registrySupply) fetch(ctx context.Context, registryURL, admin, instrumentID string) (string, error) {
	md, err := s.client.GetInstrumentMetadata(ctx, registryURL, admin, instrumentID)
	if err != nil {
		return "", err
	}
	if md.TotalSupply == "" {
		return "", errors.New("registry publishes no total supply")
	}
	supply, err := decimal.NewFromString(md.TotalSupply)
	if err != nil || supply.IsNegative() {
		return "", fmt.Errorf("registry published an invalid total supply %q", md.TotalSupply)
	}
	return md.TotalSupply, nil
}
