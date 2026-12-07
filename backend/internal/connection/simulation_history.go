package connection

import (
	"math/big"
	"regexp"
	"time"

	"sub-pool/backend/internal/estimation"
)

// Retained simulator snapshots are decoded for historical reads.
const simulationProtocol = "sub-pool-simulator-v1"

// SimulationProvenance survives replacement and keeps synthetic facts distinguishable from native facts.
type SimulationProvenance struct {
	Protocol    string `json:"protocol"`
	Environment string `json:"environment"`
	Epoch       string `json:"epoch"`
}

type SimulationCostInterval struct {
	StartAt      time.Time         `json:"start_at"`
	EndAt        time.Time         `json:"end_at"`
	StandardCost estimation.Amount `json:"standard_cost"`
	ActualCost   estimation.Amount `json:"actual_cost"`
	EntryCount   int               `json:"entry_count"`
}

type SimulationCostProof struct {
	SimulationProvenance
	SourceStart      time.Time                `json:"source_start"`
	ClosedThrough    time.Time                `json:"closed_through"`
	LedgerRevision   string                   `json:"ledger_revision"`
	PriceVersion     string                   `json:"price_version"`
	StandardRate     string                   `json:"standard_rate"`
	WalletMultiplier string                   `json:"wallet_multiplier"`
	BillingType      string                   `json:"billing_type"`
	PriceEffectiveAt time.Time                `json:"price_effective_at"`
	Intervals        []SimulationCostInterval `json:"intervals"`
}

var simulationMoney = regexp.MustCompile(`^(0|[1-9][0-9]{0,15})(\.[0-9]{1,8})?$`)

func simulationDecimal(text string) (*big.Rat, bool) {
	if !simulationMoney.MatchString(text) {
		return nil, false
	}
	return estimation.Decimal(text)
}

type simulationWalletScope struct {
	SimulationProvenance
	UserID           string    `json:"user_id"`
	Balance          string    `json:"balance"`
	FrozenBalance    string    `json:"frozen_balance"`
	WalletVersion    string    `json:"wallet_version"`
	LedgerRevision   string    `json:"ledger_revision"`
	ClosedThrough    time.Time `json:"closed_through"`
	Pending          string    `json:"pending_requests"`
	SourceAccountIDs []string  `json:"source_account_ids"`
	ScopeComplete    bool      `json:"scope_complete"`
	BillingType      string    `json:"billing_type"`
	LedgerClosed     bool      `json:"ledger_closed"`
}

type simulationWalletSourceProof struct {
	InputHash      string             `json:"input_hash"`
	StartAt        time.Time          `json:"start_at"`
	EndAt          time.Time          `json:"end_at"`
	ClosedThrough  time.Time          `json:"closed_through"`
	ExpiresAt      time.Time          `json:"expires_at"`
	LedgerRevision string             `json:"ledger_revision"`
	Consumed       *estimation.Amount `json:"consumed"`
	Spent          *estimation.Amount `json:"spent"`
	Remaining      *estimation.Amount `json:"remaining"`
	Reserve        *estimation.Amount `json:"reserve"`
}

type simulationWalletWriteRequest struct {
	SimulationProvenance
	OperationID            string    `json:"operation_id"`
	UserID                 string    `json:"user_id"`
	ExpectedWalletVersion  string    `json:"expected_wallet_version"`
	ExpectedLedgerRevision string    `json:"expected_ledger_revision"`
	ExpectedClosedThrough  time.Time `json:"expected_closed_through"`
	SourceAccountIDs       []string  `json:"source_account_ids"`
	Target                 string    `json:"target"`
	Quantum                string    `json:"quantum"`
}

type simulationWalletWriteIntent struct {
	Request        simulationWalletWriteRequest `json:"request"`
	Before         simulationWalletScope        `json:"before"`
	OriginalTarget estimation.Amount            `json:"original_target"`
	Remainder      estimation.Amount            `json:"remainder"`
}

type simulationWalletWriteProof struct {
	SimulationProvenance
	OperationID string                       `json:"operation_id"`
	UserID      string                       `json:"user_id"`
	RequestHash string                       `json:"request_hash"`
	Request     simulationWalletWriteRequest `json:"request"`
	State       string                       `json:"state"`
	Reason      string                       `json:"reason"`
	Before      simulationWalletScope        `json:"before"`
	After       simulationWalletScope        `json:"after"`
	OccurredAt  time.Time                    `json:"occurred_at"`
}
