package vm

import (
	"math/big"
	"testing"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/core/rawdb"
	"github.com/PlatONnetwork/PlatON-Go/core/state"
)

func TestAccountingAuditMeasuresSystemContractWrite(t *testing.T) {
	db, err := state.New(common.Hash{}, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
	if err != nil {
		t.Fatal(err)
	}
	db.StartAccountingAudit(1)
	evm := &EVM{StateDB: db}
	from := common.HexToAddress("0x10")
	to := common.HexToAddress("0x20")
	system := common.HexToAddress("0x30")
	contract := NewContract(AccountRef(from), AccountRef(system), new(big.Int), 0)
	contract.CodeAddr = &system
	db.AddBalance(from, big.NewInt(10))

	evm.startLegacySystemContractAudit(contract, nil, true)()
	if got := db.AccountingAuditObservations(1); len(got) != 0 {
		t.Fatalf("no-op recorded: %+v", got)
	}
	snapshot := db.Snapshot()
	finish := evm.startLegacySystemContractAudit(contract, nil, true)
	db.SubBalance(from, big.NewInt(4))
	db.AddBalance(to, big.NewInt(4))
	finish()
	observations := db.AccountingAuditObservations(1)
	if len(observations) != 1 {
		t.Fatalf("observations: %+v", observations)
	}
	event := observations[0].Event
	if len(event.BalanceChanges) != 2 || event.BalanceChanges[0].Delta != "-4" || event.BalanceChanges[1].Delta != "4" {
		t.Fatalf("observed balances: %+v", event.BalanceChanges)
	}
	db.RevertToSnapshot(snapshot)
	if got := db.AccountingAuditObservations(1); len(got) != 0 {
		t.Fatalf("reverted write recorded: %+v", got)
	}
}

func TestAccountingAuditInheritsConstructorValueAndRetriesAfterRevert(t *testing.T) {
	db, err := state.New(common.Hash{}, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
	if err != nil {
		t.Fatal(err)
	}
	db.StartAccountingAudit(1)
	evm := &EVM{StateDB: db}
	address := AccountRef(common.Address{2})
	constructor := NewContract(AccountRef(common.Address{1}), address, big.NewInt(9), 0)
	constructor.callValueAudit = &constructorValueAudit{expected: big.NewInt(3)}
	child := NewContract(constructor, address, nil, 0).AsDelegate()
	grandchild := NewContract(child, address, nil, 0).AsDelegate()

	snapshot := db.Snapshot()
	evm.auditConstructorValue(grandchild)
	if got := db.AccountingAuditObservations(1); len(got) != 1 {
		t.Fatalf("delegated read should be recorded, got %+v", got)
	}
	db.RevertToSnapshot(snapshot)
	if got := db.AccountingAuditObservations(1); len(got) != 0 {
		t.Fatalf("reverted read was recorded: %+v", got)
	}

	evm.auditConstructorValue(child)
	evm.auditConstructorValue(constructor)
	evm.auditConstructorValue(grandchild)
	observations := db.AccountingAuditObservations(1)
	if len(observations) != 1 {
		t.Fatalf("reads sharing the constructor should produce one record, got %+v", observations)
	}
	event := observations[0].Event
	if event.Kind != "wasm_constructor_value_mismatch" || event.Amount != "9" ||
		event.ExpectedAmount != "3" || event.Contract != address.Address().Hex() {
		t.Fatalf("unexpected constructor value observation: %+v", event)
	}
}
