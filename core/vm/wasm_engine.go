package vm

import (
	"context"
	"fmt"
	"hash/fnv"
	"runtime"
	"sync/atomic"

	"github.com/PlatONnetwork/wagon/exec"
	"github.com/PlatONnetwork/wagon/wasm"
	"github.com/pkg/errors"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/core/lru"
	"github.com/PlatONnetwork/PlatON-Go/crypto"
	"github.com/PlatONnetwork/PlatON-Go/log"
	"github.com/PlatONnetwork/PlatON-Go/params"
	"github.com/PlatONnetwork/PlatON-Go/rlp"
	"github.com/PlatONnetwork/PlatON-Go/x/gov"
)

const (
	callEntryName = "invoke"
	initFn        = "init"
)
const memoryLimit = 16 * 1024 * 1024

const (
	simulationWasmDepthLimit = 8
	simulationWasmStackLimit = 512 // Go stack frames, including Wagon's internal WASM calls.
	simulationWasmAllocLimit = 8 * memoryLimit
)

var simulationWasmExecutions = make(chan struct{}, 4)

type wasmSimulationBudget struct {
	remaining atomic.Uint64
	exceeded  atomic.Bool
}

type wasmSimulationBudgetKey struct{}

// WithWasmSimulationBudget shares the allocation allowance across the executions
// performed by one RPC, including gas estimation and access list retries.
func WithWasmSimulationBudget(ctx context.Context) context.Context {
	if ctx.Value(wasmSimulationBudgetKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, wasmSimulationBudgetKey{}, newWasmSimulationBudget())
}

func newWasmSimulationBudget() *wasmSimulationBudget {
	budget := new(wasmSimulationBudget)
	budget.remaining.Store(simulationWasmAllocLimit)
	return budget
}

func (budget *wasmSimulationBudget) charge(bytes uint64) {
	if budget.exceeded.Load() {
		panic(ErrWASMSimulationLimit)
	}
	for {
		remaining := budget.remaining.Load()
		if bytes > remaining {
			budget.exceeded.Store(true)
			budget.remaining.Store(0)
			panic(ErrWASMSimulationLimit)
		}
		if budget.remaining.CompareAndSwap(remaining, remaining-bytes) {
			return
		}
	}
}

type wasmSimulation struct {
	budget  *wasmSimulationBudget
	depth   int
	callers [simulationWasmStackLimit]uintptr
}

// WasmSimulationError reports an exhausted allocation budget even when an
// enclosing contract handles the failure of its WASM subcall.
func (evm *EVM) WasmSimulationError() error {
	if evm.wasmSimulation != nil && evm.wasmSimulation.budget.exceeded.Load() {
		return ErrWASMSimulationLimit
	}
	return nil
}

type wagonEngineCreator struct {
}

func (w *wagonEngineCreator) Create(evm *EVM, config Config, gasTable params.GasTable, contract *Contract) (wasmEngine, error) {
	return &wagonEngine{
		evm:      evm,
		config:   config,
		gasTable: gasTable,
		contract: contract,
	}, nil
}

type wasmEngine interface {
	Run(input []byte, readOnly bool) (ret []byte, err error)
}

type wagonEngine struct {
	evm        *EVM
	config     Config
	gasTable   params.GasTable
	vm         *exec.CompileVM
	contract   *Contract
	frameBytes uint64
}

func (engine *wagonEngine) EVM() *EVM {
	return engine.evm
}

func (engine *wagonEngine) Config() Config {
	return engine.config
}

func (engine *wagonEngine) StateDB() StateDB {
	return engine.evm.StateDB
}

func (engine *wagonEngine) Contract() *Contract {
	return engine.contract
}

func (engine *wagonEngine) Run(input []byte, readOnly bool) ([]byte, error) {
	ctx := engine.evm.Context.Ctx
	if ctx != nil && ctx.Err() != nil {
		return nil, ErrAbort
	}
	if engine.config.Simulation {
		end, err := engine.beginSimulation(ctx)
		if err != nil {
			return nil, err
		}
		defer end()
	}
	if engine.Contract().DeployContract { // deploy contract
		contractCode, calldata, err := disassemblyDeployCode(engine.Contract().Code)
		if nil != err {
			return nil, err
		}

		if err := validateFunc(calldata, engine.Contract().DeployContract); nil != err {
			return nil, err
		}
		engine.Contract().Code = contractCode
		input = calldata
	} else { // call contract
		if len(input) == 0 { // When calling, do nothing without input
			return nil, nil
		}
		if err := validateFunc(input, engine.Contract().DeployContract); nil != err {
			return nil, err
		}
	}

	module, entryIndex, moduleErr := engine.MakeModule(engine.Contract().DeployContract)
	if nil != moduleErr {
		return nil, moduleErr
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ErrAbort
	}
	if err := engine.prepare(module, input); nil != err {
		return nil, err
	}
	defer engine.vm.Close()

	if readOnly && !engine.isReadOnly() {
		engine.setReadOnly(true)
		defer func() { engine.setReadOnly(false) }()
	}

	//exec vm
	ret, err := engine.exec(entryIndex)
	if ctx != nil && ctx.Err() != nil {
		return nil, ErrAbort
	}
	if engine.Contract().DeployContract {
		return engine.Contract().Code, err
	}

	return ret, err
}

func (engine *wagonEngine) beginSimulation(ctx context.Context) (func(), error) {
	evm := engine.evm
	if ctx == nil {
		ctx = context.Background()
	}
	if evm.wasmSimulation == nil {
		budget, ok := ctx.Value(wasmSimulationBudgetKey{}).(*wasmSimulationBudget)
		if !ok {
			budget = newWasmSimulationBudget()
		}
		evm.wasmSimulation = &wasmSimulation{budget: budget}
	}
	sim := evm.wasmSimulation
	if err := evm.WasmSimulationError(); err != nil {
		return nil, err
	}
	if sim.depth == 0 {
		select {
		case simulationWasmExecutions <- struct{}{}:
		case <-ctx.Done():
			return nil, ErrAbort
		}
	}
	if sim.depth >= simulationWasmDepthLimit {
		return nil, ErrWASMSimulationLimit
	}
	sim.depth++
	return func() {
		sim.depth--
		if sim.depth == 0 {
			<-simulationWasmExecutions
		}
	}, nil
}

func (engine *wagonEngine) prepare(module *exec.CompiledModule, input []byte) error {
	sim := engine.evm.wasmSimulation
	if sim != nil {
		sim.budget.charge(engine.frameBytes)
	}
	vm, err := exec.NewVMWithCompiled(module, memoryLimit)
	if nil != err {
		return err
	}
	vm.RecoverPanic = false // NOTE: There is no need for wagon vm to handle err and panic and it will be handled by wagon engine.
	ctx := &VMContext{
		evm:      engine.EVM(),
		contract: engine.Contract(),
		config:   engine.Config(),
		gasTable: engine.gasTable,
		db:       engine.StateDB(),
		Input:    input, //set input bytes
		Log:      NewWasmLogger(engine.config, log.WasmRoot()),
	}
	vm.SetHostCtx(ctx)
	var done <-chan struct{}
	if request := engine.evm.Context.Ctx; request != nil {
		done = request.Done()
	}
	vm.SetUseGas(func(b byte) {
		// The gas hook runs on the execution goroutine. Closing the VM while
		// it executes would return live linear memory to the shared pool.
		select {
		case <-done:
			panic(ErrAbort)
		default:
		}
		if sim != nil && (b == Call || b == CallIndirect) {
			sim.budget.charge(engine.frameBytes)
			if runtime.Callers(0, sim.callers[:]) == len(sim.callers) {
				panic(ErrWASMSimulationLimit)
			}
		}
		gas := WasmGasCostTable[b]
		if !ctx.contract.UseGas(gas) {
			panic(ErrOutOfGas)
		}
	})
	engine.vm = vm
	return nil
}

func (engine *wagonEngine) exec(index int64) (ret []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			switch e := r.(type) {
			case error:
				ret, err = nil, e
			default:
				log.Error("Failed to exec wagon vm", "the undefined err", fmt.Sprintf("%v", e))
				ret, err = nil, ErrWASMUndefinedPanic
			}
		}
	}()

	_, err = engine.vm.ExecCode(index)
	if err != nil {
		return nil, errors.Wrap(err, "execute function code")
	}
	ctx := engine.vm.HostCtx().(*VMContext)

	switch {
	case ctx.Revert:
		return nil, ErrExecutionReverted
	case engine.vm.Abort():
		return nil, ErrAbort
	}
	return ctx.Output, nil
}

func (engine *wagonEngine) MakeModule(deploy bool) (*exec.CompiledModule, int64, error) {
	if deploy && !engine.config.Simulation {
		return engine.makeModuleWithDeploy()
	}
	return engine.makeModuleWithCall()
}

func (engine *wagonEngine) moduleCacheKey() (*lru.WasmLDBCache, common.Hash) {
	if engine.config.Simulation {
		return lru.SimulationWasmCache(), crypto.Keccak256Hash(engine.contract.Code)
	}
	if gov.HawkingActive(engine.evm.ChainConfig(), engine.evm.Context.BlockNumber, engine.evm.StateDB) {
		return lru.WasmCache(), crypto.Keccak256Hash(engine.contract.Code)
	}
	return lru.LegacyWasmCache(), common.BytesToHash(engine.contract.CodeAddr[:])
}

func validateFunc(input []byte, deploy bool) error {
	if deploy {
		return validateDeployFunc(input)
	} else {
		return validateCallFunc(input)
	}
}

func fnNameHashUint() uint64 {
	hash := fnv.New64()
	_, err := hash.Write([]byte(initFn))
	if nil != err {
		panic(err)
	}
	return hash.Sum64()
}

func validateDeployFunc(input []byte) error {
	funcName, _, err := decodeFuncAndParams(input)
	if nil != err {
		return err
	}
	if funcName != fnNameHashUint() {
		return errors.New("deploy contract must be call init func")
	}
	return nil
}

func validateCallFunc(input []byte) error {
	funcName, _, err := decodeFuncAndParams(input)
	if nil != err {
		return err
	}
	if funcName == fnNameHashUint() {
		return errors.New("init func can only be called when deploy contract")
	}
	return nil
}

func (engine *wagonEngine) makeModuleWithDeploy() (*exec.CompiledModule, int64, error) {
	module, err := engine.compileChainModule(true)
	if nil != err {
		return nil, 0, err
	}
	// Short circuit if the `invoke` function is not existing in the module
	entry, ok := module.RawModule.Export.Entries[callEntryName]
	if !ok {
		return nil, 0, errors.New("The skeleton of the contract is illegal")
	}
	index := int64(entry.Index)
	fidx := module.RawModule.Function.Types[int(index)]
	ftype := module.RawModule.Types.Entries[int(fidx)]

	if len(ftype.ParamTypes) > 0 || len(ftype.ReturnTypes) > 0 {
		return nil, 0, errors.New("function sig error")
	}

	cache, key := engine.moduleCacheKey()
	cache.Add(key, &lru.WasmModule{Module: module})
	return module, index, nil
}

func (engine *wagonEngine) makeModuleWithCall() (*exec.CompiledModule, int64, error) {
	code := engine.Contract().Code
	if engine.config.Simulation && len(code) > params.MaxCodeSize {
		return nil, 0, ErrMaxCodeSizeExceeded
	}
	cache, key := engine.moduleCacheKey()
	entry, cached := cache.Get(key)
	if !cached {
		var err error
		if engine.config.Simulation {
			entry, err = compileSimulationWasm(engine.evm.Context.Ctx, code)
		} else {
			entry = new(lru.WasmModule)
			entry.Module, err = engine.compileChainModule(false)
		}
		if err != nil {
			return nil, 0, err
		}
	}

	mod := entry.Module
	if mod.RawModule.Export == nil {
		return nil, 0, errors.New("missing WASM invoke export")
	}
	invoke, ok := mod.RawModule.Export.Entries[callEntryName]
	if !ok {
		return nil, 0, errors.New("The contract hadn't invoke fn")
	}
	if engine.config.Simulation && !cached {
		fn := mod.RawModule.GetFunction(int(invoke.Index))
		if invoke.Kind != wasm.ExternalFunction || fn == nil || fn.IsHost() ||
			len(fn.Sig.ParamTypes) != 0 || len(fn.Sig.ReturnTypes) != 0 {
			return nil, 0, errors.New("invalid WASM invoke export")
		}
	}
	if !cached {
		cache.Add(key, entry)
	}
	engine.frameBytes = entry.FrameBytes
	return mod, int64(invoke.Index), nil
}

func (engine *wagonEngine) compileChainModule(verify bool) (*exec.CompiledModule, error) {
	code := engine.Contract().Code
	if gov.HawkingActive(engine.evm.ChainConfig(), engine.evm.Context.BlockNumber, engine.evm.StateDB) {
		if len(code) > params.MaxCodeSize {
			return nil, ErrMaxCodeSizeExceeded
		}
		if err := checkWasmModuleResources(context.Background(), code); err != nil {
			return nil, err
		}
	}
	return ReadWasmModule(code, verify)
}

func (engine *wagonEngine) isReadOnly() bool {
	ctx := engine.vm.HostCtx().(*VMContext)
	return ctx.readOnly
}

func (engine *wagonEngine) setReadOnly(ro bool) {
	ctx := engine.vm.HostCtx().(*VMContext)
	ctx.readOnly = ro
	engine.vm.SetHostCtx(ctx)
}

// disassemblyDeployCode parses out the contract code and call data during wasm deployment.
// The composition of `code` is `magicNum|rlp([contractCode, rlp(init,args1, args2, ...)])`
func disassemblyDeployCode(code []byte) (contractCode []byte, calldata []byte, err error) {
	if len(code) == 0 {
		return nil, nil, errors.New("No contract code to be parsed")
	}

	// discard the magic number
	prefixMagic, code := BytesToInterpType(code[:InterpTypeLen]), code[InterpTypeLen:]

	var data [][]byte
	if err = rlp.DecodeBytes(code, &data); nil != err {
		return
	}

	if len(data) != 2 {
		return nil, nil, errors.New("No contract code to be parsed")
	}

	contractCode = data[0]
	calldata = data[1]
	codeMagic := BytesToInterpType(contractCode[:InterpTypeLen])
	// check magic on contract code
	if prefixMagic != codeMagic {
		return nil, nil, errors.New("No contract code to be parsed")
	}
	return
}
