// SPDX-License-Identifier: Apache-2.0

package token

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testRegistrar  = "usdcx-admin::1220abcd"
	testInstrument = "USDCx"
)

func TestGetInstrumentMetadata(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_, _ = w.Write([]byte(`{"id":"USDCx","name":"USDCx","symbol":"USDCx","totalSupply":"8136448.420462",` +
			`"totalSupplyAsOf":"2026-12-01T22:25:01.14Z","decimals":10,"supportedApis":{}}`))
	}))
	defer srv.Close()

	md, err := NewRegistryClient(srv.Client()).GetInstrumentMetadata(context.Background(), srv.URL+"/", testRegistrar, testInstrument)
	require.NoError(t, err)

	assert.Equal(t, http.MethodGet, gotMethod)
	assert.Equal(t, "/api/token-standard/v0/registrars/usdcx-admin::1220abcd/registry/metadata/v1/instruments/USDCx", gotPath)
	assert.Equal(t, &InstrumentMetadata{
		ID:              "USDCx",
		TotalSupply:     "8136448.420462",
		TotalSupplyAsOf: "2026-12-01T22:25:01.14Z",
	}, md)
}

func TestGetInstrumentMetadata_EscapesPathSegments(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	_, err := NewRegistryClient(srv.Client()).GetInstrumentMetadata(context.Background(), srv.URL, testRegistrar, "a/b")
	require.NoError(t, err)
	assert.Equal(t, "/api/token-standard/v0/registrars/usdcx-admin::1220abcd/registry/metadata/v1/instruments/a%2Fb", gotPath)
}

func TestGetInstrumentMetadata_Errors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr string
	}{
		{
			name: "non-200 status",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "instrument not found", http.StatusNotFound)
			},
			wantErr: "metadata returned 404: instrument not found",
		},
		{
			name: "malformed body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`<html>`))
			},
			wantErr: "parse metadata response",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(tt.handler)
			defer srv.Close()

			md, err := NewRegistryClient(srv.Client()).GetInstrumentMetadata(context.Background(), srv.URL, testRegistrar, testInstrument)
			require.ErrorContains(t, err, tt.wantErr)
			assert.Nil(t, md)
		})
	}

	t.Run("registry unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()

		_, err := NewRegistryClient(nil).GetInstrumentMetadata(context.Background(), srv.URL, testRegistrar, testInstrument)
		require.ErrorContains(t, err, "metadata request failed")
	})
}
