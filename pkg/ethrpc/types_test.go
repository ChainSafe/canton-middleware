// SPDX-License-Identifier: Apache-2.0

package ethrpc_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/chainsafe/canton-middleware/pkg/ethrpc"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlockTag_UnmarshalJSON(t *testing.T) {
	zero, fortyTwo := uint64(0), uint64(42)
	cases := []struct {
		in      string
		want    *uint64
		wantErr bool
	}{
		{in: `"latest"`},
		{in: `"pending"`},
		{in: `"safe"`},
		{in: `"finalized"`},
		{in: `"earliest"`, want: &zero},
		{in: `"0x0"`, want: &zero},
		{in: `"0x2a"`, want: &fortyTwo},
		{in: `""`, wantErr: true},
		{in: `"42"`, wantErr: true},
		{in: `"head"`, wantErr: true},
		{in: `42`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			var tag ethrpc.BlockTag
			err := json.Unmarshal([]byte(tc.in), &tag)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, tag.Number)
		})
	}
}

func TestFilterQuery_UnmarshalJSON(t *testing.T) {
	const (
		addrA    = "0xc1a0000000000000000000000000000000000001"
		addrB    = "0xde30000000000000000000000000000000000001"
		transfer = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"
		dead     = "0x000000000000000000000000000000000000000000000000000000000000dead"
		block    = "0x00000000000000000000000000000000000000000000000000000000000000b1"
	)
	a, b := common.HexToAddress(addrA), common.HexToAddress(addrB)
	tr, dd := common.HexToHash(transfer), common.HexToHash(dead)
	blockHash := common.HexToHash(block)

	cases := []struct {
		name    string
		in      string
		want    ethrpc.FilterQuery
		wantErr string
	}{
		{name: "empty object", in: `{}`, want: ethrpc.FilterQuery{Topics: [][]common.Hash{}}},
		{
			name: "single address",
			in:   `{"address":"` + addrA + `"}`,
			want: ethrpc.FilterQuery{Addresses: []common.Address{a}, Topics: [][]common.Hash{}},
		},
		{
			name: "address array",
			in:   `{"address":["` + addrA + `","` + addrB + `"]}`,
			want: ethrpc.FilterQuery{Addresses: []common.Address{a, b}, Topics: [][]common.Hash{}},
		},
		{
			name: "empty address array matches any",
			in:   `{"address":[]}`,
			want: ethrpc.FilterQuery{Addresses: []common.Address{}, Topics: [][]common.Hash{}},
		},
		{
			name: "topic positions: hash, null, array",
			in:   `{"topics":["` + transfer + `",null,["` + dead + `","` + transfer + `"]]}`,
			want: ethrpc.FilterQuery{Topics: [][]common.Hash{{tr}, nil, {dd, tr}}},
		},
		{
			name: "null inside a position makes it a wildcard",
			in:   `{"topics":[["` + transfer + `",null]]}`,
			want: ethrpc.FilterQuery{Topics: [][]common.Hash{nil}},
		},
		{
			name: "blockHash",
			in:   `{"blockHash":"` + block + `"}`,
			want: ethrpc.FilterQuery{BlockHash: &blockHash, Topics: [][]common.Hash{}},
		},
		{name: "blockHash with fromBlock", in: `{"blockHash":"` + block + `","fromBlock":"0x1"}`, wantErr: "blockHash"},
		{name: "five topic positions", in: `{"topics":[null,null,null,null,null]}`, wantErr: "too many topic positions"},
		{name: "short address", in: `{"address":"0xc1a0"}`, wantErr: "invalid address"},
		{name: "address without 0x", in: `{"address":"c1a0000000000000000000000000000000000001"}`, wantErr: "invalid address"},
		{name: "non-string address in array", in: `{"address":[1]}`, wantErr: "invalid address"},
		{name: "short topic", in: `{"topics":["0xdead"]}`, wantErr: "topics[0]"},
		{name: "short topic in array", in: `{"topics":[null,["0xdead"]]}`, wantErr: "topics[1]"},
		{name: "topics not an array", in: `{"topics":"` + transfer + `"}`, wantErr: "cannot unmarshal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got ethrpc.FilterQuery
			err := json.Unmarshal([]byte(tc.in), &got)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("too many addresses", func(t *testing.T) {
		addrs := make([]string, 1001)
		for i := range addrs {
			addrs[i] = fmt.Sprintf("%q", addrA)
		}
		var got ethrpc.FilterQuery
		err := json.Unmarshal([]byte(`{"address":[`+strings.Join(addrs, ",")+`]}`), &got)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "too many addresses")
	})
}
