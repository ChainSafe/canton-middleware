// SPDX-License-Identifier: Apache-2.0

// Command indexer-reconcile compares the indexer's balances and total supply with the
// active holdings on its participant. It reads the indexer's own config file, so it
// sees the same participant with the same credentials. Exit code: 0 when everything
// matches, 1 on a mismatch, 2 on an error.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/ledger"
	"github.com/chainsafe/canton-middleware/pkg/config"
	"github.com/chainsafe/canton-middleware/pkg/indexer"
	indexerclient "github.com/chainsafe/canton-middleware/pkg/indexer/client"
	"github.com/chainsafe/canton-middleware/pkg/indexer/reconcile"
)

const (
	defaultInterval = 15 * time.Second
	defaultTimeout  = 5 * time.Minute
	clientTimeout   = 30 * time.Second
	// shortFingerprint is "1220" plus the first 8 hex digits of the key fingerprint.
	shortFingerprint = 12
)

func main() {
	os.Exit(run())
}

func run() int {
	configPath := flag.String("config", "config.yaml", "Path to the indexer configuration file")
	indexerURL := flag.String("indexer-url", "", "Indexer base URL (default http://127.0.0.1:<server.port> from the config)")
	attempts := flag.Int("attempts", 3, "Comparisons to try before reporting a mismatch; the indexer may lag the ledger")
	interval := flag.Duration("interval", defaultInterval, "Wait between attempts")
	timeout := flag.Duration("timeout", defaultTimeout, "Overall timeout")
	asJSON := flag.Bool("json", false, "Print the full report as JSON")
	fullIDs := flag.Bool("full-ids", false, "Print full party ids instead of shortened ones, in text and JSON")
	flag.Parse()

	cfg, err := config.LoadIndexerServer(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		return 2
	}
	if *indexerURL == "" {
		*indexerURL = fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.Port)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	ledgerClient, err := ledger.New(cfg.CantonLedger, ledger.WithLogger(zap.NewNop()))
	if err != nil {
		fmt.Fprintf(os.Stderr, "connect to ledger: %v\n", err)
		return 2
	}
	defer func() { _ = ledgerClient.Close() }()

	idxClient, err := indexerclient.New(*indexerURL, &http.Client{Timeout: clientTimeout})
	if err != nil {
		fmt.Fprintf(os.Stderr, "indexer client: %v\n", err)
		return 2
	}

	var whitelist []reconcile.Instrument
	if mode, keys := cfg.Indexer.FilterModeAndKeys(); mode == indexer.FilterModeWhitelist {
		whitelist = make([]reconcile.Instrument, 0, len(keys))
		for _, k := range keys {
			whitelist = append(whitelist, reconcile.Instrument{Admin: k.Admin, ID: k.ID})
		}
	}

	rep, err := reconcile.Run(ctx,
		reconcile.NewLedger(ledgerClient, cfg.Indexer.CIP56PackageID, cfg.Indexer.UtilityRegistryHoldingPackageID, whitelist),
		reconcile.NewIndexer(idxClient),
		reconcile.Options{Attempts: *attempts, Interval: *interval},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconcile: %v\n", err)
		return 2
	}

	ok := rep.OK()
	if !*fullIDs {
		rep = shortenParties(rep)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(os.Stderr, "encode report: %v\n", err)
			return 2
		}
	} else {
		printReport(os.Stdout, rep)
	}
	if !ok {
		return 1
	}
	return 0
}

// shortenParties returns a copy of rep with every party id shortened, so the output
// can be published without listing the participant's parties.
func shortenParties(rep *reconcile.Report) *reconcile.Report {
	out := *rep
	out.Instruments = make([]reconcile.InstrumentResult, len(rep.Instruments))
	for i, in := range rep.Instruments {
		in.Instrument.Admin = shortParty(in.Instrument.Admin)
		out.Instruments[i] = in
	}
	out.Mismatches = make([]reconcile.Mismatch, len(rep.Mismatches))
	for i, m := range rep.Mismatches {
		m.Instrument.Admin = shortParty(m.Instrument.Admin)
		m.Party = shortParty(m.Party)
		out.Mismatches[i] = m
	}
	return &out
}

func printReport(w io.Writer, rep *reconcile.Report) {
	fmt.Fprintf(w, "Ledger offset %d (attempt %d)\n\n", rep.LedgerOffset, rep.Attempt)
	for _, in := range rep.Instruments {
		fmt.Fprintf(w, "%s (admin %s, %s)\n", in.Instrument.ID, in.Instrument.Admin, in.Kind)
		switch {
		case in.SupplyChecked:
			indexed := "none"
			if in.IndexerSupply != nil {
				indexed = in.IndexerSupply.String()
			}
			fmt.Fprintf(w, "  total supply   ledger %s, indexer %s\n", in.LedgerSupply, indexed)
		default:
			fmt.Fprintf(w, "  total supply   ledger %s (visible holdings), not tracked by the indexer\n", in.LedgerSupply)
		}
		if !in.LockedAmount.IsZero() {
			fmt.Fprintf(w, "  locked         %s\n", in.LockedAmount)
		}
		fmt.Fprintf(w, "  holdings       %d\n", in.Holdings)
		fmt.Fprintf(w, "  balances       %d of %d parties match\n\n", in.PartiesMatch, in.Parties)
	}
	if rep.SkippedHoldings > 0 {
		fmt.Fprintf(w, "Skipped %d holdings with no owner or instrument, such as CIP-56 holdings from before 2.0. "+
			"They aren't compared.\n\n", rep.SkippedHoldings)
	}

	if rep.OK() {
		fmt.Fprintf(w, "RECONCILED: %d instruments, indexer matches the ledger\n", len(rep.Instruments))
		return
	}
	fmt.Fprintf(w, "MISMATCH: %d values differ\n", len(rep.Mismatches))
	for _, m := range rep.Mismatches {
		what := "total supply"
		if m.Party != "" {
			what = "balance of " + m.Party
		}
		fmt.Fprintf(w, "  %s %s: ledger %s, indexer %s\n", m.Instrument.ID, what, m.Ledger, m.Indexer)
	}
}

// shortParty keeps the hint and the first 8 hex digits of the fingerprint.
func shortParty(p string) string {
	hint, fp, ok := strings.Cut(p, "::")
	if !ok {
		return p
	}
	if len(fp) > shortFingerprint {
		fp = fp[:shortFingerprint] + "…"
	}
	return hint + "::" + fp
}
