// Copyright 2021 The PlatON Network Authors
// This file is part of the PlatON-Go library.
//
// The PlatON-Go library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The PlatON-Go library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the PlatON-Go library. If not, see <http://www.gnu.org/licenses/>.

package plugin

import (
	"fmt"
	"math/big"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/mock"
	"github.com/PlatONnetwork/PlatON-Go/common/vm"
	"github.com/PlatONnetwork/PlatON-Go/core/snapshotdb"
	"github.com/PlatONnetwork/PlatON-Go/core/types"
	"github.com/PlatONnetwork/PlatON-Go/crypto"
	"github.com/PlatONnetwork/PlatON-Go/log"
	"github.com/PlatONnetwork/PlatON-Go/p2p/enode"
	"github.com/PlatONnetwork/PlatON-Go/params"
	"github.com/PlatONnetwork/PlatON-Go/rlp"
	"github.com/PlatONnetwork/PlatON-Go/x/gov"
	"github.com/PlatONnetwork/PlatON-Go/x/reward"
	"github.com/PlatONnetwork/PlatON-Go/x/staking"
	"github.com/PlatONnetwork/PlatON-Go/x/xutil"
)

func buildTestStakingData(epochStart, epochEnd uint64) (staking.ValidatorQueue, error) {
	validatorQueue := make(staking.ValidatorQueue, params.MaxValidators())
	for i := 0; i < 50; i++ {
		privateKey, err := crypto.GenerateKey()
		if nil != err {
			return nil, err
		}
		addr := crypto.PubkeyToNodeAddress(privateKey.PublicKey)
		nodeId := enode.PublicKeyToIDv0(&privateKey.PublicKey)
		canTmp := &staking.Candidate{
			CandidateBase: &staking.CandidateBase{
				NodeId:         nodeId,
				BenefitAddress: common.Address(addr),
				Description:    staking.Description{},
			},
			CandidateMutable: &staking.CandidateMutable{},
		}
		// Store Candidate Base info
		canBaseKey := staking.CanBaseKeyByAddr(addr)
		if val, err := rlp.EncodeToBytes(canTmp.CandidateBase); nil != err {
			return nil, err
		} else {
			if err := sndb.PutBaseDB(canBaseKey, val); nil != err {
				return nil, err
			}
		}

		// Store Candidate Mutable info
		canMutableKey := staking.CanMutableKeyByAddr(addr)
		if val, err := rlp.EncodeToBytes(canTmp.CandidateMutable); nil != err {
			return nil, err
		} else {
			if err := sndb.PutBaseDB(canMutableKey, val); nil != err {
				return nil, err
			}
		}
		if i < int(params.MaxValidators()) {
			v := &staking.Validator{
				NodeAddress:     addr,
				NodeId:          canTmp.NodeId,
				BlsPubKey:       canTmp.BlsPubKey,
				ProgramVersion:  canTmp.ProgramVersion,
				Shares:          canTmp.Shares,
				StakingBlockNum: canTmp.StakingBlockNum,
				StakingTxIndex:  canTmp.StakingTxIndex,
				ValidatorTerm:   0,
			}
			validatorQueue[i] = v
		}
	}
	verifierIndex := &staking.ValArrIndex{
		Start: epochStart,
		End:   epochEnd,
	}
	epochIndexArr := make(staking.ValArrIndexQueue, 0)
	epochIndexArr = append(epochIndexArr, verifierIndex)
	// current epoch start and end indexs
	epochIndex, err := rlp.EncodeToBytes(epochIndexArr)
	if nil != err {
		return nil, err
	}
	if err := sndb.PutBaseDB(staking.GetEpochIndexKey(), epochIndex); nil != err {
		return nil, err
	}
	epochArr, err := rlp.EncodeToBytes(validatorQueue)
	if nil != err {
		return nil, err
	}
	// Store Epoch validators
	if err := sndb.PutBaseDB(staking.GetEpochValArrKey(verifierIndex.Start, verifierIndex.End), epochArr); nil != err {
		return nil, err
	}
	return validatorQueue, nil
}

func TestRewardPlugin_CalcEpochReward(t *testing.T) {
	defer func() {
		snapshotdb.Instance().Clear()
	}()
	chain := mock.NewChain()
	defer chain.SnapDB.Clear()
	chain.SetHeaderTimeGenerate(func(time uint64) uint64 {
		return time + 1000
	})
	snapshotdb.SetDBBlockChain(chain)
	params.GetEc(params.DefaultTestNet)

	yearBalance := big.NewInt(1e18)
	SetYearEndCumulativeIssue(chain.StateDB, 0, yearBalance)
	SetYearEndBalance(chain.StateDB, 0, yearBalance)
	chain.StateDB.AddBalance(vm.RewardManagerPoolAddr, yearBalance)

	packageReward := new(big.Int)
	stakingReward := new(big.Int)
	var err error

	for i := 0; i < 3200; i++ {
		if err := chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
			plugin := new(RewardMgrPlugin)
			plugin.db = sdb
			if header.Number.Uint64() == 1 {
				packageReward, stakingReward, err = plugin.CalcEpochReward(hash, header, chain.StateDB)
				if err != nil {
					return err
				}
				log.Debug("packageReward and stakingReward", "packageReward", packageReward, "stakingReward", stakingReward)
				return nil
			}
			chain.StateDB.SubBalance(vm.RewardManagerPoolAddr, packageReward)
			if xutil.IsEndOfEpoch(header.Number.Uint64()) {
				chain.StateDB.SubBalance(vm.RewardManagerPoolAddr, stakingReward)
				packageReward, stakingReward, err = plugin.CalcEpochReward(hash, header, chain.StateDB)
				if err != nil {
					return err
				}
				log.Debug("packageReward and stakingReward", "packageReward", packageReward, "stakingReward", stakingReward)
				return nil
			}
			return nil
		}, nil, nil); err != nil {
			t.Error(err)
		}
	}
}

func TestRewardMgrPlugin_EndBlock(t *testing.T) {
	var plugin = RewardMgrInstance()
	StakingInstance()
	gov.InitGenesisGovernParam(common.ZeroHash, snapshotdb.Instance(), 2048)
	plugin.SetCurrentNodeID(nodeIdArr[0])
	chain := mock.NewChain()
	defer chain.SnapDB.Clear()
	packTime := int64(params.Interval() * uint64(millisecond))
	chain.SetHeaderTimeGenerate(func(b uint64) uint64 {
		return b + uint64(packTime)
	})
	mockDB := chain.StateDB
	snapshotdb.SetDBBlockChain(chain)

	defaultEc := *params.GetEc(params.DefaultTestNet)
	defer func() {
		params.ResetEconomicDefaultConfig(&defaultEc)
		snapshotdb.Instance().Clear()
	}()

	ec := params.GetEc(params.DefaultTestNet)
	ec.Common.AdditionalCycleTime = 3
	ec.Common.MaxEpochMinutes = 1
	ec.Common.MaxConsensusVals = 1

	accounts := make(map[common.Address]*big.Int)

	yearBalance := big.NewInt(1e18)
	SetYearEndCumulativeIssue(mockDB, 0, yearBalance)
	SetYearEndBalance(mockDB, 0, yearBalance)
	mockDB.AddBalance(vm.RewardManagerPoolAddr, yearBalance)

	validatorQueueList, err := buildTestStakingData(1, xutil.CalcBlocksEachEpoch())
	if nil != err {
		t.Fatalf("buildTestStakingData fail: %v", err)
	}
	rand.Seed(int64(time.Now().Nanosecond()))
	var packageReward *big.Int
	var stakingReward *big.Int
	// Cover the following scenarios
	// 1. Dynamically adjust the number of settlement cycles according to the average block production time
	// 2. The block production speed of the last settlement cycle is too fast, leading to the completion of increase issuance in advance
	// 3. The actual increase issuance time exceeds the expected increase issuance time
	for i := 0; i < int(xutil.CalcBlocksEachEpoch()*5); i++ {
		var currentHeader *types.Header

		if err := chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
			currentHeader = header
			if currentHeader.Number.Uint64() < xutil.CalcBlocksEachEpoch() {
				currentHeader.Time += uint64(packTime)
			} else if currentHeader.Number.Uint64() < xutil.CalcBlocksEachEpoch()*2 {
				currentHeader.Time -= uint64(rand.Int63n(packTime))
			} else {
				currentHeader.Time += uint64(packTime)
			}
			if err := plugin.EndBlock(common.ZeroHash, currentHeader, mockDB, nil); nil != err {
				t.Fatalf("call endBlock fail, err：%v", err)
			}
			return nil
		}, nil, nil); err != nil {
			t.Error(err)
		}

		if packageReward == nil {
			packageReward, err = LoadNewBlockReward(common.ZeroHash, plugin.db)
			if nil != err {
				t.Fatalf("call LoadNewBlockReward fail: %v", err)
			}
			stakingReward, err = LoadStakingReward(common.ZeroHash, plugin.db)
			if nil != err {
				t.Fatalf("call LoadStakingReward fail: %v", err)
			}
		}
		balance, ok := accounts[currentHeader.Coinbase]
		if !ok {
			balance = new(big.Int)
			accounts[currentHeader.Coinbase] = balance
		}
		balance.Add(balance, packageReward)
		assert.Equal(t, accounts[currentHeader.Coinbase], mockDB.GetBalance(currentHeader.Coinbase))

		if xutil.IsEndOfEpoch(currentHeader.Number.Uint64()) {
			everyValidatorReward := new(big.Int).Div(stakingReward, big.NewInt(int64(len(validatorQueueList))))
			for _, value := range validatorQueueList {
				balance := accounts[common.Address(value.NodeAddress)]
				if balance == nil {
					balance = new(big.Int)
					accounts[common.Address(value.NodeAddress)] = balance
				}
				balance.Add(balance, everyValidatorReward)
				assert.Equal(t, balance, mockDB.GetBalance(common.Address(value.NodeAddress)))
			}

			validatorQueueList, err = buildTestStakingData(currentHeader.Number.Uint64()+1, currentHeader.Number.Uint64()+xutil.CalcBlocksEachEpoch())
			if nil != err {
				t.Fatalf("buildTestStakingData fail: %v", err)
			}

			packageReward, err = LoadNewBlockReward(common.ZeroHash, plugin.db)
			if nil != err {
				t.Fatalf("call LoadNewBlockReward fail: %v", err)
			}
			stakingReward, err = LoadStakingReward(common.ZeroHash, plugin.db)
			if nil != err {
				t.Fatalf("call LoadStakingReward fail: %v", err)
			}
		}
	}
}

func TestIncreaseIssuance(t *testing.T) {
	var plugin = RewardMgrInstance()

	mockDB := buildStateDB(t)
	govInstance := gov.NewGov(snapshotdb.Instance())
	initIncreaseIssuanceRatio := params.IncreaseIssuanceRatio()
	gov.InitGenesisGovernParam(common.ZeroHash, snapshotdb.Instance(), 2048)

	thisYear, lastYear := uint32(1), uint32(0)

	genesisIssue := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
	SetYearEndCumulativeIssue(mockDB, 0, genesisIssue)

	lastIssue := GetHistoryCumulativeIssue(mockDB, lastYear)

	mockDB.AddBalance(vm.RestrictingContractAddr, genesisIssue)

	if err := plugin.increaseIssuance(thisYear, lastYear, mockDB, 1, common.ZeroHash); nil != err {
		t.Fatal(err)
	}

	newIssue := GetHistoryCumulativeIssue(mockDB, thisYear)

	increaseIssuanceRatio, err := govInstance.GovernIncreaseIssuanceRatio(1, common.ZeroHash)
	if nil != err {
		t.Fatal(err)
	}

	tmp := new(big.Int).Sub(newIssue, lastIssue)
	assert.Equal(t, increaseIssuanceRatio, initIncreaseIssuanceRatio)
	assert.Equal(t, tmp, new(big.Int).Div(new(big.Int).Mul(lastIssue, big.NewInt(int64(initIncreaseIssuanceRatio))), big.NewInt(int64(10000))))

	if plugin.isLessThanFoundationYear(thisYear) {
		mockDB.GetBalance(params.CDFAccount())
	} else {
		mockDB.GetBalance(params.CDFAccount())
		mockDB.GetBalance(params.PlatONFundAccount())
	}
}

func TestZeroIncreaseIssuance(t *testing.T) {
	var plugin = RewardMgrInstance()
	_, genesis, _ := newChainState()

	mockDB := buildStateDB(t)
	govInstance := gov.NewGov(snapshotdb.Instance())
	gov.InitGenesisGovernParam(common.ZeroHash, snapshotdb.Instance(), 2048)

	if err := snapshotdb.Instance().NewBlock(blockNumber, genesis.Hash(), common.ZeroHash); nil != err {
		t.Fatal(err)
	}
	defer func() {
		snapshotdb.Instance().Clear()
	}()

	if err := govInstance.SetGovernParam(gov.ModuleReward, gov.KeyIncreaseIssuanceRatio, "", "0", 0, common.ZeroHash); nil != err {
		t.Fatal(err)
	}

	thisYear, lastYear := uint32(1), uint32(0)

	genesisIssue := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
	SetYearEndCumulativeIssue(mockDB, 0, genesisIssue)

	lastIssue := GetHistoryCumulativeIssue(mockDB, lastYear)

	mockDB.AddBalance(vm.RestrictingContractAddr, genesisIssue)

	if err := plugin.increaseIssuance(thisYear, lastYear, mockDB, 1, common.ZeroHash); nil != err {
		t.Fatal(err)
	}

	newIssue := GetHistoryCumulativeIssue(mockDB, thisYear)

	increaseIssuanceRatio, err := govInstance.GovernIncreaseIssuanceRatio(1, common.ZeroHash)
	if nil != err {
		t.Fatal(err)
	}

	tmp := new(big.Int).Sub(newIssue, lastIssue)
	assert.Equal(t, increaseIssuanceRatio, uint16(0))
	assert.Equal(t, tmp.Uint64(), uint64(0))
}

func TestCDFAccountOneYearIncreaseIssuance(t *testing.T) {
	var plugin = RewardMgrInstance()

	mockDB := buildStateDB(t)

	gov.InitGenesisGovernParam(common.ZeroHash, snapshotdb.Instance(), 2048)

	thisYear, lastYear := uint32(1), uint32(0)

	genesisIssue := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
	SetYearEndCumulativeIssue(mockDB, 0, genesisIssue)

	lastIssue := GetHistoryCumulativeIssue(mockDB, lastYear)

	mockDB.AddBalance(vm.RestrictingContractAddr, genesisIssue)

	CDFAccountBalance := mockDB.GetBalance(params.CDFAccount())
	if err := plugin.increaseIssuance(thisYear, lastYear, mockDB, 1, common.ZeroHash); nil != err {
		t.Fatal(err)
	}

	newIssue := GetHistoryCumulativeIssue(mockDB, thisYear)

	currIssue := new(big.Int).Sub(newIssue, lastIssue)

	currCDFAccountBalance := new(big.Int).Sub(mockDB.GetBalance(params.CDFAccount()), CDFAccountBalance)
	rewardpoolIncr := percentageCalculation(currIssue, uint64(RewardPoolIncreaseRate))
	assert.Equal(t, currCDFAccountBalance, new(big.Int).Sub(currIssue, rewardpoolIncr))
}

func TestCDFAccountTenYearIncreaseIssuance(t *testing.T) {
	var plugin = RewardMgrInstance()

	mockDB := buildStateDB(t)

	gov.InitGenesisGovernParam(common.ZeroHash, snapshotdb.Instance(), 2048)

	thisYear, lastYear := uint32(10), uint32(0)

	genesisIssue := new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))
	SetYearEndCumulativeIssue(mockDB, 0, genesisIssue)

	lastIssue := GetHistoryCumulativeIssue(mockDB, lastYear)

	mockDB.AddBalance(vm.RestrictingContractAddr, genesisIssue)

	CDFAccountBalance := mockDB.GetBalance(params.CDFAccount())
	PlatONFundAccountBalance := mockDB.GetBalance(params.PlatONFundAccount())
	if err := plugin.increaseIssuance(thisYear, lastYear, mockDB, 1, common.ZeroHash); nil != err {
		t.Fatal(err)
	}

	newIssue := GetHistoryCumulativeIssue(mockDB, thisYear)

	currIssue := new(big.Int).Sub(newIssue, lastIssue)

	currCDFAccountBalance := new(big.Int).Sub(mockDB.GetBalance(params.CDFAccount()), CDFAccountBalance)
	currPlatONFundAccountBalance := new(big.Int).Sub(mockDB.GetBalance(params.PlatONFundAccount()), PlatONFundAccountBalance)

	lessBalance := new(big.Int).Sub(currIssue, percentageCalculation(currIssue, uint64(RewardPoolIncreaseRate)))
	assert.Equal(t, currCDFAccountBalance, percentageCalculation(lessBalance, uint64(AfterFoundationYearDeveloperRewardRate)))
	assert.Equal(t, currPlatONFundAccountBalance, percentageCalculation(lessBalance, uint64(AfterFoundationYearFoundRewardRate)))
}

func TestSaveRewardDelegateRewardPer(t *testing.T) {
	chain := mock.NewChain()

	defer chain.SnapDB.Clear()

	chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
		return nil
	}, nil, nil)
	chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
		return nil
	}, nil, nil)

	type delegateInfo struct {
		nodeID                                            enode.IDv0
		stakingNum                                        uint64
		currentReward, totalDelegateReward, totalDelegate *big.Int
	}

	delegateInfos := make([]delegateInfo, 0)
	for i := 0; i < 10; i++ {
		delegateInfos = append(delegateInfos, delegateInfo{
			nodeID:              nodeIdArr[0],
			stakingNum:          100,
			currentReward:       big.NewInt(100000000),
			totalDelegateReward: big.NewInt(1000000000),
			totalDelegate:       big.NewInt(1000000000),
		})
	}

	delegateInfos2 := make([]delegateInfo, 0)
	for i := 0; i < 10; i++ {
		delegateInfos2 = append(delegateInfos2, delegateInfo{
			nodeID:              nodeIdArr[1],
			stakingNum:          200,
			currentReward:       big.NewInt(200000000),
			totalDelegateReward: big.NewInt(2000000000),
			totalDelegate:       big.NewInt(2000000000),
		})
	}
	if err := chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
		for index, info := range delegateInfos {
			per := reward.NewDelegateRewardPer(uint64(index), info.currentReward, info.totalDelegate)
			if err := AppendDelegateRewardPer(hash, info.nodeID, info.stakingNum, per, sdb); err != nil {
				log.Error("call HandleDelegatePerReward fail AppendDelegateRewardPer", "err", err)
				return err
			}
		}

		for index, info := range delegateInfos2 {
			per := reward.NewDelegateRewardPer(uint64(index), info.currentReward, info.totalDelegate)
			if err := AppendDelegateRewardPer(hash, info.nodeID, info.stakingNum, per, sdb); err != nil {
				log.Error("call HandleDelegatePerReward fail AppendDelegateRewardPer", "err", err)
				return err
			}
		}
		return nil
	}, nil, nil); err != nil {
		t.Error(err)
		return
	}

	chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
		return nil
	}, nil, nil)

	list, err := getDelegateRewardPerList(chain.CurrentHeader().Hash(), delegateInfos2[0].nodeID, delegateInfos2[0].stakingNum, 0, 2000, chain.SnapDB)
	if err != nil {
		t.Error(err)
		return
	}
	for index, val := range list {
		if val.Epoch != uint64(index) {
			t.Error("epoch should be same ")
		}
		if val.Left.Cmp(big.NewInt(2000000000)) != 0 {
			t.Error("total amount should be same ")
		}
		if val.Reward.Cmp(big.NewInt(200000000)) != 0 {
			t.Error("Reward  should be same ")
		}
		if val.Delegate.Cmp(big.NewInt(2000000000)) != 0 {
			t.Error("Delegate per should be same ")
		}
	}

	if err := chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
		receive := make([]reward.DelegateRewardReceipt, 0)
		receive = append(receive, reward.DelegateRewardReceipt{Delegate: big.NewInt(2000000000), Epoch: 1})
		if err := UpdateDelegateRewardPer(hash, delegateInfos2[0].nodeID, delegateInfos2[0].stakingNum, receive, sdb); err != nil {
			return err
		}
		return nil
	}, nil, nil); err != nil {
		t.Error(err)
		return
	}

	list2, err := getDelegateRewardPerList(chain.CurrentHeader().Hash(), delegateInfos2[0].nodeID, delegateInfos2[0].stakingNum, 0, 2000, chain.SnapDB)
	if err != nil {
		t.Error(err)
		return
	}
	if list2[1].Epoch == 1 {
		t.Error("should be 2")
	}
}

func TestAllocatePackageBlock(t *testing.T) {
	privateKey, err := crypto.GenerateKey()
	if nil != err {
		panic(err)
	}
	delegateRewardAdd := crypto.PubkeyToAddress(privateKey.PublicKey)

	chain := mock.NewChain()
	defer chain.SnapDB.Clear()

	stkDB := staking.NewStakingDBWithDB(chain.SnapDB)
	index, queue, can, delegate := generateStk(1000, big.NewInt(params.LAT*3), 10)
	if err := chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
		if err := stkDB.SetEpochValIndex(hash, index); err != nil {
			return err
		}
		if err := stkDB.SetEpochValList(hash, index[0].Start, index[0].End, queue); err != nil {
			return err
		}
		if err := stkDB.SetCanBaseStore(hash, queue[0].NodeAddress, can.CandidateBase); err != nil {
			return err
		}
		if err := stkDB.SetCanMutableStore(hash, queue[0].NodeAddress, can.CandidateMutable); err != nil {
			return err
		}
		if err := stkDB.SetDelegateStore(hash, delegateRewardAdd, can.CandidateBase.NodeId, can.CandidateBase.StakingBlockNum, &delegate, true); err != nil {
			return err
		}
		return nil
	}, nil, nil); err != nil {
		t.Error(err)
		return
	}
	rm := &RewardMgrPlugin{
		db: chain.SnapDB,
		stakingPlugin: &StakingPlugin{
			db: staking.NewStakingDBWithDB(chain.SnapDB),
		},
	}
	rm.SetCurrentNodeID(can.NodeId)

	blockReward, stakingReward := big.NewInt(100000), big.NewInt(200000)
	chain.StateDB.AddBalance(vm.RewardManagerPoolAddr, big.NewInt(100000000000000))
	log.Debug("reward", "delegateRewardAdd", chain.StateDB.GetBalance(delegateRewardAdd), "delegateReward poll",
		chain.StateDB.GetBalance(vm.DelegateRewardPoolAddr), "can address", chain.StateDB.GetBalance(can.BenefitAddress), "reward_pool",
		chain.StateDB.GetBalance(vm.RewardManagerPoolAddr))

	for i := 0; i < int(xutil.CalcBlocksEachEpoch())-10; i++ {
		if err := chain.AddBlockWithSnapDB(false, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
			return nil
		}, nil, nil); err != nil {
			t.Error(err)
			return
		}
	}

	delegateReward := new(big.Int)
	for i := 0; i < 9; i++ {
		if err := chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
			if xutil.IsBeginOfEpoch(header.Number.Uint64()) {
				can.CandidateMutable.CleanCurrentEpochDelegateReward()
				if err := stkDB.SetCanMutableStore(hash, queue[0].NodeAddress, can.CandidateMutable); err != nil {
					return err
				}
			}
			if err := rm.AllocatePackageBlock(hash, header, blockReward, chain.StateDB); err != nil {
				return err
			}
			dr, _ := rm.CalDelegateRewardAndNodeReward(blockReward, can.RewardPer)
			delegateReward.Add(delegateReward, dr)
			if xutil.IsEndOfEpoch(header.Number.Uint64()) {
				verifierList, err := rm.AllocateStakingReward(header.Number.Uint64(), hash, stakingReward, chain.StateDB)
				if err != nil {
					return err
				}
				dr, _ := rm.CalDelegateRewardAndNodeReward(stakingReward, can.RewardPer)
				delegateReward.Add(delegateReward, dr)
				if err := rm.HandleDelegatePerReward(hash, header.Number.Uint64(), verifierList, chain.StateDB); err != nil {
					return err
				}
			}
			return nil
		}, nil, nil); err != nil {
			t.Error(err)
			return
		}
	}

	if err := chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
		if xutil.IsBeginOfEpoch(header.Number.Uint64()) {
			can.CandidateMutable.CleanCurrentEpochDelegateReward()
			if err := stkDB.SetCanMutableStore(hash, queue[0].NodeAddress, can.CandidateMutable); err != nil {
				return err
			}
		}
		if err := stkDB.SetEpochValList(hash, index[1].Start, index[1].End, queue); err != nil {
			return err
		}
		return nil
	}, nil, nil); err != nil {
		t.Error(err)
		return
	}

	for i := 0; i < 9; i++ {
		if err := chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
			if xutil.IsBeginOfEpoch(header.Number.Uint64()) {
				can.CandidateMutable.CleanCurrentEpochDelegateReward()
				if err := stkDB.SetCanMutableStore(hash, queue[0].NodeAddress, can.CandidateMutable); err != nil {
					return err
				}
			}
			dr, _ := rm.CalDelegateRewardAndNodeReward(blockReward, can.RewardPer)
			delegateReward.Add(delegateReward, dr)
			if err := rm.AllocatePackageBlock(hash, header, blockReward, chain.StateDB); err != nil {
				return err
			}
			return nil
		}, nil, nil); err != nil {
			t.Error(err)
			return
		}
	}
	if chain.StateDB.GetBalance(vm.DelegateRewardPoolAddr).Cmp(delegateReward) != 0 {
		t.Error("reward must same", "delegateReward", delegateReward, "balance", chain.StateDB.GetBalance(vm.DelegateRewardPoolAddr))
	}
}

func generateStk(rewardPer uint16, delegateTotal *big.Int, blockNumber uint64) (staking.ValArrIndexQueue, staking.ValidatorQueue, staking.Candidate, staking.Delegation) {
	var canMu staking.CandidateMutable
	canMu.Released = big.NewInt(10000)
	canMu.RewardPer = rewardPer
	canMu.DelegateTotal = delegateTotal
	canMu.CurrentEpochDelegateReward = delegateTotal

	var canBase staking.CandidateBase
	privateKey, err := crypto.GenerateKey()
	if nil != err {
		panic(err)
	}
	nodeID, add := enode.PublicKeyToIDv0(&privateKey.PublicKey), crypto.PubkeyToAddress(privateKey.PublicKey)
	canBase.BenefitAddress = add
	canBase.NodeId = nodeID
	canBase.StakingBlockNum = 100

	var delegation staking.Delegation
	delegation.Released = delegateTotal
	delegation.DelegateEpoch = uint32(xutil.CalculateEpoch(blockNumber))

	stakingValIndex := make(staking.ValArrIndexQueue, 0)
	stakingValIndex = append(stakingValIndex, &staking.ValArrIndex{
		Start: 0,
		End:   xutil.CalcBlocksEachEpoch(),
	})
	stakingValIndex = append(stakingValIndex, &staking.ValArrIndex{
		Start: xutil.CalcBlocksEachEpoch(),
		End:   xutil.CalcBlocksEachEpoch() * 2,
	})
	stakingValIndex = append(stakingValIndex, &staking.ValArrIndex{
		Start: xutil.CalcBlocksEachEpoch() * 2,
		End:   xutil.CalcBlocksEachEpoch() * 3,
	})
	stakingValIndex = append(stakingValIndex, &staking.ValArrIndex{
		Start: xutil.CalcBlocksEachEpoch() * 3,
		End:   xutil.CalcBlocksEachEpoch() * 4,
	})
	validatorQueue := make(staking.ValidatorQueue, 0)
	validatorQueue = append(validatorQueue, &staking.Validator{
		NodeId:          nodeID,
		NodeAddress:     common.NodeAddress(canBase.BenefitAddress),
		StakingBlockNum: canBase.StakingBlockNum,
	})

	return stakingValIndex, validatorQueue, staking.Candidate{CandidateBase: &canBase, CandidateMutable: &canMu}, delegation
}

func TestRewardMgrPlugin_GetDelegateReward(t *testing.T) {
	privateKey, err := crypto.GenerateKey()
	if nil != err {
		panic(err)
	}
	delegateRewardAdd := crypto.PubkeyToAddress(privateKey.PublicKey)

	chain := mock.NewChain()
	defer chain.SnapDB.Clear()

	stkDB := staking.NewStakingDBWithDB(chain.SnapDB)
	index, queue, can, delegate := generateStk(1000, big.NewInt(params.LAT*3), 10)
	chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
		if err := stkDB.SetEpochValIndex(hash, index); err != nil {
			return err
		}
		if err := stkDB.SetEpochValList(hash, index[0].Start, index[0].End, queue); err != nil {
			return err
		}
		if err := stkDB.SetCanBaseStore(hash, queue[0].NodeAddress, can.CandidateBase); err != nil {
			return err
		}
		if err := stkDB.SetCanMutableStore(hash, queue[0].NodeAddress, can.CandidateMutable); err != nil {
			return err
		}
		if err := stkDB.SetDelegateStore(hash, delegateRewardAdd, can.CandidateBase.NodeId, can.CandidateBase.StakingBlockNum, &delegate, true); err != nil {
			return err
		}
		return nil
	}, nil, nil)
	rm := &RewardMgrPlugin{
		db: chain.SnapDB,
		stakingPlugin: &StakingPlugin{
			db: staking.NewStakingDBWithDB(chain.SnapDB),
		},
	}
	rm.SetCurrentNodeID(can.NodeId)

	blockReward, stakingReward := big.NewInt(100000), big.NewInt(200000)
	chain.StateDB.AddBalance(vm.RewardManagerPoolAddr, big.NewInt(100000000000000))
	log.Debug("reward", "delegateRewardAdd", chain.StateDB.GetBalance(delegateRewardAdd), "delegateReward poll",
		chain.StateDB.GetBalance(vm.DelegateRewardPoolAddr), "can address", chain.StateDB.GetBalance(can.BenefitAddress), "reward_pool",
		chain.StateDB.GetBalance(vm.RewardManagerPoolAddr))
	for i := 0; i < int(xutil.CalcBlocksEachEpoch()); i++ {
		if err := chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
			if xutil.IsBeginOfEpoch(header.Number.Uint64()) {
				can.CandidateMutable.CleanCurrentEpochDelegateReward()
				if err := stkDB.SetCanMutableStore(hash, queue[0].NodeAddress, can.CandidateMutable); err != nil {
					return err
				}
			}

			if err := rm.AllocatePackageBlock(hash, header, blockReward, chain.StateDB); err != nil {
				return err
			}
			if xutil.IsEndOfEpoch(header.Number.Uint64()) {
				verifierList, err := rm.AllocateStakingReward(header.Number.Uint64(), hash, stakingReward, chain.StateDB)
				if err != nil {
					return err
				}
				if err := rm.HandleDelegatePerReward(hash, header.Number.Uint64(), verifierList, chain.StateDB); err != nil {
					return err
				}

				if err := stkDB.SetEpochValList(hash, index[xutil.CalculateEpoch(header.Number.Uint64())].Start, index[xutil.CalculateEpoch(header.Number.Uint64())].End, queue); err != nil {
					return err
				}
			}
			return nil
		}, nil, nil); err != nil {
			t.Error(err)
			return
		}
	}

	re, err := rm.GetDelegateReward(chain.CurrentHeader().Hash(), chain.CurrentHeader().Number.Uint64(), delegateRewardAdd, nil, chain.StateDB)
	if err != nil {
		t.Error(err)
		return
	}
	log.Debug("reward", "delegateRewardAdd", chain.StateDB.GetBalance(delegateRewardAdd), "delegateReward poll",
		chain.StateDB.GetBalance(vm.DelegateRewardPoolAddr), "can address", chain.StateDB.GetBalance(can.BenefitAddress), "reward_pool",
		chain.StateDB.GetBalance(vm.RewardManagerPoolAddr))
	log.Debug("get", "re", re, "in", re[0].Reward.ToInt())
}

func TestDelegateRewardPerUpdateAndAppend(t *testing.T) {
	chain := mock.NewChain()
	defer chain.SnapDB.Clear()
	if err := chain.AddBlockWithSnapDB(true, func(hash common.Hash, header *types.Header, sdb snapshotdb.DB) error {
		list := reward.NewDelegateRewardPerList()
		perLength := reward.DelegateRewardPerLength*2 + 800
		for i := 0; i < perLength; i++ {
			per := reward.NewDelegateRewardPer(uint64(i), big.NewInt(300), big.NewInt(300))
			list.Pers = append(list.Pers, per)
			if err := AppendDelegateRewardPer(common.ZeroHash, nodeID, 100, per, chain.SnapDB); err != nil {
				return err
			}
		}

		receiptLength := 1700
		tmp := make([]reward.DelegateRewardReceipt, 1700)
		receiptIndex := 800
		for i := 0; i < 1700; i++ {
			tmp[i] = reward.DelegateRewardReceipt{Epoch: uint64(receiptIndex + i), Delegate: big.NewInt(300)}
		}

		if err := UpdateDelegateRewardPer(common.ZeroHash, nodeID, 100, tmp, chain.SnapDB); err != nil {
			return err
		}

		per, err := getDelegateRewardPerList(common.ZeroHash, nodeID, 100, 0, 2800, chain.SnapDB)
		if err != nil {
			return err
		}
		if len(per) != perLength-receiptLength {
			return fmt.Errorf("per length is wrong,length :%v", len(per))
		}
		if per[len(per)-1].Epoch != uint64(perLength-1) {
			return fmt.Errorf("Epoch is wrong :%v", per[len(per)-1].Epoch)
		}
		if per[len(per)-1].Left.Cmp(big.NewInt(300)) != 0 {
			return fmt.Errorf("Left is wrong :%v", per[len(per)-1].Left)
		}
		if per[len(per)-1].Reward.Cmp(big.NewInt(300)) != 0 {
			return fmt.Errorf("total reward  is wrong :%v", per[len(per)-1].Reward)
		}

		return nil
	}, nil, nil); err != nil {
		t.Error(err)
		return
	}
}

func newZeroDelegateCandidate(reward *big.Int) (*staking.Candidate, common.NodeAddress) {
	key, err := crypto.GenerateKey()
	if err != nil {
		panic(err)
	}
	nodeID := enode.PublicKeyToIDv0(&key.PublicKey)
	addr := crypto.PubkeyToNodeAddress(key.PublicKey)
	return &staking.Candidate{
		CandidateBase: &staking.CandidateBase{
			NodeId:          nodeID,
			BenefitAddress:  crypto.PubkeyToAddress(key.PublicKey),
			StakingBlockNum: 1,
		},
		CandidateMutable: &staking.CandidateMutable{
			Shares:                     new(big.Int),
			Released:                   new(big.Int),
			ReleasedHes:                new(big.Int),
			RestrictingPlan:            new(big.Int),
			RestrictingPlanHes:         new(big.Int),
			DelegateTotal:              new(big.Int),
			DelegateTotalHes:           new(big.Int),
			DelegateRewardTotal:        new(big.Int),
			CurrentEpochDelegateReward: new(big.Int).Set(reward),
			RewardPer:                  1000,
			NextRewardPer:              1000,
		},
	}, addr
}

func TestHandleDelegatePerReward_ZeroDelegateClearsStoredReward(t *testing.T) {
	params.GetEc(params.DefaultTestNet)
	chain := mock.NewChain()
	defer chain.SnapDB.Clear()

	stkDB := staking.NewStakingDBWithDB(chain.SnapDB)
	rewardAmt := new(big.Int).Mul(big.NewInt(7), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	can, addr := newZeroDelegateCandidate(rewardAmt)
	chain.StateDB.AddBalance(vm.DelegateRewardPoolAddr, new(big.Int).Set(rewardAmt))
	if err := gov.NewGovDB(chain.SnapDB).AddActiveVersion(params.FORKVERSION_1_6_0, 0, chain.StateDB); err != nil {
		t.Fatal(err)
	}

	rm := &RewardMgrPlugin{
		db: chain.SnapDB,
		stakingPlugin: &StakingPlugin{
			db: stkDB,
		},
	}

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

	before := new(big.Int).Set(chain.StateDB.GetBalance(can.BenefitAddress))
	if err := rm.HandleDelegatePerReward(hash, 1, []*staking.Candidate{can}, chain.StateDB); err != nil {
		t.Fatal(err)
	}
	paid := new(big.Int).Sub(chain.StateDB.GetBalance(can.BenefitAddress), before)
	if paid.Cmp(rewardAmt) != 0 {
		t.Fatalf("first payout = %s, want %s", paid, rewardAmt)
	}

	stored, err := stkDB.GetCanMutableStore(hash, addr)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CurrentEpochDelegateReward.Cmp(big.NewInt(0)) != 0 {
		t.Fatalf("stored CurrentEpochDelegateReward = %s, want 0", stored.CurrentEpochDelegateReward)
	}
	if stored.DelegateRewardTotal.Sign() != 0 {
		t.Fatalf("DelegateRewardTotal = %s, want 0: the payout went to the benefit address", stored.DelegateRewardTotal)
	}

	reloaded, err := stkDB.GetCandidateStore(hash, addr)
	if err != nil {
		t.Fatal(err)
	}
	poolBefore := new(big.Int).Set(chain.StateDB.GetBalance(vm.DelegateRewardPoolAddr))
	if err := rm.HandleDelegatePerReward(hash, 1, []*staking.Candidate{reloaded}, chain.StateDB); err != nil {
		t.Fatal(err)
	}
	if chain.StateDB.GetBalance(vm.DelegateRewardPoolAddr).Cmp(poolBefore) != 0 {
		t.Fatalf("second settlement paid again, pool %s -> %s", poolBefore, chain.StateDB.GetBalance(vm.DelegateRewardPoolAddr))
	}
}

func TestHandleDelegatePerReward_ZeroDelegatePoolShortDoesNotClear(t *testing.T) {
	params.GetEc(params.DefaultTestNet)
	chain := mock.NewChain()
	defer chain.SnapDB.Clear()

	stkDB := staking.NewStakingDBWithDB(chain.SnapDB)
	rewardAmt := big.NewInt(1000)
	can, addr := newZeroDelegateCandidate(rewardAmt)
	if err := gov.NewGovDB(chain.SnapDB).AddActiveVersion(params.FORKVERSION_1_6_0, 0, chain.StateDB); err != nil {
		t.Fatal(err)
	}

	rm := &RewardMgrPlugin{
		db: chain.SnapDB,
		stakingPlugin: &StakingPlugin{
			db: stkDB,
		},
	}

	hash := common.HexToHash("0x02")
	if err := chain.SnapDB.NewBlock(big.NewInt(1), chain.CurrentHeader().ParentHash, hash); err != nil {
		t.Fatal(err)
	}
	if err := stkDB.SetCanMutableStore(hash, addr, can.CandidateMutable); err != nil {
		t.Fatal(err)
	}
	if err := rm.HandleDelegatePerReward(hash, 1, []*staking.Candidate{can}, chain.StateDB); err != nil {
		t.Fatalf("pool shortfall must not fail the block: %v", err)
	}
	stored, gerr := stkDB.GetCanMutableStore(hash, addr)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if stored.CurrentEpochDelegateReward.Cmp(rewardAmt) != 0 {
		t.Fatalf("reward cleared on failed payout: %s", stored.CurrentEpochDelegateReward)
	}
}

func TestHandleDelegatePerReward_ZeroDelegatePreHawkingKeepsStoredReward(t *testing.T) {
	params.GetEc(params.DefaultTestNet)
	chain := mock.NewChain()
	defer chain.SnapDB.Clear()

	stkDB := staking.NewStakingDBWithDB(chain.SnapDB)
	rewardAmt := big.NewInt(1000)
	can, addr := newZeroDelegateCandidate(rewardAmt)
	chain.StateDB.AddBalance(vm.DelegateRewardPoolAddr, new(big.Int).Set(rewardAmt))

	rm := &RewardMgrPlugin{
		db: chain.SnapDB,
		stakingPlugin: &StakingPlugin{
			db: stkDB,
		},
	}

	hash := common.HexToHash("0x03")
	if err := chain.SnapDB.NewBlock(big.NewInt(1), chain.CurrentHeader().ParentHash, hash); err != nil {
		t.Fatal(err)
	}
	if err := stkDB.SetCanMutableStore(hash, addr, can.CandidateMutable); err != nil {
		t.Fatal(err)
	}
	if err := rm.HandleDelegatePerReward(hash, 1, []*staking.Candidate{can}, chain.StateDB); err != nil {
		t.Fatal(err)
	}
	stored, err := stkDB.GetCanMutableStore(hash, addr)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CurrentEpochDelegateReward.Cmp(rewardAmt) != 0 {
		t.Fatalf("pre-Hawking must keep CurrentEpochDelegateReward, got %s", stored.CurrentEpochDelegateReward)
	}
	if chain.StateDB.GetBalance(can.BenefitAddress).Cmp(rewardAmt) != 0 {
		t.Fatalf("pre-Hawking still pays benefit, got %s", chain.StateDB.GetBalance(can.BenefitAddress))
	}
}

func TestHandleDelegatePerReward_ZeroDelegateClearsWhenChainConfigHawking(t *testing.T) {
	params.GetEc(params.DefaultTestNet)
	chain := mock.NewChain()
	defer chain.SnapDB.Clear()

	stkDB := staking.NewStakingDBWithDB(chain.SnapDB)
	rewardAmt := big.NewInt(1000)
	can, addr := newZeroDelegateCandidate(rewardAmt)
	chain.StateDB.AddBalance(vm.DelegateRewardPoolAddr, new(big.Int).Set(rewardAmt))

	rm := &RewardMgrPlugin{
		db: chain.SnapDB,
		stakingPlugin: &StakingPlugin{
			db: stkDB,
			chainConfig: &params.ChainConfig{
				PauliBlock:   big.NewInt(0),
				HawkingBlock: big.NewInt(0),
			},
		},
	}

	hash := common.HexToHash("0x04")
	if err := chain.SnapDB.NewBlock(big.NewInt(1), chain.CurrentHeader().ParentHash, hash); err != nil {
		t.Fatal(err)
	}
	if err := stkDB.SetCanBaseStore(hash, addr, can.CandidateBase); err != nil {
		t.Fatal(err)
	}
	if err := stkDB.SetCanMutableStore(hash, addr, can.CandidateMutable); err != nil {
		t.Fatal(err)
	}
	if err := rm.HandleDelegatePerReward(hash, 1, []*staking.Candidate{can}, chain.StateDB); err != nil {
		t.Fatal(err)
	}
	stored, err := stkDB.GetCanMutableStore(hash, addr)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CurrentEpochDelegateReward.Cmp(big.NewInt(0)) != 0 {
		t.Fatalf("chain-config Hawking must clear reward, got %s", stored.CurrentEpochDelegateReward)
	}
}
