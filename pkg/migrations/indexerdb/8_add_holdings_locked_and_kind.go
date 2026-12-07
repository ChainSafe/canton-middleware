// SPDX-License-Identifier: Apache-2.0

package indexerdb

import (
	"context"
	"log"

	"github.com/uptrace/bun"

	indexerstore "github.com/chainsafe/canton-middleware/pkg/indexer/store"
)

func init() {
	Migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		log.Println("adding locked and kind columns to indexer_holdings...")
		// Every existing row is an unlocked Utility.Registry holding.
		for _, column := range []string{
			"locked BOOLEAN NOT NULL DEFAULT false",
			"kind VARCHAR(16) NOT NULL DEFAULT 'registry'",
		} {
			if _, err := db.NewAddColumn().
				Model(&indexerstore.HoldingDao{}).
				ColumnExpr(column).
				IfNotExists().
				Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	}, func(ctx context.Context, db *bun.DB) error {
		log.Println("removing CIP-56 holdings and dropping locked and kind columns from indexer_holdings...")
		// Earlier versions keep only Utility.Registry holdings in this table.
		if _, err := db.NewDelete().
			Model(&indexerstore.HoldingDao{}).
			Where("kind = ?", "cip56").
			Exec(ctx); err != nil {
			return err
		}
		for _, column := range []string{"locked", "kind"} {
			if _, err := db.NewDropColumn().
				Model(&indexerstore.HoldingDao{}).
				Column(column).
				Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	})
}
