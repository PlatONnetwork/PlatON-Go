package state

import (
	"math/big"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/hawkingaudit"
	"github.com/PlatONnetwork/PlatON-Go/common/vm"
)

type accountingAudit struct {
	number       uint64
	phase        string
	observations []hawkingaudit.Observation
}

func (s *StateDB) StartAccountingAudit(number uint64) {
	s.accountingAudit = &accountingAudit{number: number, phase: hawkingaudit.Transaction}
}

func (s *StateDB) AccountingAuditEnabled() bool {
	return s.accountingAudit != nil
}

func (s *StateDB) SetAccountingAuditPhase(phase string) string {
	if s.accountingAudit == nil {
		return ""
	}
	previous := s.accountingAudit.phase
	s.accountingAudit.phase = phase
	return previous
}

func (s *StateDB) RecordAccountingAudit(observation hawkingaudit.Observation) {
	audit := s.accountingAudit
	once := observation.Once
	if audit == nil || (once != nil && *once) {
		return
	}
	if once != nil {
		*once = true
		observation.Once = nil
	}
	observation.Phase = audit.phase
	if audit.phase == hawkingaudit.Transaction {
		observation.TxHash = s.thash
	}
	audit.observations = append(audit.observations, observation)
	s.journal.append(accountingAuditChange{audit: audit, once: once})
}

func (s *StateDB) AccountingAuditObservations(number uint64) []hawkingaudit.Observation {
	if s.accountingAudit == nil || s.accountingAudit.number != number {
		return nil
	}
	return s.accountingAudit.observations
}

// AccountingAuditChanges returns the net balance changes and whether storage
// was written since mark. It is used for legacy system-contract calls only.
func (s *StateDB) AccountingAuditChanges(mark int) ([]hawkingaudit.BalanceChange, bool) {
	startBalances := make(map[common.Address]*big.Int)
	var addresses []common.Address
	var storageChanged bool
	for _, entry := range s.journal.entries[mark:] {
		switch change := entry.(type) {
		case balanceChange:
			address := *change.account
			if _, ok := startBalances[address]; !ok {
				startBalances[address] = change.prev
				addresses = append(addresses, address)
			}
		case storageChange:
			storageChanged = true
		}
	}
	var changes []hawkingaudit.BalanceChange
	for _, address := range addresses {
		delta := new(big.Int).Sub(s.GetBalance(address), startBalances[address])
		if delta.Sign() != 0 {
			changes = append(changes, hawkingaudit.BalanceChange{Address: address, Delta: delta.String()})
		}
	}
	return changes, storageChanged
}

func (s *StateDB) AccountingAuditMark() int { return s.journal.length() }

func (s *StateDB) auditSystemDebit(address common.Address, amount, balance *big.Int) {
	if s.accountingAudit == nil {
		return
	}
	switch address {
	case vm.RestrictingContractAddr, vm.StakingContractAddr, vm.RewardManagerPoolAddr, vm.DelegateRewardPoolAddr:
		if amount.Sign() > 0 && balance.Cmp(amount) < 0 {
			before := new(big.Int).Set(balance)
			if before.Sign() < 0 {
				before.SetInt64(0)
			}
			hawkingaudit.Record(s, hawkingaudit.Event{
				Kind:        "system_contract_balance_shortfall",
				Contract:    address.Hex(),
				From:        address.Hex(),
				Amount:      amount.String(),
				Available:   balance.String(),
				Discrepancy: new(big.Int).Sub(amount, before).String(),
			})
		}
	}
}

type accountingAuditChange struct {
	audit *accountingAudit
	once  *bool
}

func (ch accountingAuditChange) revert(*StateDB) {
	if ch.once != nil {
		*ch.once = false
	}
	audit := ch.audit
	audit.observations[len(audit.observations)-1] = hawkingaudit.Observation{}
	audit.observations = audit.observations[:len(audit.observations)-1]
}

func (accountingAuditChange) dirtied() *common.Address { return nil }
