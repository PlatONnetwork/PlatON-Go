package core

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/big"
	"time"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/hawkingaudit"
	cvm "github.com/PlatONnetwork/PlatON-Go/common/vm"
	"github.com/PlatONnetwork/PlatON-Go/core/rawdb"
	"github.com/PlatONnetwork/PlatON-Go/core/types"
	"github.com/PlatONnetwork/PlatON-Go/ethdb"
	"github.com/PlatONnetwork/PlatON-Go/log"
)

const (
	legacyAuditRewardPrefix = "hawking-accounting-v1/reward/"
	auditRewardPrefix       = "hawking-accounting-v1/reward-newest/"
	auditQueuePrefix        = "hawking-accounting-v1/pending/"
	auditRetryDelay         = 30 * time.Second
)

type accountingAudit struct {
	db     ethdb.Database
	report *hawkingaudit.Report
	wake   chan struct{}
}

func newAccountingAudit(db ethdb.Database, path string) *accountingAudit {
	return &accountingAudit{db: db, report: hawkingaudit.NewReport(path), wake: make(chan struct{}, 1)}
}

type rewardAuditKey struct {
	node         common.NodeAddress
	stakingBlock uint64
}

func (key rewardAuditKey) prefix(namespace string) []byte {
	prefix := append([]byte(namespace), key.node[:]...)
	return binary.BigEndian.AppendUint64(prefix, key.stakingBlock)
}

// A marker describes the portion of an accumulator already paid, or a
// failed payment still pending. Clearing the accumulator ends that history.
type rewardAuditMarker struct {
	Paid            string                 `json:",omitempty"`
	Payment         *hawkingaudit.Position `json:",omitempty"`
	Unpaid          string                 `json:",omitempty"`
	FailedPayment   *hawkingaudit.Position `json:",omitempty"`
	FailedRecipient string                 `json:",omitempty"`
	Available       string                 `json:",omitempty"`
}

func auditBlockKey(prefix []byte, number uint64, hash common.Hash) []byte {
	key := binary.BigEndian.AppendUint64(prefix, number)
	return append(key, hash[:]...)
}

func (a *accountingAudit) canonicalHash(number uint64) (common.Hash, error) {
	hash := rawdb.ReadCanonicalHash(a.db, number)
	if hash == (common.Hash{}) {
		return hash, fmt.Errorf("canonical hash unavailable at block %d", number)
	}
	return hash, nil
}

func (a *accountingAudit) previousReward(key rewardAuditKey, before uint64) (rewardAuditMarker, error) {
	var marker rewardAuditMarker
	if before == 0 {
		return marker, nil
	}
	prefix := key.prefix(auditRewardPrefix)
	if err := a.migrateRewardHistory(key.prefix(legacyAuditRewardPrefix), prefix); err != nil {
		return marker, err
	}
	// Complementing the height sorts newest first and lets the iterator seek
	// directly to the newest height that predates this observation.
	start := binary.BigEndian.AppendUint64(nil, ^(before - 1))
	iter := a.db.NewIterator(prefix, start)
	defer iter.Release()
	for iter.Next() {
		suffix := iter.Key()[len(prefix):]
		if len(suffix) != 8+common.HashLength {
			return marker, fmt.Errorf("invalid reward audit key")
		}
		height := ^binary.BigEndian.Uint64(suffix)
		canonical, err := a.canonicalHash(height)
		if err != nil {
			return marker, err
		}
		if canonical != common.BytesToHash(suffix[8:]) {
			continue
		}
		if err := json.Unmarshal(iter.Value(), &marker); err != nil {
			return marker, err
		}
		return marker, nil
	}
	return marker, iter.Error()
}

// migrateRewardHistory moves each marker with its original height and block
// hash so older databases can still recover the latest canonical settlement.
func (a *accountingAudit) migrateRewardHistory(legacy, prefix []byte) error {
	iter := a.db.NewIterator(legacy, nil)
	defer iter.Release()
	if !iter.Next() {
		return iter.Error()
	}
	batch := a.db.NewBatch()
	for {
		key := iter.Key()
		suffix := key[len(legacy):]
		if len(suffix) != 8+common.HashLength {
			return fmt.Errorf("invalid legacy reward audit key")
		}
		height := binary.BigEndian.Uint64(suffix)
		hash := common.BytesToHash(suffix[8:])
		if err := batch.Put(auditBlockKey(prefix, ^height, hash), iter.Value()); err != nil {
			return err
		}
		if err := batch.Delete(key); err != nil {
			return err
		}
		if batch.ValueSize() >= ethdb.IdealBatchSize {
			if err := batch.Write(); err != nil {
				return err
			}
			batch.Reset()
		}
		if !iter.Next() {
			break
		}
	}
	if err := iter.Error(); err != nil {
		return err
	}
	if batch.ValueSize() > 0 {
		return batch.Write()
	}
	return nil
}

func auditAmount(value string) *big.Int {
	amount, ok := new(big.Int).SetString(value, 10)
	if !ok {
		return new(big.Int)
	}
	return amount
}

func (marker rewardAuditMarker) observe(update *hawkingaudit.RewardUpdate, position hawkingaudit.Position) (rewardAuditMarker, hawkingaudit.Event) {
	paid := auditAmount(marker.Paid)
	if paid.Cmp(update.Amount) > 0 {
		paid.Set(update.Amount)
	}
	unpaid := new(big.Int).Sub(update.Amount, paid)
	event := hawkingaudit.Event{
		Position: position, Operation: update.Operation, Contract: cvm.DelegateRewardPoolAddr.Hex(),
		NodeAddress: update.Node.Hex(), StakingBlock: update.StakingBlock, Amount: update.Amount.String(),
	}
	switch update.Action {
	case hawkingaudit.PayBenefit:
		toPool := update.Benefit == cvm.DelegateRewardPoolAddr
		event.To = update.Benefit.Hex()
		if update.Paid {
			if !toPool && paid.Sign() > 0 {
				event.Kind = "delegate_reward_duplicate_payment"
				event.Discrepancy = paid.String()
				event.PriorSettlement = marker.Payment
				event.From = event.Contract
			}
			if !update.Clears {
				// A successful settlement also consumes the entitlement when
				// the beneficiary is the pool itself.
				marker = rewardAuditMarker{Paid: update.Amount.String(), Payment: &position}
			}
		} else if !toPool && unpaid.Sign() > 0 {
			if update.Clears {
				event.Kind = "delegate_reward_unpaid_and_cleared"
				event.Discrepancy = unpaid.String()
				event.Available = update.Available
			} else {
				marker.Unpaid = unpaid.String()
				marker.FailedPayment = &position
				marker.FailedRecipient = event.To
				marker.Available = update.Available
			}
		}
	case hawkingaudit.AllocateToDelegators:
		if paid.Sign() > 0 {
			event.Kind = "delegate_reward_duplicate_allocation"
			event.Discrepancy = paid.String()
			event.PriorSettlement = marker.Payment
		}
	case hawkingaudit.DiscardReward:
		if marker.FailedPayment != nil && unpaid.Sign() > 0 {
			if amount := auditAmount(marker.Unpaid); amount.Cmp(unpaid) < 0 {
				unpaid.Set(amount)
			}
			if unpaid.Sign() > 0 {
				event.Kind = "delegate_reward_unpaid_and_cleared"
				event.Discrepancy = unpaid.String()
				event.PriorSettlement = marker.FailedPayment
				event.To = marker.FailedRecipient
				event.Available = marker.Available
			}
		}
	}
	if update.Clears {
		marker = rewardAuditMarker{}
	}
	return marker, event
}

type pendingAuditBlock struct {
	Observations []hawkingaudit.Observation `json:"observations"`
}

// stage queues observations alongside the receipts. Their interpretation and
// export run after canonical insertion, outside the chain lock.
func (a *accountingAudit) stage(batch ethdb.Batch, block *types.Block, observations []hawkingaudit.Observation) error {
	data, err := json.Marshal(pendingAuditBlock{Observations: observations})
	if err != nil {
		return err
	}
	key := auditBlockKey([]byte(auditQueuePrefix), block.NumberU64(), block.Hash())
	return batch.Put(key, data)
}

func (a *accountingAudit) resolve(batch ethdb.Batch, number uint64, hash common.Hash, observations []hawkingaudit.Observation) ([]hawkingaudit.Event, error) {
	var events []hawkingaudit.Event
	type rewardState struct {
		before, after rewardAuditMarker
	}
	rewards := make(map[rewardAuditKey]rewardState)
	for index, observation := range observations {
		position := hawkingaudit.Position{BlockNumber: number, BlockHash: hash, Phase: observation.Phase}
		if observation.TxHash != (common.Hash{}) {
			position.TxHash = observation.TxHash.Hex()
		}
		event := observation.Event
		event.Position = position
		if update := observation.Reward; update != nil {
			key := rewardAuditKey{node: update.Node, stakingBlock: update.StakingBlock}
			current, ok := rewards[key]
			if !ok {
				previous, err := a.previousReward(key, number)
				if err != nil {
					return nil, err
				}
				current = rewardState{before: previous, after: previous}
			}
			current.after, event = current.after.observe(update, position)
			rewards[key] = current
		}
		if event.Kind != "" {
			event.ID = fmt.Sprintf("%s/%d/%s", hash.Hex(), index, event.Kind)
			events = append(events, event)
		}
	}
	for key, state := range rewards {
		if state.before == state.after {
			continue
		}
		data, err := json.Marshal(state.after)
		if err != nil {
			return nil, err
		}
		if err := batch.Put(auditBlockKey(key.prefix(auditRewardPrefix), ^number, hash), data); err != nil {
			return nil, err
		}
	}
	return events, nil
}

func (a *accountingAudit) notify() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// run serializes the audit in height order and retries even when no further
// blocks arrive. Delay retries after an error to avoid hammering the disk.
func (a *accountingAudit) run(quit <-chan struct{}, head func() uint64, retryDelay time.Duration) {
	for {
		future, err := a.flushPending(head(), quit)
		wake := (<-chan struct{})(a.wake)
		var retry *time.Timer
		var retryAt <-chan time.Time
		if future || err != nil {
			retry = time.NewTimer(retryDelay)
			retryAt = retry.C
		}
		if err != nil {
			log.Error("Failed to export Hawking accounting audit", "err", err)
			wake = nil
		}
		select {
		case <-quit:
			if retry != nil {
				retry.Stop()
			}
			return
		case <-wake:
		case <-retryAt:
		}
		if retry != nil {
			retry.Stop()
		}
	}
}

func (a *accountingAudit) flushPending(head uint64, quit <-chan struct{}) (future bool, err error) {
	prefix := []byte(auditQueuePrefix)
	iter := a.db.NewIterator(prefix, nil)
	defer iter.Release()
	for iter.Next() {
		select {
		case <-quit:
			return false, nil
		default:
		}
		key := iter.Key()
		suffix := key[len(prefix):]
		if len(suffix) != 8+common.HashLength {
			return false, fmt.Errorf("invalid accounting audit queue key")
		}
		number := binary.BigEndian.Uint64(suffix)
		if number > head {
			return true, nil
		}
		canonical, err := a.canonicalHash(number)
		if err != nil {
			return false, err
		}
		hash := common.BytesToHash(suffix[8:])
		if canonical == hash {
			if err := a.exportBlock(key, iter.Value(), number, hash); err != nil {
				return false, err
			}
		} else if err := a.db.Delete(key); err != nil {
			return false, err
		}
	}
	return false, iter.Error()
}

func (a *accountingAudit) exportBlock(key, data []byte, number uint64, hash common.Hash) error {
	var events []hawkingaudit.Event
	if len(data) != 0 && data[0] == '{' {
		var pending pendingAuditBlock
		if err := json.Unmarshal(data, &pending); err != nil {
			return err
		}
		batch := a.db.NewBatch()
		resolved, err := a.resolve(batch, number, hash, pending.Observations)
		if err != nil {
			return err
		}
		if len(resolved) == 0 {
			if err := batch.Delete(key); err != nil {
				return err
			}
			return batch.Write()
		}
		// Save reward markers and the computed events together, so a file
		// error or restart does not reclassify an already processed payment.
		encoded, err := json.Marshal(resolved)
		if err != nil {
			return err
		}
		if err := batch.Put(key, encoded); err != nil {
			return err
		}
		if err := batch.Write(); err != nil {
			return err
		}
		events = resolved
	} else if err := json.Unmarshal(data, &events); err != nil {
		// Existing queue entries already contain computed events.
		return err
	}
	if len(events) != 0 {
		if err := a.report.Append(events); err != nil {
			return err
		}
	}
	return a.db.Delete(key)
}
