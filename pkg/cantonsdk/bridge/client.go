// SPDX-License-Identifier: Apache-2.0

// Package bridge implements optional Wayfinder bridge operations for Canton.
//
// It provides deposit/withdrawal flows and bridge-related event queries.
// The bridge client is optional.
package bridge

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/identity"
	lapiv2 "github.com/chainsafe/canton-middleware/pkg/cantonsdk/lapi/v2"
	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/ledger"
	"github.com/chainsafe/canton-middleware/pkg/cantonsdk/values"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	streamReconnectDelay    = 5 * time.Second
	streamMaxReconnectDelay = 60 * time.Second
	// streamHealthyThreshold is the minimum time a stream must stay connected for it
	// to count as healthy, resetting the reconnect backoff. This keeps a routine
	// stream end after hours of stable operation from inheriting a maxed-out delay.
	streamHealthyThreshold    = 30 * time.Second
	withdrawalEventChannelCap = 10

	bridgeContractsModule = "Bridge.Contracts"
)

// Bridge defines bridge operations.
type Bridge interface {
	// GetDepositState returns whether the deposit with the given EVM tx hash has been minted
	// (an active DepositReceipt exists) and its active PendingDeposit, if any, both read at
	// the same ledger offset.
	GetDepositState(ctx context.Context, evmTxHash string) (*DepositState, error)

	// GetWayfinderBridgeConfigCID returns the active WayfinderBridgeConfig contract id.
	GetWayfinderBridgeConfigCID(ctx context.Context) (string, error)

	// CreatePendingDeposit creates a PendingDeposit on Canton from an EVM deposit event.
	CreatePendingDeposit(ctx context.Context, req CreatePendingDepositRequest) (*PendingDeposit, error)

	// ProcessDepositAndMint processes a PendingDeposit and mints tokens (choice on WayfinderBridgeConfig).
	ProcessDepositAndMint(ctx context.Context, req ProcessDepositRequest) (*ProcessedDeposit, error)

	// InitiateWithdrawal creates a WithdrawalRequest for a user (choice on WayfinderBridgeConfig).
	InitiateWithdrawal(ctx context.Context, req InitiateWithdrawalRequest) (string, error)

	// ProcessWithdrawal exercises the ProcessWithdrawal choice on a WithdrawalRequest contract,
	// burning tokens on Canton and creating a WithdrawalEvent. Returns the WithdrawalEvent CID.
	ProcessWithdrawal(ctx context.Context, withdrawalRequestCID string) (string, error)

	// CompleteWithdrawal marks a WithdrawalEvent as completed after the EVM release is finalized.
	CompleteWithdrawal(ctx context.Context, req CompleteWithdrawalRequest) error

	// ListPendingWithdrawals returns the active WithdrawalEvent contracts still in Pending status.
	ListPendingWithdrawals(ctx context.Context) ([]*WithdrawalEvent, error)

	// StreamWithdrawalEvents streams WithdrawalEvent contracts with automatic reconnection.
	StreamWithdrawalEvents(ctx context.Context, offset string) <-chan *WithdrawalEvent

	// GetLatestLedgerOffset returns the ledger end
	GetLatestLedgerOffset(ctx context.Context) (int64, error)
}

// Client implements bridge operations.
type Client struct {
	cfg      *Config
	ledger   ledger.Ledger
	identity identity.Identity
	logger   *zap.Logger
}

// New creates a new bridge client.
func New(cfg *Config, l ledger.Ledger, i identity.Identity, opts ...Option) (*Client, error) {
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	if l == nil {
		return nil, fmt.Errorf("nil ledger client")
	}
	if i == nil {
		return nil, fmt.Errorf("nil identity client")
	}
	s := applyOptions(opts)

	return &Client{
		cfg:      cfg,
		ledger:   l,
		identity: i,
		logger:   s.logger,
	}, nil
}

func (c *Client) GetWayfinderBridgeConfigCID(ctx context.Context) (string, error) {
	end, err := c.ledger.GetLedgerEnd(ctx)
	if err != nil {
		return "", err
	}
	if end == 0 {
		return "", fmt.Errorf("ledger is empty, no contracts exist")
	}

	tid := &lapiv2.Identifier{
		PackageId:  c.cfg.PackageID,
		ModuleName: c.cfg.Module,
		EntityName: "WayfinderBridgeConfig",
	}

	events, err := c.ledger.GetActiveContractsByTemplate(ctx, end, []string{c.cfg.OperatorParty}, tid)
	if err != nil {
		return "", fmt.Errorf("query WayfinderBridgeConfig: %w", err)
	}
	if len(events) == 0 {
		return "", fmt.Errorf("no active WayfinderBridgeConfig found")
	}

	return events[0].ContractId, nil
}

func (c *Client) GetDepositState(ctx context.Context, evmTxHash string) (*DepositState, error) {
	if evmTxHash == "" {
		return nil, fmt.Errorf("evm tx hash is required")
	}

	state := &DepositState{}
	end, err := c.ledger.GetLedgerEnd(ctx)
	if err != nil {
		return nil, err
	}
	if end == 0 {
		return state, nil
	}

	// Both lookups read the same offset: a deposit being processed concurrently is
	// then seen as either pending or minted, never as neither.
	receipt, err := c.findDepositContract(ctx, end, "DepositReceipt", evmTxHash)
	if err != nil {
		return nil, err
	}
	if receipt != nil {
		state.Minted = true
		return state, nil
	}

	pending, err := c.findDepositContract(ctx, end, "PendingDeposit", evmTxHash)
	if err != nil {
		return nil, err
	}
	if pending == nil {
		return state, nil
	}
	fields := values.RecordToMap(pending.CreateArguments)
	m, err := c.identity.GetFingerprintMapping(ctx, values.Text(fields["fingerprint"]))
	if err != nil {
		return nil, err
	}
	state.Pending = &PendingDeposit{
		ContractID:  pending.ContractId,
		MappingCID:  m.ContractID,
		Fingerprint: m.Fingerprint,
		CreatedAt:   pending.CreatedAt.AsTime(),
	}
	return state, nil
}

// findDepositContract returns the Common.FingerprintAuth contract of the given
// template (PendingDeposit or DepositReceipt) for evmTxHash active at offset, or
// nil if there is none.
func (c *Client) findDepositContract(ctx context.Context, offset int64, entityName, evmTxHash string) (*lapiv2.CreatedEvent, error) {
	// Common.FingerprintAuth templates live in the identity package, not the bridge package.
	tid := &lapiv2.Identifier{
		PackageId:  c.identity.PackageID(),
		ModuleName: "Common.FingerprintAuth",
		EntityName: entityName,
	}
	events, err := c.ledger.GetActiveContractsByTemplate(ctx, offset, []string{c.cfg.OperatorParty}, tid)
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", entityName, err)
	}
	for _, ce := range events {
		if values.Text(values.RecordToMap(ce.CreateArguments)["evmTxHash"]) == evmTxHash {
			return ce, nil
		}
	}
	return nil, nil
}

func (c *Client) CreatePendingDeposit(ctx context.Context, req CreatePendingDepositRequest) (*PendingDeposit, error) {
	if err := req.validate(); err != nil {
		return nil, fmt.Errorf("invalid request: %w", err)
	}

	configCID, err := c.GetWayfinderBridgeConfigCID(ctx)
	if err != nil {
		return nil, err
	}

	m, err := c.identity.GetFingerprintMapping(ctx, req.Fingerprint)
	if err != nil {
		return nil, err
	}
	req.Fingerprint = m.Fingerprint // replace with normalized fingerprint

	cmd := &lapiv2.Command{
		Command: &lapiv2.Command_Exercise{
			Exercise: &lapiv2.ExerciseCommand{
				TemplateId: &lapiv2.Identifier{
					PackageId:  c.cfg.PackageID,
					ModuleName: c.cfg.Module,
					EntityName: "WayfinderBridgeConfig",
				},
				ContractId:     configCID,
				Choice:         "CreatePendingDeposit",
				ChoiceArgument: &lapiv2.Value{Sum: &lapiv2.Value_Record{Record: encodeCreatePendingDepositArgs(req)}},
			},
		},
	}

	commandID := req.CommandID
	if commandID == "" {
		commandID = uuid.NewString()
	}

	resp, err := c.ledger.Command().SubmitAndWaitForTransaction(
		c.ledger.AuthContext(ctx),
		&lapiv2.SubmitAndWaitForTransactionRequest{
			Commands: &lapiv2.Commands{
				SynchronizerId: c.cfg.DomainID,
				CommandId:      commandID,
				UserId:         c.cfg.UserID,
				ActAs:          []string{c.cfg.OperatorParty},
				Commands:       []*lapiv2.Command{cmd},
			},
		},
	)
	if err != nil {
		if isAlreadyExistsError(err) {
			return nil, fmt.Errorf("create pending deposit: %w: %w", ErrDuplicateCommand, err)
		}
		return nil, fmt.Errorf("create pending deposit: %w", err)
	}
	if resp.Transaction == nil {
		return nil, fmt.Errorf("create pending deposit: missing transaction in response")
	}

	for _, e := range resp.Transaction.Events {
		created := e.GetCreated()
		if created == nil || created.TemplateId == nil {
			continue
		}
		if created.TemplateId.ModuleName == "Common.FingerprintAuth" && created.TemplateId.EntityName == "PendingDeposit" {
			return &PendingDeposit{
				ContractID:  created.ContractId,
				MappingCID:  m.ContractID,
				Fingerprint: m.Fingerprint,
				CreatedAt:   created.CreatedAt.AsTime(),
			}, nil
		}
	}

	return nil, fmt.Errorf("PendingDeposit contract not found in response")
}

func (c *Client) ProcessDepositAndMint(ctx context.Context, req ProcessDepositRequest) (*ProcessedDeposit, error) {
	if err := req.validate(); err != nil {
		return nil, fmt.Errorf("invalid request: %w", err)
	}

	configCID, err := c.GetWayfinderBridgeConfigCID(ctx)
	if err != nil {
		return nil, err
	}

	cmd := &lapiv2.Command{
		Command: &lapiv2.Command_Exercise{
			Exercise: &lapiv2.ExerciseCommand{
				TemplateId: &lapiv2.Identifier{
					PackageId:  c.cfg.PackageID,
					ModuleName: c.cfg.Module,
					EntityName: "WayfinderBridgeConfig",
				},
				ContractId:     configCID,
				Choice:         "ProcessDepositAndMint",
				ChoiceArgument: &lapiv2.Value{Sum: &lapiv2.Value_Record{Record: encodeProcessDepositAndMintArgs(req)}},
			},
		},
	}

	resp, err := c.ledger.Command().SubmitAndWaitForTransaction(
		c.ledger.AuthContext(ctx),
		&lapiv2.SubmitAndWaitForTransactionRequest{
			Commands: &lapiv2.Commands{
				SynchronizerId: c.cfg.DomainID,
				CommandId:      uuid.NewString(),
				UserId:         c.cfg.UserID,
				ActAs:          []string{c.cfg.OperatorParty},
				Commands:       []*lapiv2.Command{cmd},
			},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("process deposit and mint: %w", err)
	}
	if resp.Transaction == nil {
		return nil, fmt.Errorf("process deposit and mint: missing transaction in response")
	}

	// Locate the minted holding and verify the TokenTransferEvent the indexer
	// relies on was emitted in the same transaction. The mint creates both
	// atomically (CIP56.Config:TokenConfig.IssuerMint), and the event is
	// issuer-signed, so both are visible in this issuer-scoped response.
	var holdingCID string
	var transferEventPackageID string
	for _, e := range resp.Transaction.Events {
		created := e.GetCreated()
		if created == nil || created.TemplateId == nil {
			continue
		}
		// Diagnostic: every created contract with its package id, so a package
		// mismatch (event under a cip56-token package the indexer's #cip56-token
		// filter doesn't match) is visible without a ledger query.
		c.logger.Debug("ProcessDepositAndMint created contract",
			zap.String("package_id", created.TemplateId.PackageId),
			zap.String("module", created.TemplateId.ModuleName),
			zap.String("entity", created.TemplateId.EntityName),
			zap.String("contract_id", created.ContractId))

		switch {
		case created.TemplateId.ModuleName == "CIP56.Token" && created.TemplateId.EntityName == "CIP56Holding":
			holdingCID = created.ContractId
		case created.TemplateId.ModuleName == "CIP56.Events" && created.TemplateId.EntityName == "TokenTransferEvent":
			transferEventPackageID = created.TemplateId.PackageId
		}
	}

	if holdingCID == "" {
		return nil, fmt.Errorf("CIP56Holding contract not found in response")
	}

	// A holding without a TokenTransferEvent mints tokens that the indexer can
	// never see (balances stay flat). Surface it loudly instead of silently
	// succeeding — this is the failure mode that hid the missing-balance bug.
	if transferEventPackageID == "" {
		c.logger.Warn("ProcessDepositAndMint created a CIP56Holding but NO TokenTransferEvent; "+
			"indexer-derived balances will not reflect this mint. Check the deployed "+
			"bridge-wayfinder/cip56-token package versions.",
			zap.String("holding_cid", holdingCID))
	} else {
		c.logger.Info("ProcessDepositAndMint emitted TokenTransferEvent",
			zap.String("token_transfer_event_package_id", transferEventPackageID))
	}

	return &ProcessedDeposit{ContractID: holdingCID}, nil
}

func (c *Client) InitiateWithdrawal(ctx context.Context, req InitiateWithdrawalRequest) (string, error) {
	if err := req.validate(); err != nil {
		return "", fmt.Errorf("invalid request: %w", err)
	}

	configCID, err := c.GetWayfinderBridgeConfigCID(ctx)
	if err != nil {
		return "", err
	}

	cmd := &lapiv2.Command{
		Command: &lapiv2.Command_Exercise{
			Exercise: &lapiv2.ExerciseCommand{
				TemplateId: &lapiv2.Identifier{
					PackageId:  c.cfg.PackageID,
					ModuleName: c.cfg.Module,
					EntityName: "WayfinderBridgeConfig",
				},
				ContractId:     configCID,
				Choice:         "InitiateWithdrawal",
				ChoiceArgument: &lapiv2.Value{Sum: &lapiv2.Value_Record{Record: encodeInitiateWithdrawalArgs(req)}},
			},
		},
	}

	resp, err := c.ledger.Command().SubmitAndWaitForTransaction(
		c.ledger.AuthContext(ctx),
		&lapiv2.SubmitAndWaitForTransactionRequest{
			Commands: &lapiv2.Commands{
				SynchronizerId: c.cfg.DomainID,
				CommandId:      uuid.NewString(),
				UserId:         c.cfg.UserID,
				ActAs:          []string{c.cfg.OperatorParty},
				Commands:       []*lapiv2.Command{cmd},
			},
		},
	)
	if err != nil {
		return "", fmt.Errorf("initiate withdrawal: %w", err)
	}
	if resp.Transaction == nil {
		return "", fmt.Errorf("initiate withdrawal: missing transaction in response")
	}

	for _, e := range resp.Transaction.Events {
		created := e.GetCreated()
		if created == nil || created.TemplateId == nil {
			continue
		}
		if created.TemplateId.ModuleName == bridgeContractsModule && created.TemplateId.EntityName == "WithdrawalRequest" {
			return created.ContractId, nil
		}
	}

	return "", fmt.Errorf("WithdrawalRequest contract not found in response")
}

func (c *Client) ProcessWithdrawal(ctx context.Context, withdrawalRequestCID string) (string, error) {
	cmd := &lapiv2.Command{
		Command: &lapiv2.Command_Exercise{
			Exercise: &lapiv2.ExerciseCommand{
				TemplateId: &lapiv2.Identifier{
					PackageId:  c.corePackageID(),
					ModuleName: bridgeContractsModule,
					EntityName: "WithdrawalRequest",
				},
				ContractId:     withdrawalRequestCID,
				Choice:         "ProcessWithdrawal",
				ChoiceArgument: &lapiv2.Value{Sum: &lapiv2.Value_Record{Record: encodeProcessWithdrawalArgs()}},
			},
		},
	}

	resp, err := c.ledger.Command().SubmitAndWaitForTransaction(
		c.ledger.AuthContext(ctx),
		&lapiv2.SubmitAndWaitForTransactionRequest{
			Commands: &lapiv2.Commands{
				SynchronizerId: c.cfg.DomainID,
				CommandId:      uuid.NewString(),
				UserId:         c.cfg.UserID,
				ActAs:          []string{c.cfg.OperatorParty},
				Commands:       []*lapiv2.Command{cmd},
			},
		},
	)
	if err != nil {
		return "", fmt.Errorf("process withdrawal: %w", err)
	}
	if resp.Transaction == nil {
		return "", fmt.Errorf("process withdrawal: missing transaction in response")
	}

	for _, e := range resp.Transaction.Events {
		created := e.GetCreated()
		if created == nil || created.TemplateId == nil {
			continue
		}
		if created.TemplateId.ModuleName == bridgeContractsModule && created.TemplateId.EntityName == "WithdrawalEvent" {
			return created.ContractId, nil
		}
	}

	return "", fmt.Errorf("WithdrawalEvent contract not found in response")
}

func (c *Client) CompleteWithdrawal(ctx context.Context, req CompleteWithdrawalRequest) error {
	if err := req.validate(); err != nil {
		return fmt.Errorf("invalid request: %w", err)
	}

	cmd := &lapiv2.Command{
		Command: &lapiv2.Command_Exercise{
			Exercise: &lapiv2.ExerciseCommand{
				TemplateId: &lapiv2.Identifier{
					PackageId:  c.corePackageID(),
					ModuleName: bridgeContractsModule,
					EntityName: "WithdrawalEvent",
				},
				ContractId:     req.WithdrawalEventCID,
				Choice:         "CompleteWithdrawal",
				ChoiceArgument: &lapiv2.Value{Sum: &lapiv2.Value_Record{Record: encodeCompleteWithdrawalArgs(req.EvmTxHash)}},
			},
		},
	}

	_, err := c.ledger.Command().SubmitAndWait(
		c.ledger.AuthContext(ctx),
		&lapiv2.SubmitAndWaitRequest{
			Commands: &lapiv2.Commands{
				SynchronizerId: c.cfg.DomainID,
				CommandId:      uuid.NewString(),
				UserId:         c.cfg.UserID,
				ActAs:          []string{c.cfg.OperatorParty},
				Commands:       []*lapiv2.Command{cmd},
			},
		},
	)
	if err != nil {
		if isAlreadyExistsError(err) { // TODO: verify it works
			return nil
		}
		return fmt.Errorf("complete withdrawal: %w", err)
	}

	return nil
}

func (c *Client) ListPendingWithdrawals(ctx context.Context) ([]*WithdrawalEvent, error) {
	end, err := c.ledger.GetLedgerEnd(ctx)
	if err != nil {
		return nil, err
	}
	if end == 0 {
		return nil, nil
	}

	tid := &lapiv2.Identifier{
		PackageId:  c.corePackageID(),
		ModuleName: bridgeContractsModule,
		EntityName: "WithdrawalEvent",
	}
	events, err := c.ledger.GetActiveContractsByTemplate(ctx, end, []string{c.cfg.OperatorParty}, tid)
	if err != nil {
		return nil, fmt.Errorf("query WithdrawalEvent: %w", err)
	}

	var pending []*WithdrawalEvent
	for _, ce := range events {
		if we := decodeWithdrawalEvent(ce, ""); we.Status == WithdrawalStatusPending {
			pending = append(pending, we)
		}
	}
	return pending, nil
}

func (c *Client) StreamWithdrawalEvents(ctx context.Context, offset string) <-chan *WithdrawalEvent {
	outCh := make(chan *WithdrawalEvent, withdrawalEventChannelCap)

	go func() {
		defer close(outCh)

		currentOffset := offset
		reconnectDelay := streamReconnectDelay

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			streamStart := time.Now()
			err := c.streamWithdrawalEventsOnce(ctx, currentOffset, outCh, &currentOffset)
			if ctx.Err() != nil {
				return
			}

			// A stream that stayed connected for a healthy duration is treated as a
			// fresh start, so a routine end after stable operation reconnects promptly
			// instead of inheriting a backoff grown by earlier transient failures.
			if time.Since(streamStart) >= streamHealthyThreshold {
				reconnectDelay = streamReconnectDelay
			}

			// A live GetUpdates subscription is open-ended, so any stream end —
			// including io.EOF from a server-side/load-balancer idle timeout or a
			// Canton node rollout — is transient. Reconnect from the last processed
			// offset with backoff rather than closing the channel, which would make
			// the relayer's Canton source report a fatal error and exit the process.
			c.logger.Warn("withdrawal stream ended; reconnecting",
				zap.String("from_offset", currentOffset),
				zap.Duration("backoff", reconnectDelay),
				zap.Error(err))

			if isAuthError(err) {
				c.ledger.InvalidateToken()
				reconnectDelay = streamReconnectDelay
			}

			select {
			case <-ctx.Done():
				return
			case <-time.After(reconnectDelay):
			}

			reconnectDelay = min(reconnectDelay*2, streamMaxReconnectDelay)
		}
	}()

	return outCh
}

func (c *Client) streamWithdrawalEventsOnce(ctx context.Context, offset string, outCh chan<- *WithdrawalEvent, lastOffset *string) error {
	authCtx := c.ledger.AuthContext(ctx)

	beginExclusive, err := parseOffset(offset)
	if err != nil {
		return err
	}

	updateFormat := &lapiv2.UpdateFormat{
		IncludeTransactions: &lapiv2.TransactionFormat{
			EventFormat: &lapiv2.EventFormat{
				FiltersByParty: map[string]*lapiv2.Filters{
					c.cfg.OperatorParty: {
						Cumulative: []*lapiv2.CumulativeFilter{
							{
								IdentifierFilter: &lapiv2.CumulativeFilter_TemplateFilter{
									TemplateFilter: &lapiv2.TemplateFilter{
										TemplateId: &lapiv2.Identifier{
											PackageId:  c.corePackageID(),
											ModuleName: bridgeContractsModule,
											EntityName: "WithdrawalEvent",
										},
									},
								},
							},
						},
					},
				},
				Verbose: true,
			},
			TransactionShape: lapiv2.TransactionShape_TRANSACTION_SHAPE_ACS_DELTA,
		},
	}

	stream, err := c.ledger.Update().GetUpdates(authCtx, &lapiv2.GetUpdatesRequest{
		BeginExclusive: beginExclusive,
		UpdateFormat:   updateFormat,
	})
	if err != nil {
		return fmt.Errorf("start withdrawal stream: %w", err)
	}

	for {
		resp, recvErr := stream.Recv()
		if recvErr != nil {
			return recvErr
		}

		tx := resp.GetTransaction()
		if tx == nil {
			continue
		}

		for _, ev := range tx.Events {
			created := ev.GetCreated()
			if created == nil || created.TemplateId == nil {
				continue
			}

			tid := created.TemplateId
			if tid.ModuleName != bridgeContractsModule || tid.EntityName != "WithdrawalEvent" {
				continue
			}

			we := decodeWithdrawalEvent(created, tx.UpdateId)

			if we.Status != WithdrawalStatusPending {
				continue
			}

			select {
			case outCh <- we:
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		// Advance only once every event of the transaction is delivered, so a
		// reconnect mid-transaction replays it instead of skipping its rest.
		*lastOffset = strconv.FormatInt(tx.GetOffset(), 10)
	}
}

func parseOffset(offset string) (int64, error) {
	if offset == "" || offset == "BEGIN" {
		return 0, nil
	}
	n, err := strconv.ParseInt(offset, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid offset %q: %w", offset, err)
	}
	return n, nil
}

// isAuthError checks if the error is an authentication/authorization error that requires token refresh
func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	return st.Code() == codes.Unauthenticated || st.Code() == codes.PermissionDenied
}

func (c *Client) GetLatestLedgerOffset(ctx context.Context) (int64, error) {
	return c.ledger.GetLedgerEnd(ctx)
}

// corePackageID returns the bridge-core package ID for Bridge.Contracts templates
// (WithdrawalRequest, WithdrawalEvent). CorePackageID is validated as required at
// construction time, so this will never be empty in practice.
func (c *Client) corePackageID() string {
	return c.cfg.CorePackageID
}

func isAlreadyExistsError(err error) bool {
	if s, ok := status.FromError(err); ok {
		return s.Code() == codes.AlreadyExists
	}

	return false
}
