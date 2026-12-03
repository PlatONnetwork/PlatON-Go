// Package hawkingaudit describes local accounting observations made during
// block execution. The observations are separate from consensus state.
package hawkingaudit

import (
	"math/big"

	"github.com/PlatONnetwork/PlatON-Go/common"
)

const ReportPath = "/opt/node/data/hawking_accounting_audit.jsonl"

const (
	Transaction = "transaction"
	BeginBlock  = "begin_block"
	EndBlock    = "end_block"
)

type Position struct {
	BlockNumber uint64      `json:"blockNumber"`
	BlockHash   common.Hash `json:"blockHash"`
	Phase       string      `json:"phase"`
	TxHash      string      `json:"txHash,omitempty"`
}

// Event records one committed accounting discrepancy. Amounts and signed
// balance deltas are base-10 strings in von.
type Event struct {
	Position
	ID              string          `json:"id"`
	Kind            string          `json:"kind"`
	Operation       string          `json:"operation,omitempty"`
	Method          uint16          `json:"method,omitempty"`
	ReadOnly        bool            `json:"readOnly,omitempty"`
	Account         string          `json:"account,omitempty"`
	Contract        string          `json:"contract,omitempty"`
	FrameAddress    string          `json:"frameAddress,omitempty"`
	From            string          `json:"from,omitempty"`
	To              string          `json:"to,omitempty"`
	ExpectedPayer   string          `json:"expectedPayer,omitempty"`
	Amount          string          `json:"amountVon,omitempty"`
	Discrepancy     string          `json:"discrepancyVon,omitempty"`
	Available       string          `json:"availableVon,omitempty"`
	ExpectedAmount  string          `json:"expectedVon,omitempty"`
	NodeAddress     string          `json:"nodeAddress,omitempty"`
	StakingBlock    uint64          `json:"stakingBlock,omitempty"`
	BalanceChanges  []BalanceChange `json:"balanceChanges,omitempty"`
	PriorSettlement *Position       `json:"priorSettlement,omitempty"`
}

type BalanceChange struct {
	Address common.Address `json:"address"`
	Delta   string         `json:"deltaVon"`
}

type RewardAction uint8

const (
	PayBenefit RewardAction = iota + 1
	AllocateToDelegators
	DiscardReward
)

// RewardUpdate describes a change to a candidate's epoch accumulator. A
// successful legacy benefit payout leaves the amount in that accumulator.
type RewardUpdate struct {
	Node         common.NodeAddress
	StakingBlock uint64
	Benefit      common.Address
	Action       RewardAction
	Operation    string
	Amount       *big.Int
	Available    string
	Paid         bool
	Clears       bool
}

type Observation struct {
	Event  Event
	Reward *RewardUpdate
	Phase  string
	TxHash common.Hash
	Once   *bool `json:"-"` // Shared by call frames and reverted with the observation.
}

type Recorder interface {
	AccountingAuditEnabled() bool
	RecordAccountingAudit(Observation)
}

func Enabled(state interface{}) bool {
	recorder, ok := state.(Recorder)
	return ok && recorder.AccountingAuditEnabled()
}

func Record(state interface{}, event Event) {
	if recorder, ok := state.(Recorder); ok {
		recorder.RecordAccountingAudit(Observation{Event: event})
	}
}

func RecordOnce(state interface{}, event Event, recorded *bool) {
	if recorder, ok := state.(Recorder); ok {
		recorder.RecordAccountingAudit(Observation{Event: event, Once: recorded})
	}
}

func RecordReward(state interface{}, reward RewardUpdate) {
	if recorder, ok := state.(Recorder); ok && recorder.AccountingAuditEnabled() && reward.Amount != nil && reward.Amount.Sign() > 0 {
		reward.Amount = new(big.Int).Set(reward.Amount)
		recorder.RecordAccountingAudit(Observation{Reward: &reward})
	}
}

// AtPhase separates system hooks from transactions, even if StateDB still
// holds the previous transaction's hash.
func AtPhase(state interface{}, phase string) func() {
	if recorder, ok := state.(interface{ SetAccountingAuditPhase(string) string }); ok {
		previous := recorder.SetAccountingAuditPhase(phase)
		return func() { recorder.SetAccountingAuditPhase(previous) }
	}
	return func() {}
}
