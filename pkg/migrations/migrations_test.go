// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"testing"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"

	ethrpcstore "github.com/chainsafe/canton-middleware/pkg/ethrpc/store"
	indexerstore "github.com/chainsafe/canton-middleware/pkg/indexer/store"
	"github.com/chainsafe/canton-middleware/pkg/migrations/apidb"
	"github.com/chainsafe/canton-middleware/pkg/migrations/indexerdb"
	"github.com/chainsafe/canton-middleware/pkg/migrations/relayerdb"
	mghelper "github.com/chainsafe/canton-middleware/pkg/pgutil"
	reconcilerstore "github.com/chainsafe/canton-middleware/pkg/reconciler/store"
	relayerstore "github.com/chainsafe/canton-middleware/pkg/relayer/store"
	"github.com/chainsafe/canton-middleware/pkg/userstore"
)

func modelCount(t *testing.T, ctx context.Context, db *bun.DB, model any) int {
	t.Helper()

	count, err := db.NewSelect().Model(model).Count(ctx)
	if err != nil {
		t.Fatalf("count failed for %T: %v", model, err)
	}
	return count
}

func TestAPIDBMigrations_Apply(t *testing.T) {
	db, cleanup := mghelper.SetupTestDB(t)
	defer cleanup()
	ctx := context.Background()

	migrator := migrate.NewMigrator(db, apidb.Migrations)

	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}

	group, err := migrator.Migrate(ctx)
	if err != nil {
		t.Fatalf("Migrate() failed: %v", err)
	}
	if group.IsZero() {
		t.Error("expected migrations to run, but none were applied")
	}

	modelCount(t, ctx, db, &userstore.UserDao{})
	modelCount(t, ctx, db, &userstore.WhitelistDao{})
	modelCount(t, ctx, db, &reconcilerstore.TokenMetricsDao{})
	modelCount(t, ctx, db, &reconcilerstore.BridgeEventDao{})
	modelCount(t, ctx, db, &reconcilerstore.ReconciliationStateDao{})
	modelCount(t, ctx, db, &ethrpcstore.EvmTransactionDao{})
	modelCount(t, ctx, db, &ethrpcstore.EvmStateDao{})
	modelCount(t, ctx, db, &ethrpcstore.EvmLogDao{})
	modelCount(t, ctx, db, &reconcilerstore.UserTokenBalanceDao{})
}

func TestRelayerDBMigrations_Apply(t *testing.T) {
	db, cleanup := mghelper.SetupTestDB(t)
	defer cleanup()
	ctx := context.Background()

	migrator := migrate.NewMigrator(db, relayerdb.Migrations)

	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}

	group, err := migrator.Migrate(ctx)
	if err != nil {
		t.Fatalf("Migrate() failed: %v", err)
	}
	if group.IsZero() {
		t.Error("expected migrations to run, but none were applied")
	}

	modelCount(t, ctx, db, &relayerstore.TransferDao{})
	modelCount(t, ctx, db, &relayerstore.ChainStateDao{})
}

func TestMigrations_Idempotency(t *testing.T) {
	db, cleanup := mghelper.SetupTestDB(t)
	defer cleanup()
	ctx := context.Background()

	migrator := migrate.NewMigrator(db, apidb.Migrations)

	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}

	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate() failed: %v", err)
	}

	group, err := migrator.Migrate(ctx)
	if err != nil {
		t.Fatalf("second Migrate() failed: %v", err)
	}
	if !group.IsZero() {
		t.Error("expected no new migrations on second run")
	}
}

func TestMigrations_Rollback(t *testing.T) {
	db, cleanup := mghelper.SetupTestDB(t)
	defer cleanup()
	ctx := context.Background()

	migrator := migrate.NewMigrator(db, relayerdb.Migrations)

	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}

	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() failed: %v", err)
	}

	group, err := migrator.Rollback(ctx)
	if err != nil {
		t.Fatalf("Rollback() failed: %v", err)
	}
	if group.IsZero() {
		t.Error("expected rollback to process a migration")
	}
}

func TestSeedData_Applied(t *testing.T) {
	db, cleanup := mghelper.SetupTestDB(t)
	defer cleanup()
	ctx := context.Background()

	migrator := migrate.NewMigrator(db, apidb.Migrations)
	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() failed: %v", err)
	}

	count, err := db.NewSelect().
		Model((*reconcilerstore.TokenMetricsDao)(nil)).
		Where("token_symbol IN (?)", bun.List([]string{"PROMPT", "DEMO"})).
		Count(ctx)
	if err != nil {
		t.Fatalf("failed to query seeded tokens: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 seeded tokens (PROMPT, DEMO), got %d", count)
	}

	var tokens []reconcilerstore.TokenMetricsDao
	if err = db.NewSelect().
		Model(&tokens).
		Where("token_symbol IN (?)", bun.List([]string{"PROMPT", "DEMO"})).
		Order("token_symbol ASC").
		Scan(ctx); err != nil {
		t.Fatalf("failed to scan token data: %v", err)
	}
	if len(tokens) != 2 {
		t.Fatalf("expected 2 seeded tokens, got %d", len(tokens))
	}
}

func TestSingletonConstraint_Applied(t *testing.T) {
	db, cleanup := mghelper.SetupTestDB(t)
	defer cleanup()
	ctx := context.Background()

	migrator := migrate.NewMigrator(db, apidb.Migrations)
	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() failed: %v", err)
	}

	if got := modelCount(t, ctx, db, &reconcilerstore.ReconciliationStateDao{}); got != 1 {
		t.Fatalf("expected one reconciliation state row, got %d", got)
	}

	_, err := db.NewInsert().
		Model(&reconcilerstore.ReconciliationStateDao{
			ID:                  2,
			LastProcessedOffset: 0,
			EventsProcessed:     0,
		}).
		Exec(ctx)
	if err == nil {
		t.Fatal("expected singleton constraint violation, insert succeeded")
	}

	if got := modelCount(t, ctx, db, &reconcilerstore.ReconciliationStateDao{}); got != 1 {
		t.Fatalf("expected one reconciliation state row after violation, got %d", got)
	}
}

func TestSeedData_Idempotency(t *testing.T) {
	db, cleanup := mghelper.SetupTestDB(t)
	defer cleanup()
	ctx := context.Background()

	migrator := migrate.NewMigrator(db, apidb.Migrations)
	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate() failed: %v", err)
	}

	_, err := db.NewInsert().
		Model(&reconcilerstore.TokenMetricsDao{
			TokenSymbol: "TEST",
			TotalSupply: "100",
		}).
		Exec(ctx)
	if err != nil {
		t.Fatalf("failed to insert test token: %v", err)
	}

	if _, err = migrator.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate() failed: %v", err)
	}

	count, err := db.NewSelect().
		Model((*reconcilerstore.TokenMetricsDao)(nil)).
		Where("token_symbol IN (?)", bun.List([]string{"PROMPT", "DEMO"})).
		Count(ctx)
	if err != nil {
		t.Fatalf("failed to query seeded tokens: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 seeded tokens after rerun, got %d", count)
	}
}

func TestEvmState_InitialData(t *testing.T) {
	db, cleanup := mghelper.SetupTestDB(t)
	defer cleanup()
	ctx := context.Background()

	migrator := migrate.NewMigrator(db, apidb.Migrations)
	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() failed: %v", err)
	}

	var state ethrpcstore.EvmStateDao
	err := db.NewSelect().Model(&state).Where("id = 1").Scan(ctx)
	if err != nil {
		t.Fatalf("failed to query evm_state row: %v", err)
	}
	if state.LatestBlock != 0 {
		t.Errorf("expected latest_block = 0, got %d", state.LatestBlock)
	}
}

// TestIndexerDBMigrations_HoldingsLockedOnExistingRows runs the indexer migrations
// over a holdings table that predates the locked column and already has a row.
func TestIndexerDBMigrations_HoldingsLockedOnExistingRows(t *testing.T) {
	db, cleanup := mghelper.SetupTestDB(t)
	defer cleanup()
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `CREATE TABLE indexer_holdings (
		contract_id varchar(255) PRIMARY KEY,
		owner varchar(255) NOT NULL,
		instrument_admin varchar(255) NOT NULL,
		instrument_id varchar(255) NOT NULL,
		amount text NOT NULL,
		ledger_offset BIGINT NOT NULL
	)`); err != nil {
		t.Fatalf("create legacy indexer_holdings failed: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO indexer_holdings VALUES ('legacy', 'alice', 'admin', 'USDCx', '5', 7)`); err != nil {
		t.Fatalf("insert legacy holding failed: %v", err)
	}

	migrator := migrate.NewMigrator(db, indexerdb.Migrations)
	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() failed: %v", err)
	}

	var h indexerstore.HoldingDao
	if err := db.NewSelect().Model(&h).Where("contract_id = ?", "legacy").Scan(ctx); err != nil {
		t.Fatalf("failed to read the legacy holding: %v", err)
	}
	if h.Locked || h.Kind != "registry" || h.Amount != "5" {
		t.Errorf("legacy holding after migration: got locked=%v kind=%q amount=%q, want locked=false kind=registry amount=5",
			h.Locked, h.Kind, h.Amount)
	}
}
