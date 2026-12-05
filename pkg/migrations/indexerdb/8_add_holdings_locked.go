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
		log.Println("adding locked column to indexer_holdings...")
		_, err := db.NewAddColumn().
			Model(&indexerstore.HoldingDao{}).
			ColumnExpr("locked BOOLEAN NOT NULL DEFAULT false").
			IfNotExists().
			Exec(ctx)
		return err
	}, func(ctx context.Context, db *bun.DB) error {
		log.Println("dropping locked column from indexer_holdings...")
		_, err := db.NewDropColumn().
			Model(&indexerstore.HoldingDao{}).
			Column("locked").
			Exec(ctx)
		return err
	})
}
