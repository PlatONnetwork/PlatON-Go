package vm

import (
	"bytes"
	"math/big"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/hawkingaudit"
	"github.com/PlatONnetwork/PlatON-Go/rlp"
)

func (evm *EVM) auditReadOnlyTransfer(operation string, from, to common.Address, amount *big.Int) {
	if evm.auditReadOnly && amount.Sign() > 0 {
		hawkingaudit.Record(evm.StateDB, hawkingaudit.Event{
			Kind: "legacy_read_only_value_change", Operation: operation, ReadOnly: true,
			From: from.Hex(), To: to.Hex(), Amount: amount.String(),
		})
	}
}

// startLegacySystemContractAudit measures the changes made by a call in a
// context rejected under Hawking. The execution journal removes this event if
// this frame or a parent later reverts.
func (evm *EVM) startLegacySystemContractAudit(contract *Contract, input []byte, readOnly bool) func() {
	state, ok := evm.StateDB.(interface {
		hawkingaudit.Recorder
		AccountingAuditMark() int
		AccountingAuditChanges(int) ([]hawkingaudit.BalanceChange, bool)
	})
	if !ok || !state.AccountingAuditEnabled() {
		return nil
	}
	mark := state.AccountingAuditMark()
	snapshots, _ := evm.SnapshotDB.(interface{ AccountingAuditMark(common.Hash) int })
	var snapshotMark int
	if snapshots != nil {
		snapshotMark = snapshots.AccountingAuditMark(evm.Context.BlockHash)
	}
	return func() {
		changes, storageChanged := state.AccountingAuditChanges(mark)
		snapshotChanged := snapshots != nil && snapshots.AccountingAuditMark(evm.Context.BlockHash) > snapshotMark
		if len(changes) == 0 && !storageChanged && !snapshotChanged {
			return
		}
		var args [][]byte
		var fn uint16
		if err := rlp.Decode(bytes.NewReader(input), &args); err == nil && len(args) != 0 {
			_ = rlp.DecodeBytes(args[0], &fn)
		}
		hawkingaudit.Record(state, hawkingaudit.Event{
			Kind: "legacy_system_contract_write", Operation: "system_contract", Method: fn, ReadOnly: readOnly,
			Contract: contract.CodeAddr.Hex(), Account: contract.CallerAddress.Hex(), FrameAddress: contract.Address().Hex(),
			BalanceChanges: changes,
		})
	}
}

type constructorValueAudit struct {
	expected *big.Int
	recorded bool
}

func (evm *EVM) auditConstructorValue(contract *Contract) {
	audit := contract.callValueAudit
	if audit == nil || audit.recorded {
		return
	}
	hawkingaudit.RecordOnce(evm.StateDB, hawkingaudit.Event{
		Kind: "wasm_constructor_value_mismatch", Operation: "call_value",
		Contract: contract.Address().Hex(), Amount: contract.value.String(), ExpectedAmount: audit.expected.String(),
	}, &audit.recorded)
}
