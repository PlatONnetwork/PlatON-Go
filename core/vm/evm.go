// Copyright 2014 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package vm

import (
	"context"
	"math/big"
	"sync/atomic"

	"github.com/PlatONnetwork/PlatON-Go/x/gov"

	"github.com/holiman/uint256"

	"github.com/PlatONnetwork/PlatON-Go/log"

	"github.com/PlatONnetwork/PlatON-Go/core/snapshotdb"
	"github.com/PlatONnetwork/PlatON-Go/core/types"

	"github.com/PlatONnetwork/PlatON-Go/x/plugin"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/hawkingaudit"
	"github.com/PlatONnetwork/PlatON-Go/crypto"
	"github.com/PlatONnetwork/PlatON-Go/params"
)

// emptyCodeHash is used by create to ensure deployment is disallowed to already
// deployed contract addresses (relevant after the account abstraction).
var emptyCodeHash = crypto.Keccak256Hash(nil)

const InvokedByTx = false
const InvokedByContract = true

type (
	// CanTransferFunc is the signature of a transfer guard function
	CanTransferFunc func(StateDB, common.Address, *big.Int) bool
	// TransferFunc is the signature of a transfer function
	TransferFunc func(StateDB, common.Address, common.Address, *big.Int)
	// GetHashFunc returns the n'th block hash in the blockchain
	// and is used by the BLOCKHASH EVM op code.
	GetHashFunc func(uint64) common.Hash

	// GetNonceFunc returns the n'th block Nonce in the blockchain
	// and is used by the VRF in EVM.
	GetNonceFunc func(uint64) []byte
)

// run runs the given contract and takes care of running precompiles with a fallback to the byte code interpreter.
func run(evm *EVM, contract *Contract, input []byte, readOnly bool) (output []byte, runErr error) {
	// CALL from a STATICCALL frame passes readOnly=false into Call. The parent
	// interpreter still has the static flag; after Hawking child precompiles and
	// WASM must see it. Before Hawking a nested WASM frame stays writable.
	if !readOnly {
		var inherited bool
		switch in := evm.interpreter.(type) {
		case *EVMInterpreter:
			inherited = in.readOnly
		case *WASMInterpreter:
			inherited = in.readOnly
		}
		readOnly = inherited && (evm.chainRules.IsHawking || gov.NewGov(evm.SnapshotDB).Gte160VersionState(evm.StateDB))
	}
	if contract.CodeAddr != nil {
		gov := gov.NewGov(evm.SnapshotDB)
		precompiles := PrecompiledContractsByzantium
		if gov.Gte150VersionState(evm.StateDB) {
			precompiles = PrecompiledContractsBerlin2
		} else if evm.chainRules.IsHubble {
			precompiles = PrecompiledContractsBerlin
		}

		if p := precompiles[*contract.CodeAddr]; p != nil {
			return RunPrecompiledContract(p, input, contract)
		}

		platONPrecompiledContracts := PlatONPrecompiledContracts
		if gov.Gte150VersionState(evm.StateDB) {
			platONPrecompiledContracts = PlatONPrecompiledContractsPauli
		} else if evm.chainRules.IsNewton {
			platONPrecompiledContracts = PlatONPrecompiledContractsNewton
		}

		if p := platONPrecompiledContracts[*contract.CodeAddr]; p != nil {
			hawking := evm.chainRules.IsHawking || gov.Gte160VersionState(evm.StateDB)
			// After Hawking (1.6.0): stateful PlatON system contracts authorize
			// mutations via Contract.CallerAddress. Reject DELEGATECALL/CALLCODE
			// deputy frames (Address != CodeAddr), and in read-only frames allow
			// only query methods, so confused-deputy theft and read-only writes
			// are closed while view wrappers keep working.
			// Pre-Hawking execution is unchanged for historical replay.
			if hawking {
				switch p.(type) {
				case *StakingContract, *RestrictingContract, *SlashingContract, *GovContract, *DelegateRewardContract, *validatorInnerContract:
					if *contract.CodeAddr != contract.Address() || (readOnly && !isPlatONQuery(p, input)) {
						return nil, ErrWriteProtection
					}
				}
			} else if hawkingaudit.Enabled(evm.StateDB) {
				switch p.(type) {
				case *StakingContract, *RestrictingContract, *SlashingContract, *DelegateRewardContract:
					static := readOnly || evm.auditReadOnly
					if (*contract.CodeAddr != contract.Address() || static) && !isPlatONQuery(p, input) {
						if finish := evm.startLegacySystemContractAudit(contract, input, static); finish != nil {
							defer func() {
								if runErr == nil {
									finish()
								}
							}()
						}
					}
				}
			}

			switch p.(type) {
			case *vrf:
				return RunPrecompiledContract(&vrf{Evm: evm}, input, contract)
			case *blsSignVerify:
				return RunPrecompiledContract(&blsSignVerify{Evm: evm}, input, contract)
			case *validatorInnerContract:
				vic := &validatorInnerContract{
					Contract: contract,
					Evm:      evm,
				}
				return RunPrecompiledContract(vic, input, contract)

			case *StakingContract:
				staking := &StakingContract{
					Plugin:   plugin.NewStakingPluginOnce(evm.SnapshotDB),
					Contract: contract,
					Evm:      evm,
				}
				return RunPlatONPrecompiledContract(staking, input, contract)
			case *RestrictingContract:
				restricting := &RestrictingContract{
					Plugin:   plugin.NewRestrictingPlugin(evm.SnapshotDB),
					Contract: contract,
					Evm:      evm,
				}
				return RunPlatONPrecompiledContract(restricting, input, contract)
			case *SlashingContract:
				slashing := &SlashingContract{
					Plugin:   plugin.NewSlashingPlugin(evm.SnapshotDB),
					Contract: contract,
					Evm:      evm,
				}
				return RunPlatONPrecompiledContract(slashing, input, contract)
			case *GovContract:
				govContract := &GovContract{
					Plugin:   plugin.NewGovPlugin(evm.SnapshotDB),
					Gov:      gov,
					Contract: contract,
					Evm:      evm,
				}
				return RunPlatONPrecompiledContract(govContract, input, contract)
			case *DelegateRewardContract:
				skt := plugin.NewStakingPluginOnce(evm.SnapshotDB)
				delegateRewardContract := &DelegateRewardContract{
					Plugin:    plugin.NewRewardMgrPlugin(evm.SnapshotDB, skt),
					stkPlugin: skt,
					Contract:  contract,
					Evm:       evm,
				}
				return RunPlatONPrecompiledContract(delegateRewardContract, input, contract)
			}
		}
	}
	// Don't bother with the execution if there's no code.
	if len(contract.Code) == 0 {
		return nil, nil
	}

	for _, interpreter := range evm.interpreters {
		if interpreter.CanRun(contract.Code) {
			if evm.interpreter != interpreter {
				// Ensure that the interpreter pointer is set back
				// to its current value upon return.
				defer func(i Interpreter) {
					evm.interpreter = i
				}(evm.interpreter)
				evm.interpreter = interpreter
			}
			return interpreter.Run(contract, input, readOnly)
		}
	}
	return nil, ErrNoCompatibleInterpreter
}

// BlockContext provides the EVM with auxiliary information. Once provided
// it shouldn't be modified.
type BlockContext struct {
	// CanTransfer returns whether the account contains
	// sufficient ether to transfer the value
	CanTransfer CanTransferFunc
	// Transfer transfers ether from one account to the other
	Transfer TransferFunc
	// GetHash returns the hash corresponding to n
	GetHash GetHashFunc

	GetNonce GetNonceFunc

	// Block information
	Coinbase    common.Address // Provides information for COINBASE
	GasLimit    uint64         // Provides information for GASLIMIT
	BlockNumber *big.Int       // Provides information for NUMBER
	Time        uint64         // Provides information for TIME
	Difficulty  *big.Int       // Provides information for DIFFICULTY  (This one must not be deleted, otherwise the solidity contract will be failed)
	Nonce       types.BlockNonce
	BaseFee     *big.Int     // Provides information for BASEFEE
	Random      *common.Hash // Provides information for PREVRANDAO

	BlockHash  common.Hash // Only, the value will be available after the current block has been sealed.
	ParentHash common.Hash

	Ctx context.Context
}

// TxContext provides the EVM with information about a transaction.
// All fields can change between transactions.
type TxContext struct {
	// Message information
	Origin   common.Address // Provides information for ORIGIN
	GasPrice *big.Int       // Provides information for GASPRICE
}

// EVM is the Ethereum Virtual Machine base object and provides
// the necessary tools to run a contract on the given state with
// the provided context. It should be noted that any error
// generated through any of the calls should be considered a
// revert-state-and-consume-all-gas operation, no checks on
// specific errors should ever be performed. The interpreter makes
// sure that any errors generated are to be considered faulty code.
//
// The EVM should never be reused and is not thread safe.
type EVM struct {
	// Context provides auxiliary blockchain related information
	Context BlockContext
	TxContext
	// StateDB gives access to the underlying state
	StateDB StateDB

	SnapshotDB snapshotdb.DB
	// Depth is the current call stack
	depth int
	// Tracks the full static subtree for auditing legacy execution.
	auditReadOnly bool

	// chainConfig contains information about the current chain
	chainConfig *params.ChainConfig
	// chain rules contains the chain rules for the current epoch
	chainRules params.Rules
	// virtual machine configuration options used to initialise the
	// evm.
	Config Config
	// global (to this context) ethereum virtual machine
	// used throughout the execution of the tx.
	interpreters []Interpreter
	interpreter  Interpreter
	// abort is used to abort the EVM calling operations
	// NOTE: must be set atomically
	abort int32
	// callGasTemp holds the gas available for the current call. This is needed because the
	// available gas is calculated in gasCall* according to the 63/64 rule and later
	// applied in opCall*.
	callGasTemp    uint64
	wasmSimulation *wasmSimulation
}

// NewEVM returns a new EVM. The returned EVM is not thread safe and should
// only ever be used *once*.
func NewEVM(blockCtx BlockContext, txCtx TxContext, snapshotDB snapshotdb.DB, statedb StateDB, chainConfig *params.ChainConfig, config Config) *EVM {
	evm := &EVM{
		Context:      blockCtx,
		TxContext:    txCtx,
		SnapshotDB:   snapshotDB,
		StateDB:      statedb,
		Config:       config,
		chainConfig:  chainConfig,
		chainRules:   chainConfig.Rules(blockCtx.BlockNumber),
		interpreters: make([]Interpreter, 0, 1),
	}
	evm.interpreters = append(evm.interpreters, NewEVMInterpreter(evm))
	evm.interpreters = append(evm.interpreters, NewWASMInterpreter(evm, config))
	evm.interpreter = evm.interpreters[0]

	return evm
}

// Reset resets the EVM with a new transaction context.Reset
// This is not threadsafe and should only be done very cautiously.
func (evm *EVM) Reset(txCtx TxContext, statedb StateDB) {
	evm.TxContext = txCtx
	evm.StateDB = statedb
	evm.wasmSimulation = nil
}

func (evm *EVM) RevertToDBSnapshot(snapshotDBID, stateDBID int) {
	if evm.SnapshotDB != nil && evm.StateDB.TxHash() != common.ZeroHash {
		evm.SnapshotDB.RevertToSnapshot(evm.Context.BlockHash, snapshotDBID)
	}
	evm.StateDB.RevertToSnapshot(stateDBID)
}

func (evm *EVM) DBSnapshot() (snapshotID int, StateDBID int) {
	if evm.SnapshotDB != nil {
		if evm.StateDB.TxHash() == common.ZeroHash {
			return 0, evm.StateDB.Snapshot()
		}
		return evm.SnapshotDB.Snapshot(evm.Context.BlockHash), evm.StateDB.Snapshot()
	}
	return 0, evm.StateDB.Snapshot()
}

// Cancel cancels any running EVM operation. This may be called concurrently and
// it's safe to be called multiple times.
func (evm *EVM) Cancel() {
	atomic.StoreInt32(&evm.abort, 1)
}

// Cancelled returns true if Cancel has been called
func (evm *EVM) Cancelled() bool {
	return atomic.LoadInt32(&evm.abort) == 1
}

// Interpreter returns the current interpreter
func (evm *EVM) Interpreter() Interpreter {
	return evm.interpreter
}

// SetBlockContext updates the block context of the EVM.
func (evm *EVM) SetBlockContext(blockCtx BlockContext) {
	evm.Context = blockCtx
	num := blockCtx.BlockNumber
	evm.chainRules = evm.chainConfig.Rules(num)
}

// Call executes the contract associated with the addr with the given input as
// parameters. It also handles any necessary value transfer required and takes
// the necessary steps to create accounts and reverses the state in case of an
// execution error or failed value transfer.
func (evm *EVM) Call(invokedByContract bool, caller ContractRef, addr common.Address, input []byte, gas uint64, value *big.Int) (ret []byte, leftOverGas uint64, err error) {
	// Fail if we're trying to execute above the call depth limit
	if evm.depth > int(params.CallCreateDepth) {
		return nil, gas, ErrDepth
	}
	// Fail if we're trying to transfer more than the available balance
	if value.Sign() != 0 && !evm.Context.CanTransfer(evm.StateDB, caller.Address(), value) {
		return nil, gas, ErrInsufficientBalance
	}

	var (
		to                                        = AccountRef(addr)
		snapshotForSnapshotDB, snapshotForStateDB = evm.DBSnapshot()
	)
	if !evm.StateDB.Exist(addr) {
		precompiles := PrecompiledContractsByzantium
		gte150 := gov.NewGov(evm.SnapshotDB).Gte150VersionState(evm.StateDB)
		if gte150 {
			precompiles = PrecompiledContractsBerlin2
		} else if evm.chainRules.IsHubble {
			precompiles = PrecompiledContractsBerlin
		}
		if precompiles[addr] == nil && !IsPlatONPrecompiledContract(addr, evm.chainConfig.Rules(evm.Context.BlockNumber), gte150) && value.Sign() == 0 {
			// Calling a non existing account, don't do anything, but ping the tracer
			if evm.Config.Debug {
				if evm.depth == 0 {
					evm.Config.Tracer.CaptureStart(evm, caller.Address(), addr, false, input, gas, value)
					evm.Config.Tracer.CaptureEnd(ret, 0, nil)
				} else {
					evm.Config.Tracer.CaptureEnter(CALL, caller.Address(), addr, input, gas, value)
					evm.Config.Tracer.CaptureExit(ret, 0, nil)
				}
			}
			return nil, gas, nil
		}
		evm.StateDB.CreateAccount(addr)
	}
	evm.Context.Transfer(evm.StateDB, caller.Address(), to.Address(), value)
	if evm.auditReadOnly && caller.Address() != addr {
		evm.auditReadOnlyTransfer("call", caller.Address(), addr, value)
	}

	// Initialise a new contract and set the code that is to be used by the EVM.
	// The contract is a scoped environment for this execution context only.
	contract := NewContract(caller, to, value, gas)
	contract.SetCallCode(&addr, evm.StateDB.GetCodeHash(addr), evm.StateDB.GetCode(addr))

	// Capture the tracer start/end events in debug mode
	if evm.Config.Debug {
		if evm.depth == 0 {
			evm.Config.Tracer.CaptureStart(evm, caller.Address(), addr, false, input, gas, value)
			defer func(startGas uint64) { // Lazy evaluation of the parameters
				evm.Config.Tracer.CaptureEnd(ret, startGas-gas, err)
			}(gas)
		} else {
			// Handle tracer events for entering and exiting a call frame
			evm.Config.Tracer.CaptureEnter(CALL, caller.Address(), addr, input, gas, value)
			defer func(startGas uint64) {
				evm.Config.Tracer.CaptureExit(ret, startGas-gas, err)
			}(gas)
		}
	}

	ret, err = run(evm, contract, input, false)
	gas = contract.Gas

	// When an error was returned by the EVM or when setting the creation code
	// above we revert to the snapshot and consume any gas remaining. Additionally
	// when we're in homestead this also counts for code storage gas errors.
	if err != nil {
		evm.RevertToDBSnapshot(snapshotForSnapshotDB, snapshotForStateDB)
		if err != ErrExecutionReverted {
			contract.UseGas(contract.Gas)
		}
	}

	//stats: 收集隐含交易
	// Call修改的是被调用者的storage
	log.Info("to check if called by contract", "invokedByContract", invokedByContract)
	if invokedByContract {
		if value.Sign() > 0 {
			//stats: 收集隐含的转账交易
			log.Info("collect embed transfer tx in Call()", "blockNumber", evm.Context.BlockNumber.Uint64(), "txHash", evm.StateDB.TxHash(), "caller", caller.Address().Bech32(), "to", to.Address().Bech32(), "amount", value, "&value", &value)
			common.CollectEmbedTransferTx(evm.Context.BlockNumber.Uint64(), evm.StateDB.TxHash(), caller.Address(), to.Address(), value)
		}
		if contract.CodeAddr != nil {
			//codeAddr就是to.Address,参考to和setCodeAddress
			//stats: 收集隐含内置合约交易（PPOS交易）
			if p := PlatONPrecompiledContracts[*contract.CodeAddr]; p != nil {
				log.Info("collect embed PlantON precompiled contract tx in Call()", "blockNumber", evm.Context.BlockNumber.Uint64(), "txHash", evm.StateDB.TxHash(), "caller", caller.Address().Bech32(), "to", contract.CodeAddr.Bech32())
				common.CollectEmbedContractTx(evm.Context.BlockNumber.Uint64(), evm.StateDB.TxHash(), caller.Address(), to.Address(), input)
			}
		}
	}

	return ret, contract.Gas, err
}

// CallCode executes the contract associated with the addr with the given input
// as parameters. It also handles any necessary value transfer required and takes
// the necessary steps to create accounts and reverses the state in case of an
// execution error or failed value transfer.
//
// CallCode differs from Call in the sense that it executes the given address'
// code with the caller as context.
func (evm *EVM) CallCode(caller ContractRef, addr common.Address, input []byte, gas uint64, value *big.Int) (ret []byte, leftOverGas uint64, err error) {
	// Fail if we're trying to execute above the call depth limit
	if evm.depth > int(params.CallCreateDepth) {
		return nil, gas, ErrDepth
	}
	// Fail if we're trying to transfer more than the available balance
	// Note although it's noop to transfer X ether to caller itself. But
	// if caller doesn't have enough balance, it would be an error to allow
	// over-charging itself. So the check here is necessary.
	if !evm.Context.CanTransfer(evm.StateDB, caller.Address(), value) {
		return nil, gas, ErrInsufficientBalance
	}

	var (
		snapshotForSnapshotDB, snapshotForStateDB = evm.DBSnapshot()
		to                                        = AccountRef(caller.Address())
	)
	// initialise a new contract and set the code that is to be used by the
	// EVM. The contract is a scoped environment for this execution context
	// only.
	contract := NewContract(caller, to, value, gas)
	contract.SetCallCode(&addr, evm.StateDB.GetCodeHash(addr), evm.StateDB.GetCode(addr))

	// Invoke tracer hooks that signal entering/exiting a call frame
	if evm.Config.Debug {
		evm.Config.Tracer.CaptureEnter(CALLCODE, caller.Address(), addr, input, gas, value)
		defer func(startGas uint64) {
			evm.Config.Tracer.CaptureExit(ret, startGas-gas, err)
		}(gas)
	}

	ret, err = run(evm, contract, input, false)
	if err != nil {
		evm.RevertToDBSnapshot(snapshotForSnapshotDB, snapshotForStateDB)
		if err != ErrExecutionReverted {
			contract.UseGas(contract.Gas)
		}
	}
	//stats: 收集隐含交易。
	//CallCode，肯定是合约内部调用的。
	//CallCode的msg.sender，不会一直使用原始调用者的地址。CallCode修改的是调用者的storage修改的是调用者的storage。
	if contract.CodeAddr != nil {
		if p := PlatONPrecompiledContracts[*contract.CodeAddr]; p != nil {
			log.Info("collect embed PlantON precompiled contract tx in CallCode()", "blockNumber", evm.Context.BlockNumber.Uint64(), "from", caller.Address().Bech32(), "to", to.Address().Bech32())
			common.CollectEmbedContractTx(evm.Context.BlockNumber.Uint64(), evm.StateDB.TxHash(), caller.Address(), to.Address(), input)
		}
	}
	return ret, contract.Gas, err
}

// DelegateCall executes the contract associated with the addr with the given input
// as parameters. It reverses the state in case of an execution error.
//
// DelegateCall differs from CallCode in the sense that it executes the given address'
// code with the caller as context and the caller is set to the caller of the caller.
func (evm *EVM) DelegateCall(caller ContractRef, addr common.Address, input []byte, gas uint64) (ret []byte, leftOverGas uint64, err error) {
	// Fail if we're trying to execute above the call depth limit
	if evm.depth > int(params.CallCreateDepth) {
		return nil, gas, ErrDepth
	}

	var (
		snapshotForSnapshotDB, snapshotForStateDB = evm.DBSnapshot()
		to                                        = AccountRef(caller.Address())
	)

	// Initialise a new contract and make initialise the delegate values
	contract := NewContract(caller, to, nil, gas).AsDelegate()
	contract.SetCallCode(&addr, evm.StateDB.GetCodeHash(addr), evm.StateDB.GetCode(addr))

	// Invoke tracer hooks that signal entering/exiting a call frame
	if evm.Config.Debug {
		// NOTE: caller must, at all times be a contract. It should never happen
		// that caller is something other than a Contract.
		parent := caller.(*Contract)
		// DELEGATECALL inherits value from parent call
		evm.Config.Tracer.CaptureEnter(DELEGATECALL, caller.Address(), addr, input, gas, parent.value)
		defer func(startGas uint64) {
			evm.Config.Tracer.CaptureExit(ret, startGas-gas, err)
		}(gas)
	}

	ret, err = run(evm, contract, input, false)
	if err != nil {
		evm.RevertToDBSnapshot(snapshotForSnapshotDB, snapshotForStateDB)
		if err != ErrExecutionReverted {
			contract.UseGas(contract.Gas)
		}
	}

	//stats: 收集隐含交易。
	//DelegateCall，肯定是合约内部调用的。DelegateCall的msg.sender，会一直使用原始调用者的地址。
	if contract.CodeAddr != nil {
		if p := PlatONPrecompiledContracts[*contract.CodeAddr]; p != nil {
			log.Info("collect embed PlantON precompiled contract tx in DelegateCall()", "blockNumber", evm.Context.BlockNumber.Uint64(), "from", caller.Address().Bech32(), "to", to.Address().Bech32())
			common.CollectEmbedContractTx(evm.Context.BlockNumber.Uint64(), evm.StateDB.TxHash(), caller.Address(), to.Address(), input)
		}
	}

	return ret, contract.Gas, err
}

// StaticCall executes the contract associated with the addr with the given input
// as parameters while disallowing any modifications to the state during the call.
// Opcodes that attempt to perform such modifications will result in exceptions
// instead of performing the modifications.
func (evm *EVM) StaticCall(caller ContractRef, addr common.Address, input []byte, gas uint64) (ret []byte, leftOverGas uint64, err error) {
	// Fail if we're trying to execute above the call depth limit
	if evm.depth > int(params.CallCreateDepth) {
		return nil, gas, ErrDepth
	}

	var (
		to                                        = AccountRef(addr)
		snapshotForSnapshotDB, snapshotForStateDB = evm.DBSnapshot()
	)
	// We do an AddBalance of zero here, just in order to trigger a touch.
	// This doesn't matter on Mainnet, where all empties are gone at the time of Byzantium,
	// but is the correct thing to do and matters on other networks, in tests, and potential
	// future scenarios
	evm.StateDB.AddBalance(addr, big0)
	// Initialise a new contract and set the code that is to be used by the
	// EVM. The contract is a scoped environment for this execution context
	// only.
	contract := NewContract(caller, to, new(big.Int), gas)
	contract.SetCallCode(&addr, evm.StateDB.GetCodeHash(addr), evm.StateDB.GetCode(addr))

	// Invoke tracer hooks that signal entering/exiting a call frame
	if evm.Config.Debug {
		evm.Config.Tracer.CaptureEnter(STATICCALL, caller.Address(), addr, input, gas, nil)
		defer func(startGas uint64) {
			evm.Config.Tracer.CaptureExit(ret, startGas-gas, err)
		}(gas)
	}

	// When an error was returned by the EVM or when setting the creation code
	// above we revert to the snapshot and consume any gas remaining. Additionally
	// when we're in Homestead this also counts for code storage gas errors.
	if !evm.auditReadOnly && hawkingaudit.Enabled(evm.StateDB) &&
		!gov.HawkingActive(evm.chainConfig, evm.Context.BlockNumber, evm.StateDB) {
		evm.auditReadOnly = true
		defer func() { evm.auditReadOnly = false }()
	}
	ret, err = run(evm, contract, input, true)
	if err != nil {
		evm.RevertToDBSnapshot(snapshotForSnapshotDB, snapshotForStateDB)
		if err != ErrExecutionReverted {
			contract.UseGas(contract.Gas)
		}
	}

	//stats: 收集隐含交易。
	//StaticCall，肯定是合约内部调用的，因为目前Solidity中并没有一个low level API可以直接调用它，仅仅是计划将来在编译器层面把调用view和pure类型的函数编译成STATICCALL指
	if contract.CodeAddr != nil {
		if p := PlatONPrecompiledContracts[*contract.CodeAddr]; p != nil {
			log.Info("collect embed PlantON precompiled contract tx in StaticCall()", "blockNumber", evm.Context.BlockNumber.Uint64(), "from", caller.Address().Bech32(), "to", to.Address().Bech32())
			common.CollectEmbedContractTx(evm.Context.BlockNumber.Uint64(), evm.StateDB.TxHash(), caller.Address(), to.Address(), input)
		}
	}

	return ret, contract.Gas, err
}

type codeAndHash struct {
	code []byte
	hash common.Hash
}

func (c *codeAndHash) Hash() common.Hash {
	if c.hash == (common.Hash{}) {
		c.hash = crypto.Keccak256Hash(c.code)
	}
	return c.hash
}

// create creates a new contract using code as deployment code.
func (evm *EVM) create(invokedByContract bool, caller ContractRef, codeAndHash *codeAndHash, gas uint64, value *big.Int, address common.Address, typ OpCode) ([]byte, common.Address, uint64, error) {
	// Depth check execution. Fail if we're trying to execute above the
	// limit.
	if evm.depth > int(params.CallCreateDepth) {
		return nil, common.Address{}, gas, ErrDepth
	}
	if !evm.Context.CanTransfer(evm.StateDB, caller.Address(), value) {
		return nil, common.Address{}, gas, ErrInsufficientBalance
	}
	nonce := evm.StateDB.GetNonce(caller.Address())
	if nonce+1 < nonce {
		return nil, common.Address{}, gas, ErrNonceUintOverflow
	}
	evm.StateDB.SetNonce(caller.Address(), nonce+1)
	// We add this to the access list _before_ taking a snapshot. Even if the creation fails,
	// the access-list change should not be rolled back
	if gov.NewGov(evm.SnapshotDB).Gte150VersionState(evm.StateDB) {
		evm.StateDB.AddAddressToAccessList(address)
	}
	// Ensure there's no existing contract already at the designated address
	contractHash := evm.StateDB.GetCodeHash(address)
	if evm.StateDB.GetNonce(address) != 0 || (contractHash != (common.Hash{}) && contractHash != emptyCodeHash) {
		return nil, common.Address{}, 0, ErrContractAddressCollision
	}
	// Create a new account on the state
	snapshotForSnapshotDB, snapshotForStateDB := evm.DBSnapshot()
	evm.StateDB.CreateAccount(address)
	evm.StateDB.SetNonce(address, 1)

	evm.Context.Transfer(evm.StateDB, caller.Address(), address, value)
	evm.auditReadOnlyTransfer("create", caller.Address(), address, value)

	//收集隐含转账交易。这里 address 是个合约地址，不会是内置合约地址，所以不需考虑收集内置合约交易（PPOS交易）
	if invokedByContract && value.Sign() > 0 {
		common.CollectEmbedTransferTx(evm.Context.BlockNumber.Uint64(), evm.StateDB.TxHash(), caller.Address(), address, value)
	}

	// Initialise a new contract and set the code that is to be used by the EVM.
	// The contract is a scoped environment for this execution context only.
	contract := NewContract(caller, AccountRef(address), value, gas)
	contract.SetCodeOptionalHash(&address, codeAndHash)
	contract.DeployContract = true

	if evm.Config.Debug {
		if evm.depth == 0 {
			evm.Config.Tracer.CaptureStart(evm, caller.Address(), address, true, codeAndHash.code, gas, value)
		} else {
			evm.Config.Tracer.CaptureEnter(typ, caller.Address(), address, codeAndHash.code, gas, value)
		}
	}

	ret, err := run(evm, contract, nil, false)

	// Reject code starting with 0xEF if EIP-3541 is enabled.
	if err == nil && len(ret) >= 1 && ret[0] == 0xEF && gov.NewGov(evm.SnapshotDB).Gte150VersionState(evm.StateDB) {
		err = ErrInvalidCode
	}

	// check whether the max code size has been exceeded
	maxCodeSizeExceeded := len(ret) > params.MaxCodeSize
	// if the contract creation ran successfully and no errors were returned
	// calculate the gas required to store the code. If the code could not
	// be stored due to not enough gas set an error and let it be handled
	// by the error checking condition below.
	if err == nil && !maxCodeSizeExceeded {
		var createDataGas uint64
		if CanUseWASMInterp(ret) {
			createDataGas = uint64(len(ret)) * params.CreateWasmDataGas
		} else {
			createDataGas = uint64(len(ret)) * params.CreateDataGas
		}

		if contract.UseGas(createDataGas) {
			evm.StateDB.SetCode(address, ret)
		} else {
			err = ErrCodeStoreOutOfGas
		}
	}

	// When an error was returned by the EVM or when setting the creation code
	// above we revert to the snapshot and consume any gas remaining. Additionally
	// when we're in homestead this also counts for code storage gas errors.
	if maxCodeSizeExceeded || (err != nil && err != ErrCodeStoreOutOfGas) {
		evm.RevertToDBSnapshot(snapshotForSnapshotDB, snapshotForStateDB)
		if err != ErrExecutionReverted {
			contract.UseGas(contract.Gas)
		}
	}
	// Assign err if contract code size exceeds the max while the err is still empty.
	if maxCodeSizeExceeded && err == nil {
		err = ErrMaxCodeSizeExceeded
	}
	if evm.Config.Debug {
		if evm.depth == 0 {
			evm.Config.Tracer.CaptureEnd(ret, gas-contract.Gas, err)
		} else {
			evm.Config.Tracer.CaptureExit(ret, gas-contract.Gas, err)
		}
	}

	return ret, address, contract.Gas, err
}

// Create creates a new contract using code as deployment code.
func (evm *EVM) Create(invokedByContract bool, caller ContractRef, code []byte, gas uint64, value *big.Int) (ret []byte, contractAddr common.Address, leftOverGas uint64, err error) {
	//合约地址，是根据caller + nonce计算出来的。
	//在交易的回执中，会包含ContractAddress，但是Receipt.ContractAddress的值，不是这里返回的，而是按相同算法重新计算的。
	contractAddr = crypto.CreateAddress(caller.Address(), evm.StateDB.GetNonce(caller.Address()))
	return evm.create(invokedByContract, caller, &codeAndHash{code: code}, gas, value, contractAddr, CREATE)
}

// Create2 creates a new contract using code as deployment code.
//
// The different between Create2 with Create is Create2 uses keccak256(0xff ++ msg.sender ++ salt ++ keccak256(init_code))[12:]
// instead of the usual sender-and-nonce-hash as the address where the contract is initialized at.
func (evm *EVM) Create2(invokedByContract bool, caller ContractRef, code []byte, gas uint64, endowment *big.Int, salt *uint256.Int) (ret []byte, contractAddr common.Address, leftOverGas uint64, err error) {
	codeAndHash := &codeAndHash{code: code}
	contractAddr = crypto.CreateAddress2(caller.Address(), common.Hash(salt.Bytes32()), codeAndHash.Hash().Bytes())
	return evm.create(invokedByContract, caller, codeAndHash, gas, endowment, contractAddr, CREATE2)
}

// ChainConfig returns the environment's chain configuration
func (evm *EVM) ChainConfig() *params.ChainConfig { return evm.chainConfig }

func (evm *EVM) GetStateDB() StateDB {
	return evm.StateDB
}

func (evm *EVM) GetEvm() *EVM {
	return evm
}

func (evm *EVM) GetVMConfig() Config {
	return evm.Config
}
