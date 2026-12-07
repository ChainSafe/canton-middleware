// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	"github.com/uptrace/bun"

	"github.com/chainsafe/canton-middleware/pkg/indexer"
	"github.com/chainsafe/canton-middleware/pkg/indexer/engine"
)

// PGStore is a PostgreSQL-backed store for the indexer, using Bun ORM.
// It satisfies both engine.Store (write path: processor) and service.Store (read path: HTTP).
type PGStore struct {
	db bun.IDB
}

// NewStore creates a new Bun-backed indexer store.
func NewStore(db *bun.DB) *PGStore {
	return &PGStore{db: db}
}

// LatestOffset returns the last persisted ledger offset, or 0 on a fresh start.
func (s *PGStore) LatestOffset(ctx context.Context) (int64, error) {
	dao := new(OffsetDao)
	err := s.db.NewSelect().Model(dao).Where("id = 1").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("latest offset: %w", err)
	}
	return dao.LedgerOffset, nil
}

// RunInTx executes fn inside a single database transaction.
// The Store passed to fn is scoped to that transaction.
func (s *PGStore) RunInTx(ctx context.Context, fn func(ctx context.Context, tx engine.Store) error) error {
	db, ok := s.db.(*bun.DB)
	if !ok {
		return errors.New("RunInTx called on a transaction-scoped store")
	}
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return fn(ctx, &PGStore{db: tx})
	})
}

// runReadTx executes fn inside a read-only REPEATABLE READ transaction so that
// the Count and Scan calls within a paginated query both observe the same database
// snapshot. Without this, a row inserted between the two calls would make the
// returned total stale (count reflects N+1 rows, page reflects N rows).
//
// If the store is already scoped to a transaction (s.db is a bun.Tx rather than
// a *bun.DB), fn is invoked directly — the existing snapshot already provides the
// required consistency guarantee.
func (s *PGStore) runReadTx(ctx context.Context, fn func(ctx context.Context, db bun.IDB) error) error {
	db, ok := s.db.(*bun.DB)
	if !ok {
		// Already inside a transaction; reuse the existing snapshot.
		return fn(ctx, s.db)
	}
	opts := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	return db.RunInTx(ctx, opts, func(ctx context.Context, tx bun.Tx) error {
		return fn(ctx, tx)
	})
}

// InsertEvent persists one ParsedEvent. Returns inserted=false when the event already
// exists (idempotent by ContractID).
func (s *PGStore) InsertEvent(ctx context.Context, event *indexer.ParsedEvent) (bool, error) {
	result, err := s.db.NewInsert().
		Model(toEventDao(event)).
		On("CONFLICT (contract_id) DO NOTHING").
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("insert event: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert event rows affected: %w", err)
	}
	return n > 0, nil
}

// SaveOffset upserts the single-row offset record.
func (s *PGStore) SaveOffset(ctx context.Context, offset int64) error {
	_, err := s.db.NewInsert().
		Model(&OffsetDao{ID: 1, LedgerOffset: offset}).
		On("CONFLICT (id) DO UPDATE").
		Set("ledger_offset = EXCLUDED.ledger_offset").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("save offset: %w", err)
	}
	return nil
}

// UpsertToken records a token on first observation. Subsequent calls for the same
// composite key (InstrumentAdmin, InstrumentID) are no-ops.
func (s *PGStore) UpsertToken(ctx context.Context, token *indexer.Token) error {
	_, err := s.db.NewInsert().
		Model(&TokenDao{
			InstrumentAdmin: token.InstrumentAdmin,
			InstrumentID:    token.InstrumentID,
			Issuer:          token.Issuer,
			TotalSupply:     "0",
			HolderCount:     0,
			FirstSeenOffset: token.FirstSeenOffset,
			FirstSeenAt:     token.FirstSeenAt,
		}).
		On("CONFLICT (instrument_admin, instrument_id) DO NOTHING").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("upsert token: %w", err)
	}
	return nil
}

// ApplySupplyDelta adds delta (signed decimal string) to a token's TotalSupply.
func (s *PGStore) ApplySupplyDelta(ctx context.Context, instrumentAdmin, instrumentID, delta string) error {
	_, err := s.db.NewUpdate().
		Model((*TokenDao)(nil)).
		Set("total_supply = (total_supply::numeric + ?::numeric)::text", delta).
		Where("instrument_admin = ?", instrumentAdmin).
		Where("instrument_id = ?", instrumentID).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("apply supply delta: %w", err)
	}
	return nil
}

// ApplyBalanceDelta adjusts a party's balance by delta (signed decimal string).
// Manages HolderCount on the parent token:
//   - increments when balance transitions from zero to positive
//   - decrements when balance transitions from positive to zero
//
// Must be called within a RunInTx transaction so the three steps are atomic.
func (s *PGStore) ApplyBalanceDelta(ctx context.Context, partyID, instrumentAdmin, instrumentID, delta string) error {
	// Step 1: read current balance (zero if the row doesn't exist yet).
	dao := new(BalanceDao)
	err := s.db.NewSelect().Model(dao).
		Where("party_id = ?", partyID).
		Where("instrument_admin = ?", instrumentAdmin).
		Where("instrument_id = ?", instrumentID).
		Limit(1).Scan(ctx)
	isNew := errors.Is(err, sql.ErrNoRows)
	if err != nil && !isNew {
		return fmt.Errorf("read balance: %w", err)
	}

	oldAmount := decimal.Zero
	if !isNew {
		oldAmount, err = decimal.NewFromString(dao.Amount)
		if err != nil {
			return fmt.Errorf("parse old amount %q: %w", dao.Amount, err)
		}
	}

	// Step 2: compute new balance and upsert.
	d, err := decimal.NewFromString(delta)
	if err != nil {
		return fmt.Errorf("parse delta %q: %w", delta, err)
	}
	newAmount := oldAmount.Add(d)
	if newAmount.IsNegative() {
		return fmt.Errorf(
			"%w for party %s on %s/%s: current=%s delta=%s",
			engine.ErrNegativeBalance, partyID, instrumentAdmin, instrumentID, oldAmount.String(), delta,
		)
	}

	_, err = s.db.NewInsert().
		Model(&BalanceDao{
			PartyID:         partyID,
			InstrumentAdmin: instrumentAdmin,
			InstrumentID:    instrumentID,
			Amount:          newAmount.String(),
		}).
		On("CONFLICT (party_id, instrument_admin, instrument_id) DO UPDATE").
		Set("amount = EXCLUDED.amount").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("upsert balance: %w", err)
	}

	// Step 3: update holder_count if the balance crossed zero.
	wasZero := isNew || oldAmount.IsZero()
	isZero := newAmount.IsZero()
	var holderDelta int64
	switch {
	case wasZero && !isZero:
		holderDelta = 1
	case !wasZero && isZero:
		holderDelta = -1
	}
	if holderDelta != 0 {
		_, err = s.db.NewUpdate().
			Model((*TokenDao)(nil)).
			Set("holder_count = holder_count + ?", holderDelta).
			Where("instrument_admin = ?", instrumentAdmin).
			Where("instrument_id = ?", instrumentID).
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("update holder count: %w", err)
		}
	}
	return nil
}

// ─── holding methods ────────────────────────────────────────────────────────

// InsertHolding records an active holding contract and reports whether a row
// was inserted. Idempotent by ContractID: a replayed CREATED event returns false.
func (s *PGStore) InsertHolding(ctx context.Context, h *indexer.HoldingChange) (bool, error) {
	dao := &HoldingDao{
		ContractID:      h.ContractID,
		Owner:           h.Owner,
		InstrumentAdmin: h.InstrumentAdmin,
		InstrumentID:    h.InstrumentID,
		Amount:          h.Amount,
		LedgerOffset:    h.LedgerOffset,
		Locked:          h.Locked,
		Kind:            toHoldingKind(h.Kind),
	}
	result, err := s.db.NewInsert().
		Model(dao).
		On("CONFLICT (contract_id) DO NOTHING").
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("insert holding: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert holding rows affected: %w", err)
	}
	return n > 0, nil
}

// TakeHolding deletes the holding row matching contractID and returns its
// owner/instrument/amount so the caller can apply the symmetric balance delta.
// Returns ok=false when the row does not exist (replayed ARCHIVED event).
func (s *PGStore) TakeHolding(ctx context.Context, contractID string) (h indexer.HoldingChange, ok bool, err error) {
	var dao HoldingDao
	err = s.db.NewSelect().
		Model(&dao).
		Where("contract_id = ?", contractID).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return indexer.HoldingChange{}, false, nil
		}
		return indexer.HoldingChange{}, false, fmt.Errorf("select holding: %w", err)
	}
	if _, err := s.db.NewDelete().
		Model((*HoldingDao)(nil)).
		Where("contract_id = ?", contractID).
		Exec(ctx); err != nil {
		return indexer.HoldingChange{}, false, fmt.Errorf("delete holding: %w", err)
	}
	return indexer.HoldingChange{
		ContractID:      dao.ContractID,
		Owner:           dao.Owner,
		InstrumentAdmin: dao.InstrumentAdmin,
		InstrumentID:    dao.InstrumentID,
		Amount:          dao.Amount,
		LedgerOffset:    dao.LedgerOffset,
		Locked:          dao.Locked,
		Kind:            fromHoldingKind(dao.Kind),
	}, true, nil
}

// ─── transfer methods ────────────────────────────────────────────────────────

// InsertTransfer records a new offer-based transfer (Kind "offer") with status
// "pending". Idempotent by ContractID.
// InsertTransfer records a transfer with the caller-provided Kind and Status
// (offer/pending for a new TransferOffer, direct/completed for a settled CIP-56
// transfer). Idempotent by ContractID: the ledger stream is replayed from the
// last saved offset on restart/reconnect, so re-seeing the same contract is a
// no-op rather than an error or a duplicate.
func (s *PGStore) InsertTransfer(ctx context.Context, t *indexer.Transfer) error {
	_, err := s.db.NewInsert().
		Model(toTransferDao(t)).
		On("CONFLICT (contract_id) DO NOTHING").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("insert transfer: %w", err)
	}
	return nil
}

// FinalizeTransfer sets an archived offer's terminal status ("completed" on
// accept, "canceled" on withdraw/reject). Only still-pending rows are updated —
// an already-finalized row keeps its status, making stream replays no-ops.
// No-op when not found.
func (s *PGStore) FinalizeTransfer(ctx context.Context, contractID, status string) error {
	_, err := s.db.NewUpdate().
		Model((*TransferDao)(nil)).
		Set("status = ?", status).
		Where("contract_id = ?", contractID).
		Where("status = ?", indexer.TransferStatusPending).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("finalize transfer: %w", err)
	}
	return nil
}

// GetTransfer looks up a single transfer by its contract ID. Returns (nil, nil)
// when no such row exists. A pending offer whose expires_at is in the past is
// surfaced with the derived "expired" status, matching ListTransfers.
func (s *PGStore) GetTransfer(ctx context.Context, contractID string) (*indexer.Transfer, error) {
	dao := new(TransferDao)
	err := s.db.NewSelect().Model(dao).
		Where("contract_id = ?", contractID).
		Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get transfer: %w", err)
	}
	t := fromTransferDao(dao)
	now := time.Now().UTC()
	if t.Status == indexer.TransferStatusPending && t.ExpiresAt != nil && !t.ExpiresAt.After(now) {
		t.Status = indexer.TransferStatusExpired
	}
	return &t, nil
}

// ListTransfers returns a party's transfers from indexer_transfers, newest first,
// with native pagination. Role selects the matching side; status filters the
// lifecycle. "expired" is derived (pending row whose expires_at is in the past) —
// after scanning, rows still stored "pending" but past their expiry are surfaced
// with Status "expired".
func (s *PGStore) ListTransfers(
	ctx context.Context, partyID string, query indexer.TransferQuery, p indexer.Pagination,
) ([]indexer.Transfer, int64, error) {
	now := time.Now().UTC()
	var daos []TransferDao
	var total int
	err := s.runReadTx(ctx, func(ctx context.Context, db bun.IDB) error {
		q := db.NewSelect().Model(&daos).OrderExpr("created_at DESC")

		switch query.Role {
		case indexer.TransferRoleSender:
			q = q.Where("from_party_id = ?", partyID)
		case indexer.TransferRoleAny:
			q = q.Where("(from_party_id = ? OR to_party_id = ?)", partyID, partyID)
		default: // receiver
			q = q.Where("to_party_id = ?", partyID)
		}

		switch query.Status {
		case indexer.TransferStatusPending:
			q = q.Where("status = ?", indexer.TransferStatusPending).
				Where("(expires_at IS NULL OR expires_at > ?)", now)
		case indexer.TransferStatusExpired:
			q = q.Where("status = ?", indexer.TransferStatusPending).
				Where("expires_at IS NOT NULL AND expires_at <= ?", now)
		case indexer.TransferStatusCompleted:
			q = q.Where("status = ?", indexer.TransferStatusCompleted)
		case indexer.TransferStatusCanceled:
			q = q.Where("status = ?", indexer.TransferStatusCanceled)
		case indexer.TransferStatusRejected:
			q = q.Where("status = ?", indexer.TransferStatusRejected)
		default: // "" = all statuses, no filter
		}

		var err error
		if total, err = q.Count(ctx); err != nil {
			return fmt.Errorf("count: %w", err)
		}
		return q.Limit(p.Limit).Offset((p.Page - 1) * p.Limit).Scan(ctx)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list transfers: %w", err)
	}
	out := make([]indexer.Transfer, len(daos))
	for i := range daos {
		out[i] = fromTransferDao(&daos[i])
		// Surface the derived "expired" status so callers see it on any filter.
		if out[i].Status == indexer.TransferStatusPending &&
			out[i].ExpiresAt != nil && !out[i].ExpiresAt.After(now) {
			out[i].Status = indexer.TransferStatusExpired
		}
	}
	return out, int64(total), nil
}

// ListPendingTransfers returns all pending (not expired) offer-based transfers
// across all parties, oldest first (created_at ASC), with pagination. Drives the
// custodial accept worker.
func (s *PGStore) ListPendingTransfers(
	ctx context.Context, p indexer.Pagination,
) ([]indexer.Transfer, int64, error) {
	now := time.Now().UTC()
	var daos []TransferDao
	var total int
	err := s.runReadTx(ctx, func(ctx context.Context, db bun.IDB) error {
		q := db.NewSelect().Model(&daos).
			Where("kind = ?", indexer.TransferKindOffer).
			Where("status = ?", indexer.TransferStatusPending).
			Where("(expires_at IS NULL OR expires_at > ?)", now).
			// Oldest first (FIFO): the accept worker drains the longest-pending
			// offers — those most at risk of expiring — before newer ones.
			OrderExpr("created_at ASC")
		var err error
		if total, err = q.Count(ctx); err != nil {
			return fmt.Errorf("count: %w", err)
		}
		return q.Limit(p.Limit).Offset((p.Page - 1) * p.Limit).Scan(ctx)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list pending transfers: %w", err)
	}
	out := make([]indexer.Transfer, len(daos))
	for i := range daos {
		out[i] = fromTransferDao(&daos[i])
	}
	return out, int64(total), nil
}

// ─── service.Store read-path methods ─────────────────────────────────────────

// GetToken retrieves token metadata by composite key. Returns nil, nil when not found.
func (s *PGStore) GetToken(ctx context.Context, admin, id string) (*indexer.Token, error) {
	dao := new(TokenDao)
	err := s.db.NewSelect().Model(dao).
		Where("instrument_admin = ?", admin).
		Where("instrument_id = ?", id).
		Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get token: %w", err)
	}
	return fromTokenDao(dao), nil
}

// ListTokens returns a paginated list of all indexed tokens, ordered by first_seen_offset ASC.
// The Count and Scan are executed within a single read-only transaction so the total
// and the page are derived from the same consistent snapshot (see runReadTx).
func (s *PGStore) ListTokens(ctx context.Context, p indexer.Pagination) ([]*indexer.Token, int64, error) {
	var daos []TokenDao
	var total int
	err := s.runReadTx(ctx, func(ctx context.Context, db bun.IDB) error {
		q := db.NewSelect().Model(&daos).OrderExpr("first_seen_offset ASC")
		var err error
		if total, err = q.Count(ctx); err != nil {
			return fmt.Errorf("count: %w", err)
		}
		return q.Limit(p.Limit).Offset((p.Page - 1) * p.Limit).Scan(ctx)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list tokens: %w", err)
	}
	tokens := make([]*indexer.Token, len(daos))
	for i := range daos {
		tokens[i] = fromTokenDao(&daos[i])
	}
	return tokens, int64(total), nil
}

// GetBalance retrieves a single balance record. Returns nil, nil when not found.
func (s *PGStore) GetBalance(ctx context.Context, partyID, admin, id string) (*indexer.Balance, error) {
	dao := new(BalanceDao)
	err := s.db.NewSelect().Model(dao).
		Where("party_id = ?", partyID).
		Where("instrument_admin = ?", admin).
		Where("instrument_id = ?", id).
		Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get balance: %w", err)
	}
	return fromBalanceDao(dao), nil
}

// ListBalancesForParty returns a paginated list of all holdings for a given party.
// The Count and Scan are executed within a single read-only transaction so the total
// and the page are derived from the same consistent snapshot (see runReadTx).
func (s *PGStore) ListBalancesForParty(ctx context.Context, partyID string, p indexer.Pagination) ([]*indexer.Balance, int64, error) {
	var daos []BalanceDao
	var total int
	err := s.runReadTx(ctx, func(ctx context.Context, db bun.IDB) error {
		q := db.NewSelect().Model(&daos).
			Where("party_id = ?", partyID).
			OrderExpr("instrument_admin ASC, instrument_id ASC")
		var err error
		if total, err = q.Count(ctx); err != nil {
			return fmt.Errorf("count: %w", err)
		}
		return q.Limit(p.Limit).Offset((p.Page - 1) * p.Limit).Scan(ctx)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list balances for party: %w", err)
	}
	balances := make([]*indexer.Balance, len(daos))
	for i := range daos {
		balances[i] = fromBalanceDao(&daos[i])
	}
	return balances, int64(total), nil
}

// ListHoldings returns a paginated list of a party's active holdings. Empty admin
// or id means no filter on that field.
func (s *PGStore) ListHoldings(
	ctx context.Context, partyID, admin, id string, p indexer.Pagination,
) ([]*indexer.Holding, int64, error) {
	var daos []HoldingDao
	var total int
	err := s.runReadTx(ctx, func(ctx context.Context, db bun.IDB) error {
		q := db.NewSelect().Model(&daos).
			Where("owner = ?", partyID).
			OrderExpr("instrument_admin ASC, instrument_id ASC, ledger_offset ASC, contract_id ASC")
		if admin != "" {
			q = q.Where("instrument_admin = ?", admin)
		}
		if id != "" {
			q = q.Where("instrument_id = ?", id)
		}
		var err error
		if total, err = q.Count(ctx); err != nil {
			return fmt.Errorf("count: %w", err)
		}
		return q.Limit(p.Limit).Offset((p.Page - 1) * p.Limit).Scan(ctx)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list holdings: %w", err)
	}
	holdings := make([]*indexer.Holding, len(daos))
	for i := range daos {
		holdings[i] = fromHoldingDao(&daos[i])
	}
	return holdings, int64(total), nil
}

// ListBalancesForToken returns a paginated list of all holders of a given token.
// The Count and Scan are executed within a single read-only transaction so the total
// and the page are derived from the same consistent snapshot (see runReadTx).
func (s *PGStore) ListBalancesForToken(ctx context.Context, admin, id string, p indexer.Pagination) ([]*indexer.Balance, int64, error) {
	var daos []BalanceDao
	var total int
	err := s.runReadTx(ctx, func(ctx context.Context, db bun.IDB) error {
		q := db.NewSelect().Model(&daos).
			Where("instrument_admin = ?", admin).
			Where("instrument_id = ?", id).
			OrderExpr("party_id ASC")
		var err error
		if total, err = q.Count(ctx); err != nil {
			return fmt.Errorf("count: %w", err)
		}
		return q.Limit(p.Limit).Offset((p.Page - 1) * p.Limit).Scan(ctx)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list balances for token: %w", err)
	}
	balances := make([]*indexer.Balance, len(daos))
	for i := range daos {
		balances[i] = fromBalanceDao(&daos[i])
	}
	return balances, int64(total), nil
}

// GetEvent retrieves a single event by contract ID. Returns nil, nil when not found.
func (s *PGStore) GetEvent(ctx context.Context, contractID string) (*indexer.ParsedEvent, error) {
	dao := new(EventDao)
	err := s.db.NewSelect().Model(dao).
		Where("contract_id = ?", contractID).
		Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get event: %w", err)
	}
	return fromEventDao(dao), nil
}

// ListEvents returns a paginated, ledger_offset-ascending list of events.
// Zero-value EventFilter fields are ignored.
// The Count and Scan are executed within a single read-only transaction so the total
// and the page are derived from the same consistent snapshot (see runReadTx).
func (s *PGStore) ListEvents(ctx context.Context, f indexer.EventFilter, p indexer.Pagination) ([]*indexer.ParsedEvent, int64, error) {
	var daos []EventDao
	var total int
	err := s.runReadTx(ctx, func(ctx context.Context, db bun.IDB) error {
		q := db.NewSelect().Model(&daos).OrderExpr("ledger_offset ASC")
		if f.InstrumentAdmin != "" {
			q = q.Where("instrument_admin = ?", f.InstrumentAdmin)
		}
		if f.InstrumentID != "" {
			q = q.Where("instrument_id = ?", f.InstrumentID)
		}
		if f.PartyID != "" {
			q = q.Where("(from_party_id = ? OR to_party_id = ?)", f.PartyID, f.PartyID)
		}
		if f.EventType != "" {
			q = q.Where("event_type = ?", string(f.EventType))
		}
		var err error
		if total, err = q.Count(ctx); err != nil {
			return fmt.Errorf("count: %w", err)
		}
		return q.Limit(p.Limit).Offset((p.Page - 1) * p.Limit).Scan(ctx)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list events: %w", err)
	}
	events := make([]*indexer.ParsedEvent, len(daos))
	for i := range daos {
		events[i] = fromEventDao(&daos[i])
	}
	return events, int64(total), nil
}
