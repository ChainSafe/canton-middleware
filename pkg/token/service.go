// SPDX-License-Identifier: Apache-2.0

package token

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apperr "github.com/chainsafe/canton-middleware/pkg/app/errors"
	canton "github.com/chainsafe/canton-middleware/pkg/cantonsdk/token"
	"github.com/chainsafe/canton-middleware/pkg/user"
)

// UserStore defines user persistence required by Service.
//
//go:generate mockery --name UserStore --output mocks --outpkg mocks --filename mock_user_store.go --with-expecter
type UserStore interface {
	GetUserByEVMAddress(ctx context.Context, evmAddress string) (*user.User, error)
	GetUserByCantonPartyID(ctx context.Context, partyID string) (*user.User, error)
}

// Provider defines token data provider.
//
//go:generate mockery --name Provider --output mocks --outpkg mocks --filename mock_provider.go --with-expecter
type Provider interface {
	GetTotalSupply(ctx context.Context, tokenSymbol string) (string, error)
	GetBalance(ctx context.Context, tokenSymbol, partyID string) (string, error)
}

//go:generate mockery --srcpkg github.com/chainsafe/canton-middleware/pkg/cantonsdk/token --name Token --output mocks --outpkg mocks --filename mock_canton_token.go --with-expecter

// ethRPCTransferValidity is the on-ledger transfer offer validity used for
// EVM JSON-RPC transfers. The ethrpc path has no request field to carry a
// per-call validity, so it defaults to one month.
const ethRPCTransferValidity = 30 * 24 * time.Hour

// Service provides token operations shared by API and EthRPC endpoints.
type Service struct {
	cfg          *Config
	provider     Provider
	userStore    UserStore
	cantonClient canton.Token
	logger       *zap.Logger
}

// Option configures a Service.
type Option func(*Service)

// WithLogger sets the logger. Without it the Service does not log.
func WithLogger(logger *zap.Logger) Option {
	return func(s *Service) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// NewTokenService creates a Service.
func NewTokenService(
	cfg *Config,
	provider Provider,
	userStore UserStore,
	cantonClient canton.Token,
	opts ...Option,
) *Service {
	s := &Service{
		cfg:          cfg,
		provider:     provider,
		userStore:    userStore,
		cantonClient: cantonClient,
		logger:       zap.NewNop(),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// GetSupportedTokens returns a cursor-paginated list of supported tokens sorted by address.
// cursor is the address of the last item from the previous page; empty string starts from the beginning.
func (s *Service) GetSupportedTokens(_ context.Context, cursor string, limit int) (*TokensPage, error) {
	addrs := make([]common.Address, 0, len(s.cfg.SupportedTokens))
	for addr := range s.cfg.SupportedTokens {
		addrs = append(addrs, addr)
	}
	sort.Slice(addrs, func(i, j int) bool {
		return addrs[i].Hex() < addrs[j].Hex()
	})

	start := 0
	if cursor != "" {
		found := false
		for i, addr := range addrs {
			if strings.EqualFold(addr.Hex(), cursor) {
				start = i + 1
				found = true
				break
			}
		}
		if !found {
			return nil, apperr.BadRequestError(nil, "invalid cursor")
		}
	}

	end := start + limit
	hasMore := end < len(addrs)
	if end > len(addrs) {
		end = len(addrs)
	}

	items := make([]TokenItem, 0, end-start)
	for _, addr := range addrs[start:end] {
		tok := s.cfg.SupportedTokens[addr]
		items = append(items, TokenItem{
			Address:  addr.Hex(),
			Name:     tok.Name,
			Symbol:   tok.Symbol,
			Decimals: tok.Decimals,
		})
	}

	var nextCursor string
	if hasMore && len(items) > 0 {
		nextCursor = items[len(items)-1].Address
	}
	return &TokensPage{Items: items, NextCursor: nextCursor, HasMore: hasMore}, nil
}

// ERC20 returns an ERC-20 view for the given contract address, or an error if
// the address is not a supported token contract.
func (s *Service) ERC20(address common.Address) (ERC20, error) {
	if _, err := s.cfg.getToken(address); err != nil {
		return nil, err
	}
	return NewERC20(address, s), nil
}

// Native returns the native token view.
func (s *Service) Native() Native {
	return NewNative(s)
}

// transfer executes a token transfer from one user to another using user-owned holdings.
// idempotencyKey is forwarded to Canton as the commandId for idempotent submission.
// Works for any CIP-56 whitelisted token.
func (s *Service) transfer(ctx context.Context, idempotencyKey string, contract, from, to common.Address, amount string) (string, error) {
	tkn, err := s.cfg.getToken(contract)
	if err != nil {
		return "", apperr.BadRequestError(err, fmt.Sprintf("token not supported: %s", contract.Hex()))
	}
	fromUser, err := s.userStore.GetUserByEVMAddress(ctx, from.Hex())
	if err != nil {
		return "", apperr.BadRequestError(fmt.Errorf("failed to get sender: %w", err), "failed to get sender")
	}
	toUser, err := s.userStore.GetUserByEVMAddress(ctx, to.Hex())
	if err != nil {
		return "", apperr.BadRequestError(fmt.Errorf("failed to get recipient: %w", err), "failed to get recipient")
	}

	updateID, err := s.cantonClient.TransferByFingerprint(ctx,
		idempotencyKey,
		fromUser.Fingerprint,
		toUser.Fingerprint,
		amount,
		tkn.Symbol,
		ethRPCTransferValidity,
	)
	if err != nil {
		if errors.Is(err, canton.ErrInsufficientBalance) {
			return "", apperr.BadRequestError(err, "insufficient balance")
		}
		// Canton can't translate the command (e.g. an amount finer than Numeric 10),
		// so resending it fails the same way. A client error stops the retries.
		if isPreprocessingFailure(err) {
			return "", apperr.BadRequestError(fmt.Errorf("canton rejected transfer: %w", err), "canton rejected transfer")
		}
		return "", apperr.DependencyError(fmt.Errorf("canton transfer failed: %w", err), "canton transfer failed")
	}

	return updateID, nil
}

// cantonPreprocessingFailed is Canton's error ID for a command whose arguments
// can't be translated into Daml values.
const cantonPreprocessingFailed = "COMMAND_PREPROCESSING_FAILED"

// isPreprocessingFailure reports whether err is Canton rejecting the command's
// arguments, which no retry can fix.
func isPreprocessingFailure(err error) bool {
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.InvalidArgument && strings.Contains(st.Message(), cantonPreprocessingFailed)
}

// getBalance returns the token balance for an EVM address.
func (s *Service) getBalance(ctx context.Context, contract, address common.Address) (string, error) {
	tkn, err := s.cfg.getToken(contract)
	if err != nil {
		return "0", err
	}

	usr, err := s.userStore.GetUserByEVMAddress(ctx, address.Hex())
	if err != nil {
		if errors.Is(err, user.ErrUserNotFound) {
			return "0", nil
		}
		return "0", fmt.Errorf("failed to get user: %w", err)
	}

	return s.provider.GetBalance(ctx, tkn.Symbol, usr.CantonPartyID)
}

// getTotalSupply returns the total supply for a specific token
func (s *Service) getTotalSupply(ctx context.Context, contract common.Address) (string, error) {
	if s.provider == nil {
		return "0", fmt.Errorf("token provider not configured")
	}

	tkn, err := s.cfg.getToken(contract)
	if err != nil {
		return "0", err
	}

	return s.provider.GetTotalSupply(ctx, tkn.Symbol)
}

// getTokenName returns the token name from config
func (s *Service) getTokenName(_ context.Context, contract common.Address) (string, error) {
	tkn, err := s.cfg.getToken(contract)
	if err != nil {
		return "", err
	}
	return tkn.Name, nil
}

// getTokenSymbol returns the token symbol from config
func (s *Service) getTokenSymbol(_ context.Context, contract common.Address) (string, error) {
	tkn, err := s.cfg.getToken(contract)
	if err != nil {
		return "", err
	}
	return tkn.Symbol, nil
}

// getTokenDecimals returns the token decimals from config
func (s *Service) getTokenDecimals(_ context.Context, contract common.Address) (int, error) {
	tkn, err := s.cfg.getToken(contract)
	if err != nil {
		return 0, err
	}
	return tkn.Decimals, nil
}
