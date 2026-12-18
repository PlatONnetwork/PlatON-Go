// Copyright 2026 The PlatON Network Authors
// This file is part of the PlatON-Go library.

package vm

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/core/rawdb"
	"github.com/PlatONnetwork/PlatON-Go/core/snapshotdb"
	"github.com/PlatONnetwork/PlatON-Go/core/state"
	"github.com/PlatONnetwork/PlatON-Go/core/state/snapshot"
	"github.com/PlatONnetwork/PlatON-Go/core/types"
	"github.com/PlatONnetwork/PlatON-Go/crypto"
	"github.com/PlatONnetwork/PlatON-Go/params"
	"github.com/PlatONnetwork/PlatON-Go/x/gov"
	"github.com/PlatONnetwork/wagon/exec"
	"github.com/stretchr/testify/require"
)

func TestWasmMigrationWithSnapshotsAtHawking(t *testing.T) {
	input := deployData(t, "init", "./testdata/contract_hello.wasm")
	code, _, err := disassemblyDeployCode(input)
	require.NoError(t, err)

	config := &params.ChainConfig{
		GenesisVersion: params.FORKVERSION_1_5_0,
		HawkingBlock:   big.NewInt(10),
	}
	external, source := common.Address{1}, common.Address{2}
	key, value := []byte("migration-key"), bytes.Repeat([]byte{0x33}, 32)
	pendingKey := []byte("pending-key")
	for _, test := range []struct {
		name       string
		caller     common.Address
		extra      int64
		wantCredit int64
	}{
		{name: "zero value", caller: external, wantCredit: 2 * params.LAT},
		{name: "one LAT", caller: external, extra: params.LAT, wantCredit: 2 * params.LAT},
		{name: "source as payer", caller: source, extra: params.LAT, wantCredit: 2 * params.LAT},
	} {
		t.Run(test.name, func(t *testing.T) {
			disk := rawdb.NewMemoryDatabase()
			defer disk.Close()
			db := state.NewDatabase(disk)
			snaps, err := snapshot.New(snapshot.Config{CacheSize: 1}, disk, db.TrieDB(), types.EmptyRootHash)
			require.NoError(t, err)
			commit := func(s *state.StateDB) common.Hash {
				t.Helper()
				require.NoError(t, s.UpdateSnaps())
				root, err := s.Commit(true)
				require.NoError(t, err)
				require.NoError(t, db.TrieDB().Commit(root, false, false))
				return root
			}
			before, err := state.New(types.EmptyRootHash, db, snaps)
			require.NoError(t, err)
			before.SetBalance(external, big.NewInt(params.LAT))
			before.SetBalance(source, big.NewInt(2*params.LAT))
			before.SetNonce(source, 1)
			before.SetCode(source, code)
			before.SetState(source, key, value)

			statedb, err := state.New(commit(before), db, snaps)
			require.NoError(t, err)
			statedb.SetState(source, pendingKey, value)
			statedb.Finalise(true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			blockContext := BlockContext{
				Ctx:         ctx,
				BlockNumber: config.HawkingBlock,
				CanTransfer: func(db StateDB, from common.Address, amount *big.Int) bool {
					return db.GetBalance(from).Cmp(amount) >= 0
				},
				Transfer: func(db StateDB, from, to common.Address, amount *big.Int) {
					db.SubBalance(from, amount)
					db.AddBalance(to, amount)
				},
			}
			vmConfig := Config{WasmType: Wagon}
			evm := NewEVM(blockContext, TxContext{}, nil, statedb, config, vmConfig)
			rules := config.Rules(config.HawkingBlock)
			statedb.Prepare(rules, test.caller, common.Address{}, &source, nil, nil)
			machine := newTestVM(evm)
			machine.SetHostCtx(&VMContext{
				evm:      evm,
				contract: NewContract(AccountRef(test.caller), AccountRef(source), new(big.Int), 9_000_000),
				config:   vmConfig,
				gasTable: config.GasTable(config.HawkingBlock),
			})
			proc := exec.NewProcess(machine)
			const outputOffset, valueOffset, gasOffset, inputOffset = 0, 32, 64, 96
			valueBytes := big.NewInt(test.extra).FillBytes(make([]byte, 8))
			_, err = proc.WriteAt(valueBytes, valueOffset)
			require.NoError(t, err)
			_, err = proc.WriteAt(input, inputOffset)
			require.NoError(t, err)
			require.Zero(t, MigrateContract(proc, outputOffset, inputOffset, uint32(len(input)), valueOffset, 8, gasOffset, 8))

			var destination common.Address
			_, err = proc.ReadAt(destination[:], outputOffset)
			require.NoError(t, err)
			require.Equal(t, crypto.CreateAddress(source, 1), destination)
			after, err := state.New(commit(statedb), db, snaps)
			require.NoError(t, err)
			after.SetHawkingStorageMigration(rules.IsHawking)
			require.False(t, after.Exist(source))
			require.Equal(t, code, after.GetCode(destination))
			require.Equal(t, big.NewInt(3*params.LAT-test.wantCredit), after.GetBalance(external))
			require.Equal(t, big.NewInt(test.wantCredit), after.GetBalance(destination))
			require.Equal(t, value, after.GetState(destination, key))
			require.Equal(t, value, after.GetState(destination, pendingKey))
		})
	}
}

// Observe the caller and value passed to the constructor independently of the
// destination account balance. The constructor can also fail to exercise rollback.
type migrationConstructor struct {
	caller common.Address
	value  *big.Int
	err    error
}

func (*migrationConstructor) CanRun([]byte) bool { return true }

func (c *migrationConstructor) Run(contract *Contract, _ []byte, _ bool) ([]byte, error) {
	c.caller = contract.Caller()
	c.value = new(big.Int).Set(contract.Value())
	return nil, c.err
}

func TestWasmMigrationAccounting(t *testing.T) {
	const initial = 10
	const externalInitial = 20
	source, external := common.Address{1}, common.Address{2}
	unfunded := common.Address{3}
	destination := crypto.CreateAddress(source, 1)
	for _, test := range []struct {
		name                string
		caller              common.Address
		value               int64
		wantCredit          int64
		wantCaller          common.Address
		wantExternalBalance int64
		legacy              bool
		configFork          bool
		clone               bool
		delegate            bool
		insufficient        bool
		revert              bool
	}{
		{name: "historical replay self", legacy: true, caller: source, value: 3, wantCredit: 13, wantCaller: source, wantExternalBalance: externalInitial},
		{name: "historical replay external", legacy: true, caller: external, value: 3, wantCredit: 13, wantCaller: external, wantExternalBalance: externalInitial - 3},
		{name: "governance activation", caller: source, value: 3, wantCredit: initial, wantCaller: source, wantExternalBalance: externalInitial},
		{name: "configured activation", configFork: true, caller: source, value: 3, wantCredit: initial, wantCaller: source, wantExternalBalance: externalInitial},
		{name: "clone", clone: true, caller: source, value: initial, wantCredit: initial, wantCaller: source, wantExternalBalance: externalInitial},
		{name: "zero value", caller: source, wantCredit: initial, wantCaller: source, wantExternalBalance: externalInitial},
		{name: "external caller zero value", configFork: true, caller: external, wantCredit: initial, wantCaller: external, wantExternalBalance: externalInitial},
		{name: "clone external caller zero value", clone: true, caller: external, wantCredit: initial, wantCaller: external, wantExternalBalance: externalInitial},
		{name: "external caller not charged", caller: external, value: 3, wantCredit: initial, wantCaller: external, wantExternalBalance: externalInitial},
		{name: "clone external caller not charged", clone: true, caller: external, value: 3, wantCredit: initial, wantCaller: external, wantExternalBalance: externalInitial},
		{name: "unfunded caller", caller: unfunded, value: initial, wantCredit: initial, wantCaller: unfunded, wantExternalBalance: externalInitial},
		{name: "clone unfunded caller", clone: true, caller: unfunded, value: initial, wantCredit: initial, wantCaller: unfunded, wantExternalBalance: externalInitial},
		{name: "delegatecall external caller not charged", caller: external, delegate: true, value: 3, wantCredit: initial, wantCaller: source, wantExternalBalance: externalInitial},
		{name: "external caller checks source balance", caller: external, value: initial + 1, insufficient: true},
		{name: "clone external caller checks source balance", clone: true, caller: external, value: initial + 1, insufficient: true},
		{name: "insufficient balance", caller: source, value: initial + 1, insufficient: true},
		{name: "constructor revert", caller: source, value: 3, revert: true},
		{name: "constructor revert external caller", caller: external, value: 3, revert: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			disk := rawdb.NewMemoryDatabase()
			defer disk.Close()
			db, err := state.New(types.EmptyRootHash, state.NewDatabase(disk), nil)
			require.NoError(t, err)
			config := &params.ChainConfig{GenesisVersion: params.FORKVERSION_1_5_0}
			height := big.NewInt(10)
			snap := snapshotdb.Instance()
			governance := gov.NewGovDB(snap)
			require.NoError(t, governance.AddActiveVersion(config.GenesisVersion, 0, db))
			if test.configFork {
				config.HawkingBlock = height
			} else if !test.legacy {
				require.NoError(t, governance.AddActiveVersion(params.FORKVERSION_1_6_0, height.Uint64(), db))
			}
			db.SetNonce(source, 1)
			db.SetCode(source, []byte{1})
			db.SetBalance(source, big.NewInt(initial))
			db.SetBalance(external, big.NewInt(externalInitial))
			block := BlockContext{
				BlockNumber: height,
				CanTransfer: func(db StateDB, from common.Address, amount *big.Int) bool {
					return db.GetBalance(from).Cmp(amount) >= 0
				},
				Transfer: func(db StateDB, from, to common.Address, amount *big.Int) {
					if !test.legacy {
						require.True(t, db.GetBalance(from).Cmp(amount) >= 0, "overdrawn migration account")
					}
					db.SubBalance(from, amount)
					db.AddBalance(to, amount)
				},
			}
			evm := NewEVM(block, TxContext{}, snap, db, config, Config{WasmType: Wagon})
			constructor := new(migrationConstructor)
			if test.revert {
				constructor.err = ErrExecutionReverted
			}
			evm.interpreters = []Interpreter{constructor}
			machine := newTestVM(evm)
			machine.SetHostCtx(&VMContext{
				evm: evm,
				contract: func() *Contract {
					if test.delegate {
						parent := NewContract(AccountRef(test.caller), AccountRef(source), new(big.Int), 9_000_000)
						return NewContract(parent, AccountRef(source), nil, 9_000_000).AsDelegate()
					}
					return NewContract(AccountRef(test.caller), AccountRef(source), new(big.Int), 9_000_000)
				}(),
				gasTable: config.GasTable(height),
			})
			proc := exec.NewProcess(machine)
			const output, value, gas, input, old = 0, 32, 64, 96, 128
			_, err = proc.WriteAt([]byte{byte(test.value)}, value)
			require.NoError(t, err)
			migrate := func() int32 {
				if test.clone {
					_, err := proc.WriteAt(source.Bytes(), old)
					require.NoError(t, err)
					return MigrateCloneContract(proc, old, output, input, 0, value, 1, gas, 0)
				}
				return MigrateContract(proc, output, input, 1, value, 1, gas, 0)
			}
			if test.insufficient || test.revert {
				if test.revert {
					require.PanicsWithValue(t, ErrExecutionReverted, func() { migrate() })
				} else {
					require.Equal(t, int32(-1), migrate())
					require.Nil(t, constructor.value)
					require.Equal(t, uint64(1), db.GetNonce(source))
				}
				require.False(t, db.HasSuicided(source))
				require.False(t, db.Exist(destination))
				require.Equal(t, big.NewInt(initial), db.GetBalance(source))
				require.Equal(t, big.NewInt(externalInitial), db.GetBalance(external))
				return
			}
			require.Zero(t, migrate())
			require.True(t, db.HasSuicided(source))
			require.Zero(t, db.GetBalance(source).Sign())
			require.Equal(t, test.wantCaller, constructor.caller)
			require.Equal(t, big.NewInt(test.wantCredit), constructor.value)
			require.Equal(t, constructor.value, db.GetBalance(destination))
			require.Equal(t, big.NewInt(test.wantExternalBalance), db.GetBalance(external))
			require.Zero(t, db.GetBalance(unfunded).Sign())
			if !test.legacy {
				total := new(big.Int).Add(db.GetBalance(external), db.GetBalance(destination))
				require.Equal(t, big.NewInt(initial+externalInitial), total)
			}
		})
	}
}

func TestWasmMigrationBufferGas(t *testing.T) {
	for _, active := range []bool{false, true} {
		ctx := wasmTestContext(common.Address{1}, common.Address{2}, 100, active)
		ctx.evm.depth = int(params.CallCreateDepth) + 1
		machine := newTestVM(ctx.evm)
		machine.SetHostCtx(ctx)
		if status := MigrateContract(exec.NewProcess(machine), 0, 0, 3, 0, 5, 0, 7); status != -1 {
			t.Fatalf("unexpected migration status %d", status)
		}
		want := uint64(100) - ctx.gasTable.SLoad
		if active {
			want -= 3 + 5 + 7
		}
		if ctx.contract.Gas != want {
			t.Fatalf("Hawking=%t: remaining gas %d, want %d", active, ctx.contract.Gas, want)
		}
	}
}

func wasmTestContext(caller, self common.Address, gas uint64, hawking bool) *VMContext {
	contract := NewContract(AccountRef(caller), AccountRef(self), big.NewInt(0), gas)
	return &VMContext{
		evm:      &EVM{chainRules: params.Rules{IsHawking: hawking}},
		contract: contract,
	}
}

func TestWasmHawkingFromStateOncePerFrame(t *testing.T) {
	db, _ := state.New(common.Hash{}, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
	gdb := gov.NewGovDB(snapshotdb.Instance())
	if err := gdb.AddActiveVersion(params.FORKVERSION_1_5_0, 0, db); err != nil {
		t.Fatal(err)
	}
	evm := &EVM{StateDB: db, SnapshotDB: snapshotdb.Instance()}

	ctx := &VMContext{evm: evm}
	if wasmHawking(ctx) {
		t.Fatal("Hawking reported at 1.5.0")
	}
	if err := gdb.AddActiveVersion(params.FORKVERSION_1_6_0, 1, db); err != nil {
		t.Fatal(err)
	}
	if wasmHawking(ctx) {
		t.Fatal("frame result changed after its first lookup")
	}
	if !wasmHawking(&VMContext{evm: evm}) {
		t.Fatal("new frame did not see 1.6.0")
	}
}

func TestWasmDeployPayerHawking(t *testing.T) {
	caller := common.HexToAddress("0x11")
	self := common.HexToAddress("0x22")

	pre := wasmTestContext(caller, self, 1000, false)
	if got := wasmDeployPayer(pre); got != caller {
		t.Fatalf("pre-Hawking payer = %s, want caller %s", got.Hex(), caller.Hex())
	}

	post := wasmTestContext(caller, self, 1000, true)
	if got := wasmDeployPayer(post); got != self {
		t.Fatalf("Hawking payer = %s, want contract %s", got.Hex(), self.Hex())
	}
}

func TestWasmReadOnlyCallRejectedAfterHawking(t *testing.T) {
	ctx := wasmTestContext(common.HexToAddress("0x11"), common.HexToAddress("0x22"), 1000, true)
	ctx.readOnly = true
	defer func() {
		err, ok := recover().(error)
		if !ok || err != ErrWASMWriteProtection {
			t.Fatalf("recover = %v, want ErrWASMWriteProtection", err)
		}
	}()
	rejectWasmWriteInReadOnly(ctx)
	t.Fatal("expected panic")
}

func TestWasmReadOnlyCallAllowedBeforeHawking(t *testing.T) {
	ctx := wasmTestContext(common.HexToAddress("0x11"), common.HexToAddress("0x22"), 1000, false)
	ctx.readOnly = true
	rejectWasmWriteInReadOnly(ctx)
}

func TestLimitWasmBuffer(t *testing.T) {
	ctx := wasmTestContext(common.HexToAddress("0x11"), common.HexToAddress("0x22"), 100, true)
	defer func() {
		if recover() != ErrOutOfGas {
			t.Fatal("expected ErrOutOfGas")
		}
	}()
	limitWasmBuffer(ctx, 101)
	t.Fatal("expected panic")
}

func TestLimitWasmBufferPreHawking(t *testing.T) {
	ctx := wasmTestContext(common.HexToAddress("0x11"), common.HexToAddress("0x22"), 100, false)
	limitWasmBuffer(ctx, 1<<31)
}

func TestLimitWasmBufferCapsLinearMemory(t *testing.T) {
	ctx := wasmTestContext(common.HexToAddress("0x11"), common.HexToAddress("0x22"), uint64(memoryLimit)+10, true)
	defer func() {
		if recover() != ErrOutOfGas {
			t.Fatal("expected ErrOutOfGas")
		}
	}()
	limitWasmBuffer(ctx, uint32(memoryLimit)+1)
	t.Fatal("expected panic")
}
