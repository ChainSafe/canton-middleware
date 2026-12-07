// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	apperrors "github.com/chainsafe/canton-middleware/pkg/app/errors"
	cantontoken "github.com/chainsafe/canton-middleware/pkg/cantonsdk/token"
	indexermocks "github.com/chainsafe/canton-middleware/pkg/indexer/client/mocks"
)

const (
	usdcxAdmin = "usdcx-admin::1220abcd"
	demoAdmin  = "issuer::1220ef01"
)

// fakeRegistry serves the token-standard metadata route with a settable answer.
type fakeRegistry struct {
	*httptest.Server

	mu       sync.Mutex
	supply   string
	status   int
	requests int
	paths    []string
	hold     func()
}

func newFakeRegistry(t *testing.T, supply string) *fakeRegistry {
	t.Helper()
	r := &fakeRegistry{supply: supply, status: http.StatusOK}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.requests++
		r.paths = append(r.paths, req.URL.Path)
		supply, status, hold := r.supply, r.status, r.hold
		r.mu.Unlock()

		if hold != nil {
			hold()
		}
		if status != http.StatusOK {
			http.Error(w, "registry unavailable", status)
			return
		}
		body := `{"id":"USDCx","decimals":10}`
		if supply != "" {
			body = fmt.Sprintf(`{"id":"USDCx","totalSupply":%q,"decimals":10}`, supply)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *fakeRegistry) set(supply string, status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.supply, r.status = supply, status
}

func (r *fakeRegistry) holdRequests(hold func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hold = hold
}

// block makes the registry hold every request until the test ends.
func (r *fakeRegistry) block(t *testing.T) {
	t.Helper()
	held := make(chan struct{})
	r.holdRequests(func() { <-held })
	t.Cleanup(func() { close(held) })
}

func (r *fakeRegistry) requestCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests
}

func (r *fakeRegistry) requestPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...)
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// newRegistryIndexer returns an Indexer that reads USDCx supply from registry
// and everything else from the returned indexer client mock.
func newRegistryIndexer(t *testing.T, registry *fakeRegistry, logger *zap.Logger) (*Indexer, *indexermocks.Client, *fakeClock) {
	t.Helper()
	client := indexermocks.NewClient(t)
	p := NewIndexer(
		client,
		map[string]string{"USDCx": usdcxAdmin, "DEMO": demoAdmin},
		WithRegistrySupply(
			cantontoken.NewRegistryClient(registry.Client()),
			map[string]cantontoken.ExternalTokenConfig{usdcxAdmin: {RegistryURL: registry.URL}},
			logger,
		),
		WithIssuerParty(demoAdmin),
	)
	clock := &fakeClock{now: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)}
	p.registrySupply.now = clock.Now
	return p, client, clock
}

func TestIndexer_GetTotalSupply_RegistryInstrument(t *testing.T) {
	registry := newFakeRegistry(t, "8136448.420462")
	p, _, _ := newRegistryIndexer(t, registry, zap.NewNop())

	supply, err := p.GetTotalSupply(context.Background(), "USDCx")
	require.NoError(t, err)
	assert.Equal(t, "8136448.420462", supply)
	assert.Equal(t,
		[]string{"/api/token-standard/v0/registrars/" + usdcxAdmin + "/registry/metadata/v1/instruments/USDCx"},
		registry.requestPaths())
}

func TestIndexer_GetTotalSupply_IndexerInstrument(t *testing.T) {
	registry := newFakeRegistry(t, "8136448.420462")
	p, client, _ := newRegistryIndexer(t, registry, zap.NewNop())
	client.EXPECT().TotalSupply(mock.Anything, demoAdmin, "DEMO").Return("1000", nil).Once()

	supply, err := p.GetTotalSupply(context.Background(), "DEMO")
	require.NoError(t, err)
	assert.Equal(t, "1000", supply)
	assert.Zero(t, registry.requestCount())
}

func TestIndexer_GetTotalSupply_IndexerInstrumentNeverMinted(t *testing.T) {
	registry := newFakeRegistry(t, "8136448.420462")
	p, client, _ := newRegistryIndexer(t, registry, zap.NewNop())
	notFound := fmt.Errorf("total supply: %w", apperrors.ResourceNotFoundError(nil, "token not found"))
	client.EXPECT().TotalSupply(mock.Anything, demoAdmin, "DEMO").Return("0", notFound).Once()

	supply, err := p.GetTotalSupply(context.Background(), "DEMO")
	require.NoError(t, err)
	assert.Equal(t, "0", supply)
}

func TestIndexer_GetTotalSupply_IndexerFails(t *testing.T) {
	registry := newFakeRegistry(t, "8136448.420462")
	p, client, _ := newRegistryIndexer(t, registry, zap.NewNop())
	client.EXPECT().TotalSupply(mock.Anything, demoAdmin, "DEMO").Return("0", errors.New("indexer HTTP 500")).Once()

	_, err := p.GetTotalSupply(context.Background(), "DEMO")
	require.ErrorContains(t, err, "indexer HTTP 500")
}

func TestIndexer_GetTotalSupply_ForeignAdminWithoutRegistry(t *testing.T) {
	// The indexer is not asked: its figure would be this participant's partial view.
	client := indexermocks.NewClient(t)
	p := NewIndexer(client, map[string]string{"USDCx": usdcxAdmin, "DEMO": demoAdmin}, WithIssuerParty(demoAdmin))

	_, err := p.GetTotalSupply(context.Background(), "USDCx")
	require.ErrorContains(t, err, "no registry configured")
}

func TestIndexer_GetTotalSupply_RegistryAnswersForAnotherInstrument(t *testing.T) {
	registry := newFakeRegistry(t, "100")
	p, _, _ := newRegistryIndexer(t, registry, zap.NewNop())
	p.instruments["OTHER"] = usdcxAdmin

	// The fake registry always answers with id "USDCx".
	_, err := p.GetTotalSupply(context.Background(), "OTHER")
	require.ErrorContains(t, err, `registry answered for instrument "USDCx"`)
}

func TestIndexer_GetTotalSupply_WithoutRegistries(t *testing.T) {
	client := indexermocks.NewClient(t)
	client.EXPECT().TotalSupply(mock.Anything, usdcxAdmin, "USDCx").Return("0", nil).Once()
	p := NewIndexer(client, map[string]string{"USDCx": usdcxAdmin})

	supply, err := p.GetTotalSupply(context.Background(), "USDCx")
	require.NoError(t, err)
	assert.Equal(t, "0", supply)
}

func TestIndexer_GetTotalSupply_UnknownSymbol(t *testing.T) {
	registry := newFakeRegistry(t, "1")
	p, _, _ := newRegistryIndexer(t, registry, zap.NewNop())

	_, err := p.GetTotalSupply(context.Background(), "NOPE")
	require.ErrorContains(t, err, "unknown token symbol")
	assert.Zero(t, registry.requestCount())
}

func TestIndexer_GetTotalSupply_CachesRegistrySupply(t *testing.T) {
	ctx := context.Background()
	registry := newFakeRegistry(t, "100")
	p, _, clock := newRegistryIndexer(t, registry, zap.NewNop())

	for range 3 {
		supply, err := p.GetTotalSupply(ctx, "USDCx")
		require.NoError(t, err)
		assert.Equal(t, "100", supply)
	}
	assert.Equal(t, 1, registry.requestCount())

	registry.set("250.5", http.StatusOK)
	clock.Advance(supplyTTL - time.Second)
	supply, err := p.GetTotalSupply(ctx, "USDCx")
	require.NoError(t, err)
	assert.Equal(t, "100", supply, "still cached inside the TTL")

	clock.Advance(time.Second)
	supply, err = p.GetTotalSupply(ctx, "USDCx")
	require.NoError(t, err)
	assert.Equal(t, "250.5", supply)
	assert.Equal(t, 2, registry.requestCount())
}

func TestIndexer_GetTotalSupply_RegistryFailsBeforeFirstRead(t *testing.T) {
	ctx := context.Background()
	core, logs := observer.New(zapcore.WarnLevel)
	registry := newFakeRegistry(t, "100")
	registry.set("100", http.StatusServiceUnavailable)
	p, _, clock := newRegistryIndexer(t, registry, zap.New(core))

	supply, err := p.GetTotalSupply(ctx, "USDCx")
	require.ErrorContains(t, err, "metadata returned 503")
	assert.Equal(t, "0", supply)

	// The failure is remembered, so the registry is not asked again right away.
	registry.set("100", http.StatusOK)
	_, err = p.GetTotalSupply(ctx, "USDCx")
	require.ErrorContains(t, err, "metadata returned 503")
	assert.Equal(t, 1, registry.requestCount())
	assert.Equal(t, 1, logs.Len(), "logged once per failed read, not once per caller")

	clock.Advance(supplyRetryDelay)
	supply, err = p.GetTotalSupply(ctx, "USDCx")
	require.NoError(t, err)
	assert.Equal(t, "100", supply)
	assert.Equal(t, 2, registry.requestCount())
}

func TestIndexer_GetTotalSupply_ServesLastValueWhenRegistryFails(t *testing.T) {
	ctx := context.Background()
	core, logs := observer.New(zapcore.WarnLevel)
	registry := newFakeRegistry(t, "100")
	p, _, clock := newRegistryIndexer(t, registry, zap.New(core))

	supply, err := p.GetTotalSupply(ctx, "USDCx")
	require.NoError(t, err)
	require.Equal(t, "100", supply)

	registry.set("", http.StatusServiceUnavailable)
	clock.Advance(supplyTTL)
	for range 2 {
		supply, err = p.GetTotalSupply(ctx, "USDCx")
		require.NoError(t, err)
		assert.Equal(t, "100", supply)
	}
	assert.Equal(t, 2, registry.requestCount(), "one failed refresh, then none until the retry delay passes")
	require.Equal(t, 1, logs.Len())
	assert.Equal(t, "100", logs.All()[0].ContextMap()["last_known_total_supply"])

	registry.set("175", http.StatusOK)
	clock.Advance(supplyRetryDelay)
	supply, err = p.GetTotalSupply(ctx, "USDCx")
	require.NoError(t, err)
	assert.Equal(t, "175", supply)
}

func TestIndexer_GetTotalSupply_HangingRegistry(t *testing.T) {
	ctx := context.Background()

	t.Run("no value read yet is an error after the fetch timeout", func(t *testing.T) {
		registry := newFakeRegistry(t, "100")
		registry.block(t)
		p, _, _ := newRegistryIndexer(t, registry, zap.NewNop())
		p.registrySupply.fetchTimeout = 20 * time.Millisecond

		supply, err := p.GetTotalSupply(ctx, "USDCx")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, "0", supply)
	})

	t.Run("an expired value is served after the fetch timeout", func(t *testing.T) {
		registry := newFakeRegistry(t, "100")
		p, _, clock := newRegistryIndexer(t, registry, zap.NewNop())

		_, err := p.GetTotalSupply(ctx, "USDCx")
		require.NoError(t, err)

		registry.block(t)
		p.registrySupply.fetchTimeout = 20 * time.Millisecond
		clock.Advance(supplyTTL)
		supply, err := p.GetTotalSupply(ctx, "USDCx")
		require.NoError(t, err)
		assert.Equal(t, "100", supply)
	})
}

func TestIndexer_GetTotalSupply_AcceptsScientificNotation(t *testing.T) {
	registry := newFakeRegistry(t, "8.136E+6")
	p, _, _ := newRegistryIndexer(t, registry, zap.NewNop())

	supply, err := p.GetTotalSupply(context.Background(), "USDCx")
	require.NoError(t, err)
	assert.Equal(t, "8136000", supply)
}

func TestIndexer_GetTotalSupply_RejectsInvalidRegistrySupply(t *testing.T) {
	tests := []struct {
		name    string
		supply  string
		wantErr string
	}{
		{name: "not published", supply: "", wantErr: "registry publishes no total supply"},
		{name: "not a number", supply: "lots", wantErr: `invalid total supply "lots"`},
		{name: "negative", supply: "-1", wantErr: `invalid total supply "-1"`},
		{name: "exponent", supply: "1e999999999", wantErr: `invalid total supply "1e999999999"`},
		{name: "negative exponent", supply: "1e-999999999", wantErr: `invalid total supply "1e-999999999"`},
		{name: "more digits than a uint256", supply: strings.Repeat("9", maxSupplyDigits+1), wantErr: "invalid total supply"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := newFakeRegistry(t, tt.supply)
			p, _, _ := newRegistryIndexer(t, registry, zap.NewNop())

			supply, err := p.GetTotalSupply(context.Background(), "USDCx")
			require.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, "0", supply)
		})
	}
}

func TestIndexer_GetTotalSupply_ConcurrentCallersShareOneRead(t *testing.T) {
	const callers = 20
	registry := newFakeRegistry(t, "100")
	p, _, _ := newRegistryIndexer(t, registry, zap.NewNop())

	var started, done sync.WaitGroup
	started.Add(callers)
	done.Add(callers)
	registry.holdRequests(started.Wait)

	for range callers {
		go func() {
			defer done.Done()
			started.Done()
			supply, err := p.GetTotalSupply(context.Background(), "USDCx")
			assert.NoError(t, err)
			assert.Equal(t, "100", supply)
		}()
	}
	done.Wait()
	assert.Equal(t, 1, registry.requestCount())
}

func TestRegistrySupply_RefreshSkipsFreshEntry(t *testing.T) {
	ctx := context.Background()
	registry := newFakeRegistry(t, "100")
	p, _, _ := newRegistryIndexer(t, registry, zap.NewNop())

	_, err := p.GetTotalSupply(ctx, "USDCx")
	require.NoError(t, err)

	// A caller that found the entry stale and then waited for another caller's read.
	p.registrySupply.refresh(ctx, registry.URL, usdcxAdmin, "USDCx")
	assert.Equal(t, 1, registry.requestCount())
}

func TestIndexer_GetTotalSupply_CallerCancellationDoesNotFailTheRead(t *testing.T) {
	registry := newFakeRegistry(t, "100")
	p, _, _ := newRegistryIndexer(t, registry, zap.NewNop())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	supply, err := p.GetTotalSupply(ctx, "USDCx")
	require.NoError(t, err)
	assert.Equal(t, "100", supply)
}
