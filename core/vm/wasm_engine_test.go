package vm

import (
	"bytes"
	"context"
	"hash/fnv"
	"math/big"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/PlatONnetwork/PlatON-Go/rlp"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/mock"
	"github.com/PlatONnetwork/PlatON-Go/core/lru"
	"github.com/PlatONnetwork/PlatON-Go/crypto"
	"github.com/PlatONnetwork/PlatON-Go/params"
	"github.com/PlatONnetwork/PlatON-Go/x/gov"
	"github.com/PlatONnetwork/wagon/wasm"
)

func TestWasmRun(t *testing.T) {
	// good deploy
	engine := &wagonEngine{
		evm: &EVM{Context: BlockContext{
			CanTransfer: func(db StateDB, addr common.Address, amount *big.Int) bool {
				return db.GetBalance(addr).Cmp(amount) >= 0
			},
			Transfer: func(db StateDB, sender, recipient common.Address, amount *big.Int) {
				db.SubBalance(sender, amount)
				db.AddBalance(recipient, amount)
			},
			Ctx: context.TODO(),
		},
			StateDB: &mock.MockStateDB{
				Balance: map[common.Address]*big.Int{
					addr1: big.NewInt(2000),
					addr2: big.NewInt(1000),
				},
				State:    map[common.Address]map[string][]byte{},
				Code:     map[common.Address][]byte{},
				CodeHash: map[common.Address][]byte{},
				Journal:  mock.NewJournal(),
			}},
		config: Config{WasmType: Wagon},
		contract: &Contract{
			self:           &AccountRef{1, 2, 3},
			Gas:            1000000,
			Code:           deployData(t, "init", "./testdata/contract_hello.wasm"),
			CodeAddr:       &addr2,
			CodeHash:       common.ZeroHash,
			DeployContract: true,
		},
	}
	ret, err := engine.Run(nil, false)
	assert.Nil(t, err)
	assert.NotNil(t, ret)

	engine.evm.StateDB.SetCode(addr2, ret)

	// good call
	buf := callData(t, "add_message")
	engine.contract.DeployContract = false
	ret, err = engine.Run(buf, false)
	assert.Nil(t, err)
	assert.NotNil(t, ret)

	// read Only call
	// good call
	engine.contract.DeployContract = false
	ret, err = engine.Run(buf, true)
	assert.NotNil(t, err)
	assert.Nil(t, ret)

	// bad call for validate funcName
	buf = callData(t, "init")
	engine.contract.DeployContract = false
	ret, err = engine.Run(buf, false)
	assert.NotNil(t, err)
	assert.Nil(t, ret)

	// bad call for empty input
	//buf = callData(t, "add_message")
	engine.contract.DeployContract = false
	ret, err = engine.Run(nil, false)
	assert.Nil(t, err)
	assert.Nil(t, ret)

	// bad deploy for validate funcName
	badEngine := &wagonEngine{
		evm: &EVM{Context: BlockContext{
			CanTransfer: func(db StateDB, addr common.Address, amount *big.Int) bool {
				return db.GetBalance(addr).Cmp(amount) >= 0
			},
			Transfer: func(db StateDB, sender, recipient common.Address, amount *big.Int) {
				db.SubBalance(sender, amount)
				db.AddBalance(recipient, amount)
			},
			Ctx: context.TODO(),
		},
			StateDB: &mock.MockStateDB{
				Balance: map[common.Address]*big.Int{
					addr1: big.NewInt(2000),
					addr2: big.NewInt(1000),
				},
				State:    map[common.Address]map[string][]byte{},
				Code:     map[common.Address][]byte{},
				CodeHash: map[common.Address][]byte{},
				Journal:  mock.NewJournal(),
			}},
		config: Config{WasmType: Wagon},
		contract: &Contract{
			self:           &AccountRef{1, 2, 3},
			Gas:            1000000,
			Code:           deployData(t, "bad", "./testdata/contract_hello.wasm"),
			CodeAddr:       &addr2,
			CodeHash:       common.ZeroHash,
			DeployContract: true,
		},
	}
	ret, err = badEngine.Run(nil, false)
	assert.NotNil(t, err)
	assert.Nil(t, ret)

	// bad deploy for bad rlp
	badEngine2 := &wagonEngine{
		evm: &EVM{Context: BlockContext{
			CanTransfer: func(db StateDB, addr common.Address, amount *big.Int) bool {
				return db.GetBalance(addr).Cmp(amount) >= 0
			},
			Transfer: func(db StateDB, sender, recipient common.Address, amount *big.Int) {
				db.SubBalance(sender, amount)
				db.AddBalance(recipient, amount)
			},
			Ctx: context.TODO(),
		},
			StateDB: &mock.MockStateDB{
				Balance: map[common.Address]*big.Int{
					addr1: big.NewInt(2000),
					addr2: big.NewInt(1000),
				},
				State:    map[common.Address]map[string][]byte{},
				Code:     map[common.Address][]byte{},
				CodeHash: map[common.Address][]byte{},
				Journal:  mock.NewJournal(),
			}},
		config: Config{WasmType: Wagon},
		contract: &Contract{
			self:           &AccountRef{1, 2, 3},
			Gas:            1000000,
			Code:           append(WasmInterp.Bytes(), []byte{1, 2, 3}...),
			CodeAddr:       &addr2,
			CodeHash:       common.ZeroHash,
			DeployContract: true,
		},
	}
	ret, err = badEngine2.Run(nil, false)
	assert.NotNil(t, err)
	assert.Nil(t, ret)

	// bad deploy for bad code
	badEngine3 := &wagonEngine{
		evm: &EVM{Context: BlockContext{
			CanTransfer: func(db StateDB, addr common.Address, amount *big.Int) bool {
				return db.GetBalance(addr).Cmp(amount) >= 0
			},
			Transfer: func(db StateDB, sender, recipient common.Address, amount *big.Int) {
				db.SubBalance(sender, amount)
				db.AddBalance(recipient, amount)
			},
			Ctx: context.TODO(),
		},
			StateDB: &mock.MockStateDB{
				Balance: map[common.Address]*big.Int{
					addr1: big.NewInt(2000),
					addr2: big.NewInt(1000),
				},
				State:    map[common.Address]map[string][]byte{},
				Code:     map[common.Address][]byte{},
				CodeHash: map[common.Address][]byte{},
				Journal:  mock.NewJournal(),
			}},
		config: Config{WasmType: Wagon},
		contract: &Contract{
			self:           &AccountRef{1, 2, 3},
			Gas:            1000000,
			Code:           deployData(t, "init", "./testdata/bad.wasm"),
			CodeAddr:       &addr2,
			CodeHash:       common.ZeroHash,
			DeployContract: true,
		},
	}
	ret, err = badEngine3.Run(nil, false)
	assert.NotNil(t, err)
	assert.Nil(t, ret)
}

func TestWasmChainModuleMemoryLimitAtHawking(t *testing.T) {
	encodeModule := func(pages uint32) []byte {
		t.Helper()
		var code bytes.Buffer
		sections := []wasm.Section{
			&wasm.SectionTypes{Entries: []wasm.FunctionSig{{Form: wasm.TypeFunc}}},
			&wasm.SectionFunctions{Types: []uint32{0}},
			&wasm.SectionMemories{Entries: []wasm.Memory{{Limits: wasm.ResizableLimits{Initial: pages}}}},
			&wasm.SectionExports{Entries: map[string]wasm.ExportEntry{callEntryName: {FieldStr: callEntryName, Kind: wasm.ExternalFunction}}},
			&wasm.SectionCode{Bodies: []wasm.FunctionBody{{}}},
		}
		require.NoError(t, wasm.EncodeModule(&code, &wasm.Module{Sections: sections}))
		return code.Bytes()
	}
	// One extra page is enough to check the rule without a large allocation.
	oversized := encodeModule(memoryLimit/(64*1024) + 1)
	statedb := mock.NewMockStateDB()
	governance := gov.NewGovDB(nil)
	require.NoError(t, governance.AddActiveVersion(params.FORKVERSION_1_5_0, 0, statedb))
	engine := &wagonEngine{
		evm: &EVM{
			Context:     BlockContext{BlockNumber: big.NewInt(9)},
			StateDB:     statedb,
			chainConfig: &params.ChainConfig{GenesisVersion: params.FORKVERSION_1_5_0},
		},
		contract: &Contract{Code: oversized, CodeAddr: &common.Address{0x9f}},
	}
	for _, deploy := range []bool{false, true} {
		_, _, err := engine.MakeModule(deploy)
		require.NoError(t, err)
	}
	engine.evm.Context.BlockNumber.SetInt64(10)
	require.NoError(t, governance.AddActiveVersion(params.FORKVERSION_1_6_0, 10, statedb))
	for _, deploy := range []bool{false, true} {
		_, _, err := engine.MakeModule(deploy)
		require.ErrorContains(t, err, "WASM initial memory exceeds")
	}
	cache, key := engine.moduleCacheKey()
	require.False(t, cache.Contains(key))

	engine.contract.Code = encodeModule(1)
	for _, deploy := range []bool{false, true} {
		_, _, err := engine.MakeModule(deploy)
		require.NoError(t, err)
	}
}

func TestWasmSimulationCacheAndCancellation(t *testing.T) {
	code, err := os.ReadFile("./testdata/contract_hello.wasm")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := &wagonEngine{
		evm:      &EVM{Context: BlockContext{BlockNumber: big.NewInt(5), Ctx: ctx}},
		contract: &Contract{Code: code, CodeAddr: &common.Address{0x9e}, Gas: 100000},
	}
	cache, key := engine.moduleCacheKey()
	require.Same(t, lru.LegacyWasmCache(), cache)
	require.Equal(t, common.BytesToHash(engine.contract.CodeAddr[:]), key)
	chainModule, _, err := engine.MakeModule(false)
	require.NoError(t, err)
	engine.evm.chainConfig = &params.ChainConfig{GenesisVersion: params.FORKVERSION_1_6_0}
	cache, key = engine.moduleCacheKey()
	require.Same(t, lru.WasmCache(), cache)
	require.Equal(t, crypto.Keccak256Hash(code), key)
	module, _, err := engine.MakeModule(false)
	require.NoError(t, err)
	require.NotSame(t, chainModule, module)
	engine.config.Simulation = true
	simulatedModule, index, err := engine.MakeModule(false)
	require.NoError(t, err)
	require.NotSame(t, chainModule, simulatedModule)
	require.NotSame(t, module, simulatedModule)
	cachedModule, _, err := engine.MakeModule(false)
	require.NoError(t, err)
	require.Same(t, simulatedModule, cachedModule)

	require.NoError(t, engine.prepare(simulatedModule, callData(t, "get_vector_size")))
	defer engine.vm.Close()
	cancel()
	_, err = engine.exec(index)
	require.ErrorIs(t, err, ErrAbort)
}

func TestWasmSimulationBudgetScope(t *testing.T) {
	ctx := WithWasmSimulationBudget(context.Background())
	require.Equal(t, ctx, WithWasmSimulationBudget(ctx))
	charge := func(engine *wagonEngine, ctx context.Context, bytes uint64) {
		t.Helper()
		end, err := engine.beginSimulation(ctx)
		require.NoError(t, err)
		defer end()
		engine.evm.wasmSimulation.budget.charge(bytes)
	}
	slots := len(simulationWasmExecutions)
	first := &wagonEngine{evm: new(EVM)}
	charge(first, ctx, 16)
	require.Equal(t, slots, len(simulationWasmExecutions))
	charge(first, ctx, 32)
	require.Equal(t, slots, len(simulationWasmExecutions))
	retry := &wagonEngine{evm: new(EVM)}
	charge(retry, ctx, 8)
	budget := retry.evm.wasmSimulation.budget
	require.Same(t, first.evm.wasmSimulation.budget, budget)
	require.Equal(t, uint64(simulationWasmAllocLimit-56), budget.remaining.Load())

	budget.remaining.Store(0)
	require.PanicsWithValue(t, ErrWASMSimulationLimit, func() { budget.charge(1) })
	require.ErrorIs(t, first.evm.WasmSimulationError(), ErrWASMSimulationLimit)
	other := &wagonEngine{evm: new(EVM)}
	charge(other, WithWasmSimulationBudget(context.Background()), 16)
	require.NoError(t, other.evm.WasmSimulationError())
	require.Equal(t, uint64(simulationWasmAllocLimit-16), other.evm.wasmSimulation.budget.remaining.Load())
}

func deployData(t *testing.T, funcName, filePath string) []byte {
	buf, err := os.ReadFile(filePath)
	assert.Nil(t, err)

	hash := fnv.New64()
	hash.Write([]byte(funcName))
	initUint64 := hash.Sum64()
	params := struct {
		FuncName uint64
	}{
		FuncName: initUint64,
	}

	bparams, err := rlp.EncodeToBytes(params)
	assert.Nil(t, err)

	arr := [][]byte{buf, bparams}
	barr, err := rlp.EncodeToBytes(arr)
	assert.Nil(t, err)

	interp := []byte{0x00, 0x61, 0x73, 0x6d}
	input := append(interp, barr...)
	return input
}

func callData(t *testing.T, funcName string) []byte {
	type M struct {
		Head string
	}

	type Message struct {
		M
		Body string
		End  string
	}

	hash := fnv.New64()
	hash.Write([]byte(funcName))
	funcUint64 := hash.Sum64()
	params := struct {
		FuncName uint64
		Msg      Message
	}{
		FuncName: funcUint64,
		Msg: Message{
			M: M{
				Head: "Gavin",
			},
			Body: "I am gavin",
			End:  "finished",
		},
	}

	bparams, err := rlp.EncodeToBytes(params)
	if nil != err {
		panic(err)
	}

	return bparams
}
