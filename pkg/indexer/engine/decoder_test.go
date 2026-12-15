// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"maps"
	"testing"
	"time"

	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/streaming"
	"github.com/chainsafe/canton-middleware/pkg/indexer"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// ---------------------------------------------------------------------------
// Shared test constants (accessible from processor_test.go, same package)
// ---------------------------------------------------------------------------

const (
	testContractID      = "contract-id-1"
	testInstrumentID    = "DEMO"
	testInstrumentAdmin = "issuer-party::abc123"
	testIssuer          = "issuer-party::abc123"
	testAmount          = "100.000000000000000000"
	testRecipient       = "recipient-party::def456"
	testSender          = "sender-party::ghi789"
)

// ---------------------------------------------------------------------------
// Test event / transaction builders
// ---------------------------------------------------------------------------

func makeTransferEvent(contractID string, fromParty, toParty streaming.FieldValue, extra map[string]streaming.FieldValue) *streaming.LedgerEvent {
	fields := map[string]streaming.FieldValue{
		"instrumentId": streaming.MakeRecordField(map[string]streaming.FieldValue{
			"id":    streaming.MakeTextField(testInstrumentID),
			"admin": streaming.MakePartyField(testInstrumentAdmin),
		}),
		"issuer":    streaming.MakePartyField(testIssuer),
		"fromParty": fromParty,
		"toParty":   toParty,
		"amount":    streaming.MakeNumericField(testAmount),
		"timestamp": streaming.MakeTimestampField(time.Unix(1_700_000_000, 0)),
		"meta":      streaming.MakeNoneField(),
	}
	maps.Copy(fields, extra)
	return streaming.NewLedgerEvent(contractID, "pkg-id", tokenTransferEventModule, tokenTransferEventEntity, true, fields)
}

func makeTx(offset int64, events ...*streaming.LedgerEvent) *streaming.LedgerTransaction {
	return &streaming.LedgerTransaction{
		UpdateID:      "update-" + string(rune('0'+offset)),
		Offset:        offset,
		EffectiveTime: time.Unix(1_700_000_000, 0),
		Events:        events,
	}
}

// decodeAll applies decode to every event in tx and collects successful results.
func decodeAll(decode func(*streaming.LedgerTransaction, *streaming.LedgerEvent) (*indexer.ParsedEvent, bool), tx *streaming.LedgerTransaction) []*indexer.ParsedEvent {
	var out []*indexer.ParsedEvent
	for _, ev := range tx.Events {
		if pe, ok := decode(tx, ev); ok {
			out = append(out, pe)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Decoder tests
// ---------------------------------------------------------------------------

func makeHoldingEvent(contractID string, lock streaming.FieldValue) *streaming.LedgerEvent {
	return streaming.NewLedgerEvent(contractID, "pkg-id", holdingModule, holdingEntity, true,
		map[string]streaming.FieldValue{
			"owner":      streaming.MakePartyField("alice::1220"),
			"registrar":  streaming.MakePartyField("admin::1220"),
			"instrument": streaming.MakeRecordField(map[string]streaming.FieldValue{"id": streaming.MakeTextField("USDCx")}),
			"amount":     streaming.MakeNumericField("10"),
			"lock":       lock,
		})
}

// makeOfferArchiveEvent builds a TransferOffer archive event as delivered by the
// LEDGER_EFFECTS stream: no create arguments, just the consuming choice name.
func makeOfferArchiveEvent(contractID, choice string) *streaming.LedgerEvent {
	ev := streaming.NewLedgerEvent(contractID, "pkg-id", transferOfferModule, transferOfferEntity, false, nil)
	ev.Choice = choice
	return ev
}

func TestOfferDecoder_ArchiveChoiceMapsTerminalStatus(t *testing.T) {
	dec := NewOfferDecoder("pkg-id", NewNopMetrics(), zap.NewNop())

	cases := []struct {
		choice string
		want   string
	}{
		{choiceInstructionAccept, indexer.TransferStatusCompleted},
		{choiceInstructionWithdraw, indexer.TransferStatusCanceled},
		{choiceInstructionReject, indexer.TransferStatusRejected},
		{"Archive", indexer.TransferStatusCompleted}, // unknown choice → historical fallback
		{"", indexer.TransferStatusCompleted},        // no choice info (ACS_DELTA) → fallback
	}
	for _, tc := range cases {
		tr, ok := dec(makeTx(1), makeOfferArchiveEvent("offer-1", tc.choice))
		require.True(t, ok, "choice %q", tc.choice)
		assert.True(t, tr.Archived, "choice %q", tc.choice)
		assert.Equal(t, tc.want, tr.Status, "choice %q", tc.choice)
	}
}

func TestOfferDecoder_CreateCarriesLedgerTxID(t *testing.T) {
	dec := NewOfferDecoder("pkg-id", NewNopMetrics(), zap.NewNop())

	ev := streaming.NewLedgerEvent("offer-1", "pkg-id", transferOfferModule, transferOfferEntity, true,
		map[string]streaming.FieldValue{
			"transfer": streaming.MakeRecordField(map[string]streaming.FieldValue{
				"sender":   streaming.MakePartyField(testSender),
				"receiver": streaming.MakePartyField(testRecipient),
				"amount":   streaming.MakeNumericField(testAmount),
				"instrumentId": streaming.MakeRecordField(map[string]streaming.FieldValue{
					"admin": streaming.MakePartyField(testInstrumentAdmin),
					"id":    streaming.MakeTextField(testInstrumentID),
				}),
			}),
		})

	tr, ok := dec(makeTx(1), ev)
	require.True(t, ok)
	assert.Equal(t, indexer.TransferStatusPending, tr.Status)
	assert.Equal(t, "update-1", tr.TxID)
	assert.Equal(t, testSender, tr.FromPartyID)
	assert.Equal(t, testRecipient, tr.ToPartyID)
}

func TestHoldingDecoder_LockField(t *testing.T) {
	dec := NewHoldingDecoder("pkg-id", zap.NewNop())

	unlocked, ok := dec(makeTx(1), makeHoldingEvent("h-unlocked", streaming.MakeNoneField()))
	require.True(t, ok)
	assert.False(t, unlocked.Locked, "None lock => spendable")

	locked, ok := dec(makeTx(2), makeHoldingEvent("h-locked", streaming.MakeSomeRecordField(map[string]streaming.FieldValue{})))
	require.True(t, ok)
	assert.True(t, locked.Locked, "Some lock => escrowed")
}

func makeCIP56HoldingEvent(contractID, instrumentID string, lock streaming.FieldValue) *streaming.LedgerEvent {
	return streaming.NewLedgerEvent(contractID, "pkg-id", cip56HoldingModule, cip56HoldingEntity, true,
		map[string]streaming.FieldValue{
			"issuer": streaming.MakePartyField(testIssuer),
			"owner":  streaming.MakePartyField(testRecipient),
			"amount": streaming.MakeNumericField(testAmount),
			"instrumentId": streaming.MakeRecordField(map[string]streaming.FieldValue{
				"admin": streaming.MakePartyField(testInstrumentAdmin),
				"id":    streaming.MakeTextField(instrumentID),
			}),
			"lock": lock,
		})
}

func TestCIP56HoldingDecoder_Created(t *testing.T) {
	dec := NewCIP56HoldingDecoder(indexer.FilterModeAll, nil)

	h, ok := dec(makeTx(7), makeCIP56HoldingEvent("h-1", testInstrumentID, streaming.MakeNoneField()))
	require.True(t, ok)
	assert.Equal(t, &indexer.HoldingChange{
		Kind:            indexer.HoldingKindCIP56,
		ContractID:      "h-1",
		LedgerOffset:    7,
		Owner:           testRecipient,
		InstrumentAdmin: testInstrumentAdmin,
		InstrumentID:    testInstrumentID,
		Amount:          testAmount,
	}, h)

	locked, ok := dec(makeTx(8), makeCIP56HoldingEvent("h-2", testInstrumentID,
		streaming.MakeSomeRecordField(map[string]streaming.FieldValue{})))
	require.True(t, ok)
	assert.True(t, locked.Locked)
}

func TestCIP56HoldingDecoder_Archived(t *testing.T) {
	dec := NewCIP56HoldingDecoder(indexer.FilterModeWhitelist, nil)

	ev := streaming.NewLedgerEvent("h-1", "pkg-id", cip56HoldingModule, cip56HoldingEntity, false, nil)
	h, ok := dec(makeTx(9), ev)
	require.True(t, ok, "an archive carries no instrument, so the whitelist cannot drop it")
	assert.Equal(t, &indexer.HoldingChange{
		Kind:         indexer.HoldingKindCIP56,
		ContractID:   "h-1",
		IsArchived:   true,
		LedgerOffset: 9,
	}, h)
}

func TestCIP56HoldingDecoder_Whitelist(t *testing.T) {
	allowed := []indexer.InstrumentKey{{Admin: testInstrumentAdmin, ID: testInstrumentID}}
	dec := NewCIP56HoldingDecoder(indexer.FilterModeWhitelist, allowed)

	_, ok := dec(makeTx(1), makeCIP56HoldingEvent("h-1", testInstrumentID, streaming.MakeNoneField()))
	assert.True(t, ok)

	_, ok = dec(makeTx(1), makeCIP56HoldingEvent("h-2", "OTHER", streaming.MakeNoneField()))
	assert.False(t, ok)
}

func TestCIP56HoldingDecoder_SkipsOtherTemplates(t *testing.T) {
	dec := NewCIP56HoldingDecoder(indexer.FilterModeAll, nil)

	_, ok := dec(makeTx(1), makeHoldingEvent("h-registry", streaming.MakeNoneField()))
	assert.False(t, ok)
}

func TestHoldingDecoder_SkipsCIP56Holding(t *testing.T) {
	dec := NewHoldingDecoder("pkg-id", zap.NewNop())

	_, ok := dec(makeTx(1), makeCIP56HoldingEvent("h-1", testInstrumentID, streaming.MakeNoneField()))
	assert.False(t, ok)
}

func TestMultiDecoder_RoutesHoldingKinds(t *testing.T) {
	decode := NewMultiDecoder(
		NewTokenTransferDecoder(indexer.FilterModeAll, nil, zap.NewNop()),
		NewOfferDecoder("pkg-id", NewNopMetrics(), zap.NewNop()),
		NewHoldingDecoder("pkg-id", zap.NewNop()),
		NewCIP56HoldingDecoder(indexer.FilterModeAll, nil),
	)

	item, ok := decode(makeTx(1), makeCIP56HoldingEvent("h-cip56", testInstrumentID, streaming.MakeNoneField()))
	require.True(t, ok)
	assert.Equal(t, indexer.HoldingKindCIP56, item.(*indexer.HoldingChange).Kind)

	item, ok = decode(makeTx(1), makeHoldingEvent("h-registry", streaming.MakeNoneField()))
	require.True(t, ok)
	assert.Equal(t, indexer.HoldingKindRegistry, item.(*indexer.HoldingChange).Kind)
}

func TestDecoder_FilterModeAll_Mint(t *testing.T) {
	decode := NewTokenTransferDecoder(indexer.FilterModeAll, nil, zap.NewNop())

	ev := makeTransferEvent(testContractID, streaming.MakeNoneField(), streaming.MakeSomePartyField(testRecipient), nil)
	got := decodeAll(decode, makeTx(1, ev))

	require.Len(t, got, 1)
	pe := got[0]
	assert.Equal(t, indexer.EventMint, pe.EventType)
	assert.Nil(t, pe.FromPartyID)
	assert.Equal(t, testRecipient, *pe.ToPartyID)
	assert.Equal(t, testInstrumentID, pe.InstrumentID)
	assert.Equal(t, testInstrumentAdmin, pe.InstrumentAdmin)
	assert.Equal(t, testIssuer, pe.Issuer)
	assert.Equal(t, testAmount, pe.Amount)
	assert.Equal(t, testContractID, pe.ContractID)
	assert.Equal(t, int64(1), pe.LedgerOffset)
	assert.Equal(t, "update-1", pe.TxID)
	assert.Equal(t, time.Unix(1_700_000_000, 0), pe.EffectiveTime)
}

func TestDecoder_FilterModeAll_Burn(t *testing.T) {
	decode := NewTokenTransferDecoder(indexer.FilterModeAll, nil, zap.NewNop())

	ev := makeTransferEvent(testContractID, streaming.MakeSomePartyField(testSender), streaming.MakeNoneField(), nil)
	got := decodeAll(decode, makeTx(2, ev))

	require.Len(t, got, 1)
	pe := got[0]
	assert.Equal(t, indexer.EventBurn, pe.EventType)
	assert.Equal(t, testSender, *pe.FromPartyID)
	assert.Nil(t, pe.ToPartyID)
}

func TestDecoder_FilterModeAll_Transfer(t *testing.T) {
	decode := NewTokenTransferDecoder(indexer.FilterModeAll, nil, zap.NewNop())

	ev := makeTransferEvent(testContractID, streaming.MakeSomePartyField(testSender), streaming.MakeSomePartyField(testRecipient), nil)
	got := decodeAll(decode, makeTx(3, ev))

	require.Len(t, got, 1)
	pe := got[0]
	assert.Equal(t, indexer.EventTransfer, pe.EventType)
	assert.Equal(t, testSender, *pe.FromPartyID)
	assert.Equal(t, testRecipient, *pe.ToPartyID)
}

func TestDecoder_BothPartiesAbsent_Dropped(t *testing.T) {
	decode := NewTokenTransferDecoder(indexer.FilterModeAll, nil, zap.NewNop())

	ev := makeTransferEvent(testContractID, streaming.MakeNoneField(), streaming.MakeNoneField(), nil)
	got := decodeAll(decode, makeTx(4, ev))

	assert.Empty(t, got)
}

func TestDecoder_SkipsArchivedEvent(t *testing.T) {
	decode := NewTokenTransferDecoder(indexer.FilterModeAll, nil, zap.NewNop())

	ev := streaming.NewLedgerEvent(testContractID, "pkg-id", tokenTransferEventModule, tokenTransferEventEntity, false, nil)
	got := decodeAll(decode, makeTx(5, ev))

	assert.Empty(t, got)
}

func TestDecoder_SkipsWrongTemplate(t *testing.T) {
	decode := NewTokenTransferDecoder(indexer.FilterModeAll, nil, zap.NewNop())

	ev := streaming.NewLedgerEvent(testContractID, "pkg-id", "OtherModule", "OtherEntity", true, map[string]streaming.FieldValue{})
	got := decodeAll(decode, makeTx(6, ev))

	assert.Empty(t, got)
}

func TestDecoder_FilterModeWhitelist_Allowed(t *testing.T) {
	allowed := []indexer.InstrumentKey{{Admin: testInstrumentAdmin, ID: testInstrumentID}}
	decode := NewTokenTransferDecoder(indexer.FilterModeWhitelist, allowed, zap.NewNop())

	ev := makeTransferEvent(testContractID, streaming.MakeNoneField(), streaming.MakeSomePartyField(testRecipient), nil)
	got := decodeAll(decode, makeTx(7, ev))

	require.Len(t, got, 1)
	assert.Equal(t, testInstrumentID, got[0].InstrumentID)
}

func TestDecoder_FilterModeWhitelist_Blocked_WrongAdmin(t *testing.T) {
	allowed := []indexer.InstrumentKey{{Admin: "other-issuer::xyz", ID: testInstrumentID}}
	decode := NewTokenTransferDecoder(indexer.FilterModeWhitelist, allowed, zap.NewNop())

	ev := makeTransferEvent(testContractID, streaming.MakeNoneField(), streaming.MakeSomePartyField(testRecipient), nil)
	got := decodeAll(decode, makeTx(8, ev))

	assert.Empty(t, got)
}

func TestDecoder_FilterModeWhitelist_Blocked_WrongID(t *testing.T) {
	allowed := []indexer.InstrumentKey{{Admin: testInstrumentAdmin, ID: "OTHER"}}
	decode := NewTokenTransferDecoder(indexer.FilterModeWhitelist, allowed, zap.NewNop())

	ev := makeTransferEvent(testContractID, streaming.MakeNoneField(), streaming.MakeSomePartyField(testRecipient), nil)
	got := decodeAll(decode, makeTx(9, ev))

	assert.Empty(t, got)
}

func TestDecoder_FilterModeWhitelist_MultipleKeys_MatchingPasses(t *testing.T) {
	allowed := []indexer.InstrumentKey{
		{Admin: "other-issuer::xyz", ID: "OTHER"},
		{Admin: testInstrumentAdmin, ID: testInstrumentID},
	}
	decode := NewTokenTransferDecoder(indexer.FilterModeWhitelist, allowed, zap.NewNop())

	ev := makeTransferEvent(testContractID, streaming.MakeNoneField(), streaming.MakeSomePartyField(testRecipient), nil)
	got := decodeAll(decode, makeTx(10, ev))

	require.Len(t, got, 1)
}

func TestDecoder_BridgeMetaExtracted(t *testing.T) {
	decode := NewTokenTransferDecoder(indexer.FilterModeAll, nil, zap.NewNop())

	meta := streaming.MakeSomeRecordField(map[string]streaming.FieldValue{
		"values": streaming.MakeTextMapField(map[string]string{
			metaKeyExternalTxID:    "0xdeadbeef",
			metaKeyExternalAddress: "0xabc",
			metaKeyFingerprint:     "fp-1",
		}),
	})
	ev := makeTransferEvent(testContractID,
		streaming.MakeSomePartyField(testSender), streaming.MakeSomePartyField(testRecipient),
		map[string]streaming.FieldValue{"meta": meta},
	)
	got := decodeAll(decode, makeTx(11, ev))

	require.Len(t, got, 1)
	pe := got[0]
	require.NotNil(t, pe.ExternalTxID)
	assert.Equal(t, "0xdeadbeef", *pe.ExternalTxID)
	require.NotNil(t, pe.ExternalAddress)
	assert.Equal(t, "0xabc", *pe.ExternalAddress)
	require.NotNil(t, pe.Fingerprint)
	assert.Equal(t, "fp-1", *pe.Fingerprint)
}

func TestDecoder_BridgeMeta_NoneField_NilPointers(t *testing.T) {
	decode := NewTokenTransferDecoder(indexer.FilterModeAll, nil, zap.NewNop())

	// meta = None → all bridge fields should be nil
	ev := makeTransferEvent(testContractID,
		streaming.MakeSomePartyField(testSender), streaming.MakeSomePartyField(testRecipient), nil,
	)
	got := decodeAll(decode, makeTx(12, ev))

	require.Len(t, got, 1)
	pe := got[0]
	assert.Nil(t, pe.ExternalTxID)
	assert.Nil(t, pe.ExternalAddress)
	assert.Nil(t, pe.Fingerprint)
}

func TestDecoder_MultipleEventsInTx_OnlyMatchingReturned(t *testing.T) {
	decode := NewTokenTransferDecoder(indexer.FilterModeAll, nil, zap.NewNop())

	ev1 := makeTransferEvent("c-1", streaming.MakeNoneField(), streaming.MakeSomePartyField(testRecipient), nil)
	ev2 := makeTransferEvent("c-2", streaming.MakeSomePartyField(testSender), streaming.MakeNoneField(), nil)
	ev3 := streaming.NewLedgerEvent("c-3", "pkg", "Other", "Template", true, map[string]streaming.FieldValue{})

	got := decodeAll(decode, makeTx(13, ev1, ev2, ev3))

	require.Len(t, got, 2)
	assert.Equal(t, "c-1", got[0].ContractID)
	assert.Equal(t, "c-2", got[1].ContractID)
}
