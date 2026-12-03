package plugin

import (
	"math/big"
	"testing"

	"github.com/syndtr/goleveldb/leveldb/storage"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/mock"
	"github.com/PlatONnetwork/PlatON-Go/common/vm"
	"github.com/PlatONnetwork/PlatON-Go/core/snapshotdb"
	"github.com/PlatONnetwork/PlatON-Go/core/types"
	"github.com/PlatONnetwork/PlatON-Go/crypto"
	"github.com/PlatONnetwork/PlatON-Go/params"
	"github.com/PlatONnetwork/PlatON-Go/x/gov"
	"github.com/PlatONnetwork/PlatON-Go/x/staking"
	"github.com/PlatONnetwork/PlatON-Go/x/xutil"
)

// Shares normally covers Released+RestrictingPlan, so the candidate here is
// deliberately inconsistent to reach the shortfall branch.
func TestToSlash_SharesShortfallGatedByHawking(t *testing.T) {
	params.GetEc(params.DefaultTestNet)

	for _, tc := range []struct {
		name         string
		hawkingBlock *big.Int
		released     int64
		wantErr      error
		wantSlashed  bool
	}{
		{"pre-Hawking share shortfall fails after the balance slash", nil, 1000, errCandidateSharesNotEnough, true},
		{"Hawking share shortfall fails before any write", big.NewInt(0), 1000, errCandidateSharesNotEnough, false},
		{"Hawking stake shortfall still fails for duplicate signing", big.NewInt(0), 50, staking.ErrSlashVonOverflow, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := mock.NewChain()
			defer chain.SnapDB.Clear()

			stkDB := staking.NewStakingDBWithDB(chain.SnapDB)
			sk := &StakingPlugin{
				db:          stkDB,
				chainConfig: &params.ChainConfig{PauliBlock: big.NewInt(0), HawkingBlock: tc.hawkingBlock},
			}

			can, addr := newZeroDelegateCandidate(new(big.Int))
			can.Released = big.NewInt(tc.released)
			can.Shares = big.NewInt(10)
			chain.StateDB.AddBalance(vm.StakingContractAddr, big.NewInt(1000))

			hash := common.HexToHash("0x01")
			if err := chain.SnapDB.NewBlock(big.NewInt(1), chain.CurrentHeader().ParentHash, hash); err != nil {
				t.Fatal(err)
			}
			if err := stkDB.SetCanBaseStore(hash, addr, can.CandidateBase); err != nil {
				t.Fatal(err)
			}
			if err := stkDB.SetCanMutableStore(hash, addr, can.CandidateMutable); err != nil {
				t.Fatal(err)
			}

			reporter := common.HexToAddress("0x1000000000000000000000000000000000000001")
			_, err := sk.toSlash(chain.StateDB, 1, hash, false, &staking.SlashNodeItem{
				NodeId:      can.NodeId,
				Amount:      big.NewInt(100),
				SlashType:   staking.DuplicateSign,
				BenefitAddr: reporter,
			})
			if err != tc.wantErr {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if slashed := chain.StateDB.GetBalance(reporter).Sign() != 0; slashed != tc.wantSlashed {
				t.Fatalf("balance slashed = %v, want %v", slashed, tc.wantSlashed)
			}
		})
	}
}

func TestSlashingBeginBlock_ShortfallsGatedByHawking(t *testing.T) {
	params.GetEc(params.DefaultTestNet)
	for _, tc := range []struct {
		name           string
		version        uint32
		stakeShortfall bool
		wantErr        error
	}{
		{"shares shortfall before activation", params.FORKVERSION_1_5_0, false, errCandidateSharesNotEnough},
		{"shares shortfall after activation", params.FORKVERSION_1_6_0, false, nil},
		{"stake shortfall before activation", params.FORKVERSION_1_5_0, true, staking.ErrSlashVonOverflow},
		{"stake shortfall after activation", params.FORKVERSION_1_6_0, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			snap, err := snapshotdb.OpenWithStorage(storage.NewMemStorage(), 0, 0, false)
			must(err)
			defer snap.Close()
			state := mock.NewMockStateDB()
			stakingDB := staking.NewStakingDBWithDB(snap)
			governance := gov.NewGov(snap)
			sk := &StakingPlugin{db: stakingDB, gov: governance, rewardMgr: &RewardMgrPlugin{}}
			sp := &SlashingPlugin{db: snap, stk: sk, gov: governance}
			_, err = gov.InitGenesisGovernParam(common.ZeroHash, snap, params.FORKVERSION_1_5_0)
			must(err)

			size := xutil.ConsensusSize()
			height := 3*size - params.ElectionDistance()
			parentHash := common.HexToHash("0x01")
			header := &types.Header{ParentHash: parentHash, Number: new(big.Int).SetUint64(height), Extra: make([]byte, 97)}
			producer, err := crypto.GenerateKey()
			must(err)
			seal, err := crypto.Sign(header.SealHash().Bytes(), producer)
			must(err)
			copy(header.Extra[32:], seal)
			hash := header.Hash()
			must(snap.NewBlock(new(big.Int).SetUint64(height-1), common.ZeroHash, parentHash))
			must(snap.NewBlock(header.Number, parentHash, hash))
			must(gov.NewGovDB(snap).AddActiveVersion(params.FORKVERSION_1_5_0, 0, state))
			if tc.version == params.FORKVERSION_1_6_0 {
				must(gov.NewGovDB(snap).AddActiveVersion(tc.version, 2*size+1, state))
			}

			// Both validators reach the threshold at this election. Put the
			// shortfall first so aborting the queue leaves the other unpunished.
			must(governance.UpdateGovernParamValue(gov.ModuleSlashing, gov.KeyZeroProduceCumulativeTime, "2", height-1, parentHash))
			must(governance.UpdateGovernParamValue(gov.ModuleSlashing, gov.KeyZeroProduceNumberThreshold, "2", height-1, parentHash))
			must(governance.UpdateGovernParamValue(gov.ModuleSlashing, gov.KeySlashBlocksReward, "1", height-1, parentHash))
			penalty := big.NewInt(100)
			must(StorageNewBlockReward(parentHash, snap, penalty))
			short, shortAddr := newZeroDelegateCandidate(common.Big0)
			healthy, healthyAddr := newZeroDelegateCandidate(common.Big0)
			stake := new(big.Int).Add(params.StakeThreshold(), penalty)
			short.Released.Set(stake)
			short.Shares.SetInt64(10)
			if tc.stakeShortfall {
				short.Released.SetInt64(10)
			}
			healthy.Released.Set(stake)
			healthy.Shares.Set(stake)
			state.AddBalance(vm.StakingContractAddr, new(big.Int).Add(short.Released, healthy.Released))

			for _, val := range []struct {
				can  *staking.Candidate
				addr common.NodeAddress
			}{{short, shortAddr}, {healthy, healthyAddr}} {
				must(stakingDB.SetCandidateStore(parentHash, val.addr, val.can))
				must(stakingDB.SetCanPowerStore(parentHash, val.addr, val.can))
				committed := *val.can.CandidateMutable
				// The queue uses the higher balance in the irreversible view.
				committed.Released = stake
				must(snap.PutBaseDB(staking.CanMutableKeyByAddr(val.addr), common.MustRlpEncode(&committed)))
			}
			validators := staking.ValidatorQueue{{NodeId: short.NodeId}, {NodeId: healthy.NodeId}}
			must(snap.PutBaseDB(staking.GetRoundIndexKey(), common.MustRlpEncode(staking.ValArrIndexQueue{{Start: size + 1, End: 2 * size}})))
			must(snap.PutBaseDB(staking.GetRoundValArrKey(size+1, 2*size), common.MustRlpEncode(validators)))
			epochSize := xutil.CalcBlocksEachEpoch()
			epochEnd := xutil.CalculateEpoch(height) * epochSize
			epochStart := epochEnd - epochSize + 1
			must(stakingDB.SetEpochValIndex(parentHash, staking.ValArrIndexQueue{{Start: epochStart, End: epochEnd}}))
			must(stakingDB.SetEpochValList(parentHash, epochStart, epochEnd, validators))
			must(sp.setWaitSlashingNodeList(height-1, parentHash, []*WaitSlashingNode{
				{NodeId: short.NodeId, Round: 1, CountBit: 1},
				{NodeId: healthy.NodeId, Round: 1, CountBit: 1},
			}))

			err = sp.BeginBlock(hash, header, state)
			if tc.wantErr != nil {
				if err != tc.wantErr {
					t.Fatalf("BeginBlock error = %v, want %v", err, tc.wantErr)
				}
				wantPaid := penalty
				if tc.stakeShortfall {
					wantPaid = common.Big0
				}
				if paid := state.GetBalance(vm.RewardManagerPoolAddr); paid.Cmp(wantPaid) != 0 {
					t.Fatalf("legacy path paid %s before returning the error, want %s", paid, wantPaid)
				}
				return
			}
			must(err)
			if paid := state.GetBalance(vm.RewardManagerPoolAddr); paid.Cmp(penalty) != 0 {
				t.Fatalf("reward pool received %s, want one penalty of %s", paid, penalty)
			}
			uncharged, err := stakingDB.GetCandidateStore(hash, shortAddr)
			must(err)
			if !uncharged.IsValid() || uncharged.Released.Cmp(short.Released) != 0 || uncharged.Shares.Cmp(short.Shares) != 0 {
				t.Fatalf("skipped candidate changed: %v", uncharged)
			}
			powerKey := staking.TallyPowerKey(short.ProgramVersion, short.Shares, short.StakingBlockNum, short.StakingTxIndex, short.NodeId)
			_, err = snap.Get(hash, powerKey)
			must(err)
			charged, err := stakingDB.GetCandidateStore(hash, healthyAddr)
			must(err)
			remaining := new(big.Int).Sub(stake, penalty)
			if charged.IsValid() || charged.Released.Cmp(remaining) != 0 || charged.Shares.Cmp(remaining) != 0 {
				t.Fatalf("healthy candidate was not fully penalized: %v", charged)
			}
			verifiers, err := stakingDB.GetEpochValListByBlockHash(hash, epochStart, epochEnd)
			must(err)
			if len(verifiers) != 1 || verifiers[0].NodeId != short.NodeId {
				t.Fatalf("want only the skipped candidate in the verifier list, got %v", verifiers)
			}
			freezeDuration, err := governance.GovernZeroProduceFreezeDuration(height, hash)
			must(err)
			freezeEpoch := xutil.CalculateEpoch(height) + freezeDuration
			freezeCount, err := stakingDB.GetUnStakeCountStore(hash, freezeEpoch)
			must(err)
			if freezeCount != 1 {
				t.Fatalf("want only the healthy candidate queued for recovery after freezing, got %d entries", freezeCount)
			}
			recovery, err := stakingDB.GetUnStakeItemStore(hash, freezeEpoch, 1)
			must(err)
			if recovery.NodeAddress != healthyAddr || !recovery.Recovery {
				t.Fatalf("want a recovery entry for the healthy candidate, got %+v", recovery)
			}
			pending, err := sp.getWaitSlashingNodeList(height, hash)
			must(err)
			if len(pending) != 0 {
				t.Fatalf("want both entries consumed, got %v", pending)
			}
		})
	}
}
