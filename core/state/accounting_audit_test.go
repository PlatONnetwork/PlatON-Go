package state

import (
	"math/big"
	"testing"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/hawkingaudit"
	"github.com/PlatONnetwork/PlatON-Go/common/vm"
	"github.com/PlatONnetwork/PlatON-Go/core/rawdb"
)

func TestAccountingAuditRevertsAndPreservesPhase(t *testing.T) {
	state, err := New(common.Hash{}, NewDatabase(rawdb.NewMemoryDatabase()), nil)
	if err != nil {
		t.Fatal(err)
	}
	state.StartAccountingAudit(2)
	hash := common.HexToHash("0x123")
	state.SetTxContext(hash, 0)
	state.AddBalance(vm.RestrictingContractAddr, big.NewInt(5))
	snapshot := state.Snapshot()
	state.SubBalance(vm.RestrictingContractAddr, big.NewInt(8))
	if observations := state.AccountingAuditObservations(2); len(observations) != 1 ||
		observations[0].TxHash != hash || observations[0].Event.Discrepancy != "3" {
		t.Fatalf("unexpected shortfall observation: %+v", observations)
	}
	state.RevertToSnapshot(snapshot)
	if got := state.AccountingAuditObservations(2); len(got) != 0 {
		t.Fatalf("reverted observations: %+v", got)
	}

	func() {
		defer hawkingaudit.AtPhase(state, hawkingaudit.EndBlock)()
		hawkingaudit.Record(state, hawkingaudit.Event{Kind: "system_accounting"})
	}()
	hawkingaudit.Record(state, hawkingaudit.Event{Kind: "transaction_accounting"})
	state.Finalise(false)
	copied := state.Copy()
	observations := copied.AccountingAuditObservations(2)
	if len(observations) != 2 {
		t.Fatalf("copy's observations: %+v", observations)
	}
	if observations[0].Phase != hawkingaudit.EndBlock || observations[0].TxHash != (common.Hash{}) ||
		observations[1].Phase != hawkingaudit.Transaction || observations[1].TxHash != hash {
		t.Fatalf("incorrect execution context: %+v", observations)
	}
	if got := copied.AccountingAuditObservations(3); len(got) != 0 {
		t.Fatalf("observations from the previous block: %+v", got)
	}
}
