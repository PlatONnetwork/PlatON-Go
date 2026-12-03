package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"math/big"
	"os"
	"os/exec"
	"testing"

	"github.com/PlatONnetwork/PlatON-Go/common"
	cvm "github.com/PlatONnetwork/PlatON-Go/common/vm"
	"github.com/PlatONnetwork/PlatON-Go/consensus"
	"github.com/PlatONnetwork/PlatON-Go/core/rawdb"
	"github.com/PlatONnetwork/PlatON-Go/core/snapshotdb"
	"github.com/PlatONnetwork/PlatON-Go/core/state"
	"github.com/PlatONnetwork/PlatON-Go/core/state/snapshot"
	"github.com/PlatONnetwork/PlatON-Go/core/types"
	"github.com/PlatONnetwork/PlatON-Go/core/vm"
	"github.com/PlatONnetwork/PlatON-Go/crypto"
	"github.com/PlatONnetwork/PlatON-Go/p2p/enode"
	"github.com/PlatONnetwork/PlatON-Go/params"
	"github.com/PlatONnetwork/PlatON-Go/trie"
	"github.com/PlatONnetwork/PlatON-Go/x/gov"
	"github.com/PlatONnetwork/PlatON-Go/x/handler"
	"github.com/PlatONnetwork/PlatON-Go/x/plugin"
	"github.com/PlatONnetwork/PlatON-Go/x/staking"
	"github.com/PlatONnetwork/wagon/wasm"
	"github.com/PlatONnetwork/wagon/wasm/leb128"
	"github.com/PlatONnetwork/wagon/wasm/operators"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

func TestHawkingMigratedStorageExecution(t *testing.T) {
	disk := rawdb.NewMemoryDatabase()
	defer disk.Close()
	db := state.NewDatabase(disk)
	snaps, err := snapshot.New(snapshot.Config{CacheSize: 1}, disk, db.TrieDB(), types.EmptyRootHash)
	require.NoError(t, err)
	open := func(root common.Hash, tree *snapshot.Tree) *state.StateDB {
		s, err := state.New(root, db, tree)
		require.NoError(t, err)
		return s
	}
	commit := func(s *state.StateDB) common.Hash {
		require.NoError(t, s.UpdateSnaps())
		root, err := s.Commit(true)
		require.NoError(t, err)
		require.NoError(t, db.TrieDB().Commit(root, false, false))
		return root
	}
	config := &params.ChainConfig{
		ChainID: big.NewInt(1337), PIP7ChainID: params.PrivatePIP7ChainID,
		GenesisVersion: params.FORKVERSION_1_5_0, HawkingBlock: big.NewInt(10),
	}
	from, to, sender := common.Address{1}, common.Address{2}, common.Address{3}
	key, value := common.Hash{}, common.HexToHash("0x1234")
	// Read slot zero, write the same value to slot one, and return it.
	code := []byte{
		byte(vm.PUSH1), 0, byte(vm.SLOAD), byte(vm.DUP1), byte(vm.PUSH1), 1, byte(vm.SSTORE),
		byte(vm.PUSH1), 0, byte(vm.MSTORE), byte(vm.PUSH1), 32, byte(vm.PUSH1), 0, byte(vm.RETURN),
	}
	before := open(types.EmptyRootHash, snaps)
	before.SetNonce(from, 1)
	before.SetCode(from, code)
	before.SetState(from, key.Bytes(), value.Bytes())
	before.SetBalance(sender, big.NewInt(1000000))
	governance := gov.NewGovDB(nil)
	require.NoError(t, governance.AddActiveVersion(config.GenesisVersion, 0, before))

	migration := open(commit(before), snaps)
	migration.CreateAccount(to)
	migration.SetNonce(to, 1)
	migration.MigrateStorage(from, to)
	migration.SetCode(to, code)
	migration.Suicide(from)
	migratedRoot := commit(migration)

	execute := func(s *state.StateDB, number int64, want common.Hash) common.Hash {
		t.Helper()
		const gas = 150000
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		blockContext := vm.BlockContext{
			CanTransfer: CanTransfer, Transfer: Transfer, BlockNumber: big.NewInt(number),
			GasLimit: gas, BaseFee: new(big.Int), Ctx: ctx,
		}
		evm := vm.NewEVM(blockContext, vm.TxContext{}, nil, s, config, vm.Config{NoBaseFee: true, VmTimeoutDuration: 30_000})
		msg := types.NewMessage(sender, &to, 0, common.Big0, gas, common.Big0, common.Big0, common.Big0, nil, nil, true)
		result, err := ApplyMessage(evm, msg, new(GasPool).AddGas(gas))
		require.NoError(t, err)
		require.NoError(t, result.Err)
		require.Same(t, ctx, evm.Context.Ctx)
		require.Equal(t, want.Bytes(), result.Return())
		return s.IntermediateRoot(true)
	}
	legacyRoot := execute(open(migratedRoot, snaps), 9, common.Hash{})
	// Recorded by replaying this pre-fork transaction with the original StateDB.
	require.Equal(t, common.HexToHash("0x83482a8f5788ec252e1a46c7c6aab7726b4fe5120ac22bf3f4c1fa0125e113a4"), legacyRoot)
	activeRoot := execute(open(migratedRoot, snaps), 10, value)
	require.NotEqual(t, legacyRoot, activeRoot)
	require.Equal(t, activeRoot, execute(open(migratedRoot, nil), 10, value))

	governanceState := open(migratedRoot, snaps)
	require.NoError(t, governance.AddActiveVersion(params.FORKVERSION_1_6_0, 9, governanceState))
	execute(governanceState, 9, value)
}

func TestHawkingDelegationShareShortfallFromWASM(t *testing.T) {
	params.GetEc(params.DefaultMainNet)
	const gasLimit = 400_000
	const wasmGasLimit = 300_000
	config := &params.ChainConfig{GenesisVersion: params.FORKVERSION_1_5_0}
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	forwarder := crypto.CreateAddress(sender, 0)
	caller := crypto.CreateAddress(sender, 1)
	nodeID, nodeAddr := enode.PublicKeyToIDv0(&key.PublicKey), crypto.PubkeyToNodeAddress(key.PublicKey)
	amount := params.OperatingThreshold()
	input := common.MustRlpEncode([][]byte{
		common.MustRlpEncode(uint16(vm.TxWithdrewDelegation)),
		common.MustRlpEncode(uint64(1)),
		common.MustRlpEncode(nodeID),
		common.MustRlpEncode(amount),
	})
	code := wasmDelegationCaller(t, input)
	// The outer EVM contract forwards the transaction and logs the WASM call's status.
	forwarderCode := []byte{
		byte(vm.CALLDATASIZE), byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.CALLDATACOPY),
		byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.CALLDATASIZE), byte(vm.PUSH1), 0,
		byte(vm.CALLVALUE), byte(vm.PUSH20),
	}
	forwarderCode = append(forwarderCode, caller.Bytes()...)
	forwarderCode = append(forwarderCode, byte(vm.PUSH4))
	forwarderCode = binary.BigEndian.AppendUint32(forwarderCode, wasmGasLimit)
	forwarderCode = append(forwarderCode,
		byte(vm.CALL), byte(vm.PUSH1), 0, byte(vm.MSTORE),
		byte(vm.PUSH1), 32, byte(vm.PUSH1), 0, byte(vm.LOG0), byte(vm.STOP),
	)
	for _, test := range []struct {
		name         string
		height       uint64
		version      uint32
		wasmCallFlag int64
	}{
		{"before activation", 9, params.FORKVERSION_1_5_0, 0},
		{"activation block", 10, params.FORKVERSION_1_6_0, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			snap, err := snapshotdb.OpenWithStorage(storage.NewMemStorage(), 0, 0, false)
			require.NoError(t, err)
			defer snap.Close()
			_, err = gov.InitGenesisGovernParam(common.Hash{}, snap, config.GenesisVersion)
			require.NoError(t, err)
			number, hash := new(big.Int).SetUint64(test.height), common.Hash{1}
			require.NoError(t, snap.NewBlock(number, common.Hash{}, hash))
			stakingDB := staking.NewStakingDBWithDB(snap)
			candidate := &staking.Candidate{
				CandidateBase: &staking.CandidateBase{NodeId: nodeID, StakingBlockNum: 1},
				// Model a persisted candidate whose shares cannot cover the refund.
				CandidateMutable: &staking.CandidateMutable{
					Shares: big.NewInt(1), DelegateTotalHes: new(big.Int).Set(amount), DelegateEpoch: 1,
				},
			}
			require.NoError(t, stakingDB.SetCandidateStore(hash, nodeAddr, candidate))
			require.NoError(t, stakingDB.SetCanPowerStore(hash, nodeAddr, candidate))
			delegation := staking.NewDelegation()
			delegation.DelegateEpoch = 1
			delegation.ReleasedHes.Set(amount)
			require.NoError(t, stakingDB.SetDelegateStore(hash, caller, nodeID, 1, delegation, true))

			s, err := state.New(common.Hash{}, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
			require.NoError(t, err)
			governance := gov.NewGovDB(snap)
			require.NoError(t, governance.AddActiveVersion(config.GenesisVersion, 0, s))
			if test.version != config.GenesisVersion {
				require.NoError(t, governance.AddActiveVersion(test.version, test.height, s))
			}
			s.SetBalance(sender, big.NewInt(1))
			s.SetBalance(cvm.StakingContractAddr, new(big.Int).Set(amount))
			s.SetCode(forwarder, forwarderCode)
			s.SetCode(caller, code)
			tx := types.NewTransaction(0, forwarder, big.NewInt(1), gasLimit, new(big.Int), common.MustRlpEncode([][]byte{{1}}))
			s.SetTxContext(tx.Hash(), 0)
			msg := types.NewMessage(sender, &forwarder, 0, tx.Value(), tx.Gas(), tx.GasPrice(), tx.GasFeeCap(), tx.GasTipCap(), tx.Data(), nil, false)
			ctx := vm.BlockContext{CanTransfer: CanTransfer, Transfer: Transfer, BlockNumber: number, BlockHash: hash, GasLimit: gasLimit, BaseFee: new(big.Int)}
			evm := vm.NewEVM(ctx, vm.TxContext{}, snap, s, config, vm.Config{WasmType: vm.Wagon, NoBaseFee: true})
			var usedGas uint64
			receipt, err := applyTransaction(msg, config, nil, new(GasPool).AddGas(gasLimit), s, number, hash, tx, &usedGas, evm)
			require.NoError(t, err)
			require.Equal(t, uint64(types.ReceiptStatusSuccessful), receipt.Status)
			require.Len(t, receipt.Logs, 1)
			require.Equal(t, common.BigToHash(big.NewInt(test.wasmCallFlag)).Bytes(), receipt.Logs[0].Data)
			require.Zero(t, s.GetBalance(caller).Cmp(big.NewInt(test.wasmCallFlag)))
			require.Zero(t, s.GetBalance(forwarder).Cmp(big.NewInt(1-test.wasmCallFlag)))
			require.Equal(t, amount, s.GetBalance(cvm.StakingContractAddr))
			saved, err := stakingDB.GetDelegateStore(hash, caller, nodeID, 1)
			require.NoError(t, err)
			require.Equal(t, amount, saved.ReleasedHes)
			if test.wasmCallFlag == 0 {
				require.Greater(t, receipt.GasUsed, uint64(wasmGasLimit))
			} else {
				require.Less(t, receipt.GasUsed, uint64(wasmGasLimit))
			}
		})
	}
}

// wasmDelegationCaller forwards a call and ignores the returned status.
func wasmDelegationCaller(t *testing.T, input []byte) []byte {
	t.Helper()
	data := cvm.StakingContractAddr.Bytes()
	gasOffset := int64(len(data))
	data = binary.BigEndian.AppendUint64(data, 200_000)
	inputOffset := int64(len(data))
	data = append(data, input...)
	var body bytes.Buffer
	// platon_call(address, input, input length, value, value length, gas, gas length)
	for _, arg := range []int64{0, inputOffset, int64(len(input)), 0, 0, gasOffset, 8} {
		body.WriteByte(operators.I32Const)
		_, err := leb128.WriteVarint64(&body, arg)
		require.NoError(t, err)
	}
	body.Write([]byte{operators.Call, 0, operators.Drop})
	i32 := wasm.ValueTypeI32
	sections := []wasm.Section{
		&wasm.SectionTypes{Entries: []wasm.FunctionSig{
			{Form: wasm.TypeFunc, ParamTypes: []wasm.ValueType{i32, i32, i32, i32, i32, i32, i32}, ReturnTypes: []wasm.ValueType{i32}},
			{Form: wasm.TypeFunc},
		}},
		&wasm.SectionImports{Entries: []wasm.ImportEntry{{ModuleName: "env", FieldName: "platon_call", Type: wasm.FuncImport{Type: 0}}}},
		&wasm.SectionFunctions{Types: []uint32{1}},
		&wasm.SectionMemories{Entries: []wasm.Memory{{Limits: wasm.ResizableLimits{Initial: 1}}}},
		&wasm.SectionExports{Entries: map[string]wasm.ExportEntry{"invoke": {FieldStr: "invoke", Kind: wasm.ExternalFunction, Index: 1}}},
		&wasm.SectionCode{Bodies: []wasm.FunctionBody{{Code: body.Bytes()}}},
		&wasm.SectionData{Entries: []wasm.DataSegment{{Offset: []byte{operators.I32Const, 0, operators.End}, Data: data}}},
	}
	var module bytes.Buffer
	require.NoError(t, wasm.EncodeModule(&module, &wasm.Module{Sections: sections}))
	return module.Bytes()
}

func TestHawkingWithdrawalBody(t *testing.T) {
	engine := consensus.NewFaker()
	_, _, chain, err := newCanonical(engine, 0, false)
	require.NoError(t, err)
	defer chain.Stop()
	cfg := &params.ChainConfig{GenesisVersion: params.FORKVERSION_1_6_0}
	validator := NewBlockValidator(cfg, chain, engine)
	header := &types.Header{ParentHash: chain.Genesis().Hash(), Number: big.NewInt(1), TxHash: types.EmptyRootHash}
	entries := types.Withdrawals{{Index: 1, Amount: 10}}
	root := types.DeriveSha(entries, trie.NewStackTrie(nil))
	for _, tc := range []struct {
		name string
		root *common.Hash
		body types.Withdrawals
		err  string
	}{
		{"absent", nil, nil, ""},
		{"legacy empty list", nil, types.Withdrawals{}, ""},
		{"missing root", nil, entries, "non-empty withdrawals"},
		{"empty root and list", &types.EmptyRootHash, types.Withdrawals{}, ""},
		{"empty root and omitted list", &types.EmptyRootHash, nil, "missing withdrawals"},
		{"non-empty root and omitted list", &root, nil, "missing withdrawals"},
		{"non-empty root and empty list", &root, types.Withdrawals{}, "invalid withdrawalsRoot"},
		{"matching non-empty list", &root, entries, "non-empty withdrawals"},
		{"wrong root", &types.EmptyRootHash, entries, "non-empty withdrawals"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header.WithdrawalsHash = tc.root
			block := types.NewBlockWithHeader(header).WithWithdrawals(tc.body)
			err := validator.ValidateBody(block)
			cache := BlockChainCache{BlockChain: &BlockChain{chainConfig: cfg}}
			cache.AddSealBlock(header.SealHash(), block.NumberU64())
			cacheErr := cache.executeBlock(block, chain.Genesis())
			if tc.err == "" {
				require.NoError(t, err)
				require.NoError(t, cacheErr)
			} else {
				require.ErrorContains(t, err, tc.err)
				require.ErrorContains(t, cacheErr, tc.err)
			}
		})
	}
	// Cached execution and receipt-only sync can write without running Process.
	// Neither may persist the body or update the consensus WAL on rejection.
	header.WithdrawalsHash = &root
	bad := types.NewBlockWithHeader(header).WithWithdrawals(entries)
	err = chain.WriteBlockWithState(bad, nil, nil, nil, false, func() { t.Fatal("updated consensus state") })
	require.ErrorContains(t, err, "non-empty withdrawals")
	require.ErrorContains(t, chain.WriteBlockWithoutState(bad), "non-empty withdrawals")
	_, err = chain.InsertReceiptChain(types.Blocks{bad}, []types.Receipts{nil}, 0)
	require.ErrorContains(t, err, "non-empty withdrawals")
	require.False(t, chain.HasBlock(bad.Hash(), bad.NumberU64()))
	cpy := types.CopyHeader(header)
	*cpy.WithdrawalsHash = types.EmptyRootHash
	require.Equal(t, root, *header.WithdrawalsHash)
	require.Equal(t, header.SealHash(), cpy.SealHash())
}

func TestHawkingWithdrawalCacheRoundTrip(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer db.Close()
	st, err := state.New(common.Hash{}, state.NewDatabase(db), nil)
	require.NoError(t, err)
	cfg := &params.ChainConfig{GenesisVersion: params.FORKVERSION_1_6_0}
	cache := &BlockChainCache{BlockChain: &BlockChain{chainConfig: cfg},
		stateDBCache: make(map[common.Hash]*stateDBCache), receiptsCache: make(map[common.Hash]*receiptsCache)}
	txs := types.Transactions{types.NewTransaction(0, common.Address{1}, big.NewInt(0), 21000, big.NewInt(1), nil)}
	receipts := types.Receipts{{Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: 21000}}
	block := types.NewBlockWithWithdrawals(&types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)},
		txs, receipts, types.Withdrawals{}, trie.NewStackTrie(nil))
	key := block.Header().SealHash()
	cache.WriteStateDB(key, st, block.NumberU64())
	cache.WriteReceipts(key, receipts, block.NumberU64())
	cache.AddSealBlock(key, block.NumberU64())

	rawdb.WriteBlock(db, block)
	stored := rawdb.ReadBlock(db, block.Hash(), block.NumberU64())
	require.NotNil(t, stored)
	require.Equal(t, types.Withdrawals{}, stored.Withdrawals())
	for _, b := range []*types.Block{block, stored} {
		require.NoError(t, cache.executeBlock(b, nil))
		view, err := cache.MakeStateDB(b)
		require.NoError(t, err)
		require.True(t, view.HadParent())
		view.ClearParentReference()
		require.Equal(t, receipts, types.Receipts(cache.ReadReceipts(b.Header().SealHash())))
	}
}

func TestHawkingGovernanceActivationBlock(t *testing.T) {
	// The reactor, VRF handler, snapshot DB and parallel executor are node
	// singletons. Give this replay its own node lifetime.
	const child = "PLATON_TEST_HAWKING_ACTIVATION"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHawkingGovernanceActivationBlock$")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}
	cfg := &params.ChainConfig{
		ChainID: big.NewInt(1337), PIP7ChainID: params.PrivatePIP7ChainID,
		GenesisVersion: params.FORKVERSION_1_5_0, PauliBlock: big.NewInt(0),
	}
	params.GetEc(params.DefaultMainNet)
	snapshotdb.SetDBPathWithNode(t.TempDir())
	db := snapshotdb.Instance()
	defer db.Close()
	_, err := gov.InitGenesisGovernParam(common.Hash{}, db, cfg.GenesisVersion)
	require.NoError(t, err)
	parentState, err := state.New(common.Hash{}, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
	require.NoError(t, err)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	contract := common.Address{7}
	parentState.SetBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(1000000))
	parentState.SetCode(contract, []byte{byte(vm.PUSH1), 42, byte(vm.PUSH0), byte(vm.SSTORE), byte(vm.STOP)})
	gdb := gov.NewGovDB(db)
	proposal := &gov.VersionProposal{ProposalID: common.Hash{5}, ProposalType: gov.Version, NewVersion: params.FORKVERSION_1_6_0, ActiveBlock: 1}
	require.NoError(t, gdb.AddActiveVersion(cfg.GenesisVersion, 0, parentState))
	require.NoError(t, gdb.SetProposal(proposal, parentState))
	require.NoError(t, gdb.SetTallyResult(gov.TallyResult{ProposalID: proposal.ProposalID, Status: gov.PreActive}, parentState))
	require.NoError(t, db.PutBaseDB(gov.KeyPreActiveProposal(), common.MustRlpEncode(proposal.ProposalID)))
	require.NoError(t, db.PutBaseDB(gov.KeyPreActiveVersion(), common.MustRlpEncode(proposal.NewVersion)))
	parent := &types.Header{Number: big.NewInt(0), Root: parentState.IntermediateRoot(true)}
	require.NoError(t, db.SetCurrent(parent.Hash(), *common.Big0, *common.Big0))
	header := &types.Header{ParentHash: parent.Hash(), Number: big.NewInt(1), BaseFee: big.NewInt(1), GasLimit: 1000000, Extra: make([]byte, 32+consensus.ExtraSeal)}
	active, certain := consensus.IsHawkingEnabled(cfg, header.Number, parent, func(common.Hash) (*state.StateDB, error) { return parentState, nil })
	require.True(t, active && certain)
	require.False(t, gov.HawkingActive(cfg, parent.Number, parentState))
	engine := consensus.NewFaker()
	processors := []Processor{NewStateProcessor(cfg, nil, engine), NewParallelStateProcessor(cfg, nil, engine)}
	// Header-only sync may defer the decision. Without activation in BeginBlock,
	// even an explicitly empty body list must be rejected by both processors.
	early := types.NewBlockWithHeader(header).WithWithdrawals(types.Withdrawals{})
	for _, p := range processors {
		_, _, _, err := p.Process(early, parentState.Copy(), vm.Config{})
		require.ErrorContains(t, err, "withdrawals before hawking")
	}
	// Direct execution after activation accepts the legacy empty list.
	activeState := parentState.Copy()
	require.NoError(t, gdb.AddActiveVersion(params.FORKVERSION_1_6_0, 0, activeState))
	withEntries := types.NewBlockWithHeader(header).WithWithdrawals(types.Withdrawals{{Amount: 1}})
	require.ErrorContains(t, withEntries.SanityCheck(), "non-empty withdrawals")
	committed := types.NewBlockWithWithdrawals(header, nil, nil, withEntries.Withdrawals(), trie.NewStackTrie(nil))
	wrongBody := types.NewBlockWithHeader(committed.Header()).WithWithdrawals(types.Withdrawals{{Amount: 2}})
	for _, p := range processors {
		_, _, _, err := p.Process(early, activeState.Copy(), vm.Config{})
		require.NoError(t, err)
		for _, block := range []*types.Block{withEntries, committed, wrongBody} {
			_, _, _, err = p.Process(block, activeState.Copy(), vm.Config{})
			require.ErrorContains(t, err, "non-empty withdrawals")
		}
	}
	// Both forms of the explicit empty list share the ordinary block's cache
	// entry, but can only use it once governance has activated Hawking.
	withEmptyRoot := types.CopyHeader(header)
	withEmptyRoot.WithdrawalsHash = &types.EmptyRootHash
	empty := types.NewBlockWithHeader(withEmptyRoot).WithWithdrawals(types.Withdrawals{})
	for _, st := range []*state.StateDB{parentState, activeState} {
		cache := BlockChainCache{BlockChain: &BlockChain{chainConfig: cfg}, stateDBCache: make(map[common.Hash]*stateDBCache)}
		key := header.SealHash()
		cache.WriteStateDB(key, st, 1)
		cache.AddSealBlock(key, 1)
		for _, b := range []*types.Block{early, empty} {
			err := cache.executeBlock(b, types.NewBlockWithHeader(parent))
			if st == activeState {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "withdrawals before hawking")
				_, err = cache.writeBlockWithState(b, nil, nil, st, false, func() { t.Fatal("updated consensus state before Hawking") })
				require.ErrorContains(t, err, "withdrawals before hawking")
			}
		}
	}

	vrf := handler.NewVrfHandler(parent.Nonce.Bytes())
	vrf.SetPrivateKey(key)
	proof, err := vrf.GenerateNonce(header.Number, parent.Hash())
	require.NoError(t, err)
	header.Nonce = types.EncodeNonce(proof)
	tx, err := types.SignTx(types.NewTransaction(0, contract, big.NewInt(0), 50000, big.NewInt(2), nil), types.MakeSigner(cfg, header.Number, true), key)
	require.NoError(t, err)
	block := types.NewBlockWithWithdrawals(header, types.Transactions{tx}, nil, types.Withdrawals{}, trie.NewStackTrie(nil))
	seal := block.Header()
	sig, err := crypto.Sign(seal.SealHash().Bytes(), key)
	require.NoError(t, err)
	copy(seal.Extra[32:], sig)
	block = block.WithSeal(seal)

	govPlugin := plugin.NewGovPlugin(db)
	govPlugin.SetChainConfig(cfg)
	bcr = &BlockChainReactor{vh: vrf, validatorMode: common.PPOS_VALIDATOR_MODE,
		beginRule: []int{params.GovernanceRule}, basePluginMap: map[int]plugin.BasePlugin{params.GovernanceRule: govPlugin}}
	NewExecutor(cfg, nil, vm.Config{})
	var serialState, serialReceipts common.Hash
	var serialGas uint64
	for i, p := range processors {
		st := parentState.Copy()
		receipts, _, gas, err := p.Process(block, st, vm.Config{})
		require.NoError(t, err)
		require.Len(t, receipts, 1)
		require.Equal(t, uint64(types.ReceiptStatusSuccessful), receipts[0].Status)
		require.Equal(t, common.BigToHash(big.NewInt(42)), common.BytesToHash(st.GetState(contract, common.ZeroHash.Bytes())))
		require.Equal(t, gas, receipts[0].GasUsed)
		require.True(t, gov.NewGov(nil).Gte160VersionState(st))
		root, receiptsRoot := st.IntermediateRoot(true), types.DeriveSha(receipts, trie.NewStackTrie(nil))
		if i == 0 {
			serialState, serialReceipts = root, receiptsRoot
			serialGas = gas
		} else {
			require.Equal(t, serialGas, gas)
			require.Equal(t, serialState, root)
			require.Equal(t, serialReceipts, receiptsRoot)
		}
	}
}

func TestInnerAdminChangeAtGovernanceHead(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	stateDB := state.NewDatabase(db)
	st, err := state.New(common.Hash{}, stateDB, nil)
	require.NoError(t, err)
	stored := &params.ChainConfig{GenesisVersion: params.FORKVERSION_1_5_0}
	next := &params.ChainConfig{GenesisVersion: stored.GenesisVersion, Cbft: &params.CbftConfig{InnerAdmin: common.Address{1}}}
	var genesisHash common.Hash
	for i, version := range []uint32{params.FORKVERSION_1_5_0, params.FORKVERSION_1_6_0} {
		require.NoError(t, gov.NewGovDB(nil).AddActiveVersion(version, uint64(i), st))
		root, err := st.Commit(true)
		require.NoError(t, err)
		require.NoError(t, stateDB.TrieDB().Commit(root, false, false))
		head := &types.Header{ParentHash: genesisHash, Root: root, Number: big.NewInt(int64(i))}
		rawdb.WriteBlock(db, types.NewBlockWithHeader(head))
		rawdb.WriteCanonicalHash(db, head.Hash(), uint64(i))
		rawdb.WriteHeadHeaderHash(db, head.Hash())
		rawdb.WriteHeadBlockHash(db, head.Hash())
		if i == 0 {
			genesisHash = head.Hash()
			rawdb.WriteChainConfig(db, genesisHash, stored)
			cfg, err := ResolveInnerAdminConfig(db, stored, next)
			require.NoError(t, err)
			require.Same(t, next, cfg)
		} else {
			// Include the startup entry point: rejection must precede a config rewrite.
			_, _, err := SetupGenesisBlock(db, nil, &Genesis{Config: next})
			require.ErrorContains(t, err, "cannot change active Cbft.InnerAdmin")
			require.Equal(t, stored.InnerAdminAddress(), rawdb.ReadChainConfig(db, genesisHash).InnerAdminAddress())
		}
		st, err = state.New(root, stateDB, nil)
		require.NoError(t, err)
	}
}

func TestInnerAdminChangeWithHeaderOnlyHead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version uint32
	}{
		{"before activation", params.FORKVERSION_1_5_0},
		{"at activation", params.FORKVERSION_1_6_0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			gen := &Genesis{
				Config:        &params.ChainConfig{GenesisVersion: params.FORKVERSION_1_5_0, Cbft: &params.CbftConfig{InnerAdmin: common.Address{1}}},
				EconomicModel: params.GetEc(params.DefaultMainNet),
			}
			genesis, err := gen.Commit(db, nil)
			require.NoError(t, err)
			oldAdmin := gen.Config.InnerAdminAddress()
			gen.Config.Cbft.InnerAdmin = common.Address{2}

			stateDB := state.NewDatabase(db)
			st, err := state.New(genesis.Root(), stateDB, nil)
			require.NoError(t, err)
			require.NoError(t, gov.NewGovDB(nil).AddActiveVersion(tc.version, 1, st))
			root, err := st.Commit(true)
			require.NoError(t, err)
			block := types.NewBlockWithHeader(&types.Header{ParentHash: genesis.Hash(), Number: big.NewInt(1), Root: root})
			rawdb.WriteHeader(db, block.Header())
			rawdb.WriteCanonicalHash(db, block.Hash(), 1)
			rawdb.WriteHeadHeaderHash(db, block.Hash())
			_, err = state.New(root, state.NewDatabase(db), nil)
			require.Error(t, err)

			cfg, _, err := SetupGenesisBlock(db, nil, gen)
			require.NoError(t, err)
			require.Equal(t, oldAdmin, cfg.InnerAdminAddress())
			require.Equal(t, oldAdmin, rawdb.ReadChainConfig(db, genesis.Hash()).InnerAdminAddress())
			require.Equal(t, genesis.Hash(), rawdb.ReadHeadBlockHash(db))
			require.Equal(t, block.Hash(), rawdb.ReadHeadHeaderHash(db))
			wrongGenesis := *gen
			wrongGenesis.Timestamp++
			_, _, err = SetupGenesisBlock(db, nil, &wrongGenesis)
			require.ErrorAs(t, err, new(*GenesisMismatchError))

			require.NoError(t, stateDB.TrieDB().Commit(root, false, false))
			rawdb.WriteBlock(db, block)
			rawdb.WriteHeadBlockHash(db, block.Hash())
			cfg, _, err = SetupGenesisBlock(db, nil, gen)
			if tc.version == params.FORKVERSION_1_6_0 {
				require.ErrorContains(t, err, "cannot change active Cbft.InnerAdmin")
				require.Equal(t, oldAdmin, rawdb.ReadChainConfig(db, genesis.Hash()).InnerAdminAddress())
			} else {
				require.NoError(t, err)
				require.Equal(t, gen.Config.InnerAdminAddress(), cfg.InnerAdminAddress())
				require.Equal(t, cfg.InnerAdminAddress(), rawdb.ReadChainConfig(db, genesis.Hash()).InnerAdminAddress())
			}
		})
	}
}
