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

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/PlatONnetwork/PlatON-Go/x/gov"
	"github.com/PlatONnetwork/PlatON-Go/x/plugin"
	"math/big"
	"sort"
	"sync"
	"time"

	"github.com/PlatONnetwork/PlatON-Go/core/statsdb"

	"github.com/PlatONnetwork/PlatON-Go/metrics"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/consensus"
	"github.com/PlatONnetwork/PlatON-Go/core/snapshotdb"
	"github.com/PlatONnetwork/PlatON-Go/core/state"
	"github.com/PlatONnetwork/PlatON-Go/core/types"
	"github.com/PlatONnetwork/PlatON-Go/log"
)

var (
	errMakeStateDB = errors.New("make StateDB error")

	blockExecutedGauage = metrics.NewRegisteredGauge("cbft/gauage/block/executed", nil)
)

type BlockChainCache struct {
	*BlockChain
	stateDBCache  map[common.Hash]*stateDBCache  // key is header SealHash
	receiptsCache map[common.Hash]*receiptsCache // key is header SealHash
	stateDBMu     sync.RWMutex
	receiptsMu    sync.RWMutex

	executed sync.Map

	executeCh chan *executeTask
	quit      chan struct{}
}

type stateDBCache struct {
	stateDB  *state.StateDB
	blockNum uint64
}

type receiptsCache struct {
	receipts []*types.Receipt
	blockNum uint64
}

type executeTask struct {
	parent *types.Block
	block  *types.Block
	result chan error
}

func (pbc *BlockChainCache) CurrentBlock() *types.Block {
	block := pbc.Engine().CurrentBlock()
	if block != nil {
		return block
	}
	return pbc.currentBlock.Load().(*types.Block)
}

func (pbc *BlockChainCache) GetBlock(hash common.Hash, number uint64) *types.Block {
	var block *types.Block
	if cbft, ok := pbc.Engine().(consensus.Bft); ok {
		log.Trace("Find block in cbft", "hash", hash, "number", number)
		block = cbft.GetBlock(hash, number)
	}
	if block == nil {
		log.Trace("Cannot find block in cbft, try to find it in chain", "hash", hash, "number", number)
		block = pbc.getBlock(hash, number)
		if block == nil {
			log.Trace("Cannot find block in chain", "hash", hash, "number", number)
		}
	}
	return block
}

func (pbc *BlockChainCache) GetBlockInMemory(hash common.Hash, number uint64) *types.Block {
	var block *types.Block
	if cbft, ok := pbc.Engine().(consensus.Bft); ok {
		log.Trace("find block in cbft", "hash", hash, "number", number)
		block = cbft.GetBlockWithoutLock(hash, number)
	}
	if block == nil {
		log.Trace("cannot find block in cbft, try to find it in chain", "hash", hash, "number", number)
		block = pbc.getBlock(hash, number)
		if block == nil {
			log.Trace("cannot find block in chain", "hash", hash, "number", number)
		}
	}
	return block
}

func NewBlockChainCache(blockChain *BlockChain) *BlockChainCache {
	pbc := &BlockChainCache{}
	pbc.BlockChain = blockChain
	pbc.stateDBCache = make(map[common.Hash]*stateDBCache)
	pbc.receiptsCache = make(map[common.Hash]*receiptsCache)
	pbc.executeCh = make(chan *executeTask)
	pbc.quit = make(chan struct{})

	pbc.executeWG.Add(1)
	go pbc.executeLoop()

	return pbc
}

// Read the Receipt collection from the cache map.
func (bcc *BlockChainCache) ReadReceipts(sealHash common.Hash) []*types.Receipt {
	bcc.receiptsMu.RLock()
	defer bcc.receiptsMu.RUnlock()
	if obj, exist := bcc.receiptsCache[sealHash]; exist {
		return obj.receipts
	}
	return nil
}

// GetState returns a new mutable state based on a particular point in time.
func (bcc *BlockChainCache) GetState(header *types.Header) (*state.StateDB, error) {
	state, err := bcc.MakeStateDBByHeader(header)
	if err == nil {
		return state, nil
	} else {
		return bcc.StateAt(header.Root)
	}
}

// Read the StateDB instance from the cache map
func (pbc *BlockChainCache) ReadStateDB(sealHash common.Hash) *state.StateDB {
	pbc.stateDBMu.RLock()
	defer pbc.stateDBMu.RUnlock()
	if obj, exist := pbc.stateDBCache[sealHash]; exist {
		log.Debug("Read the StateDB instance from the cache map", "sealHash", sealHash)
		return obj.stateDB.Copy()
	}
	return nil
}

func (pbc *BlockChainCache) ReadOnlyStateDB(sealHash common.Hash) *state.StateDB {
	pbc.stateDBMu.RLock()
	defer pbc.stateDBMu.RUnlock()
	if obj, exist := pbc.stateDBCache[sealHash]; exist {
		log.Debug("Read the StateDB instance from the cache map", "sealHash", sealHash)
		return obj.stateDB
	}
	return nil
}

// Write Receipt to the cache
func (pbc *BlockChainCache) WriteReceipts(sealHash common.Hash, receipts []*types.Receipt, blockNum uint64) {
	pbc.receiptsMu.Lock()
	defer pbc.receiptsMu.Unlock()
	_, exist := pbc.receiptsCache[sealHash]
	if !exist {
		pbc.receiptsCache[sealHash] = &receiptsCache{receipts: receipts, blockNum: blockNum}
	}
}

// Write a StateDB instance to the cache
func (bcc *BlockChainCache) WriteStateDB(sealHash common.Hash, stateDB *state.StateDB, blockNum uint64) {
	bcc.stateDBMu.Lock()
	defer bcc.stateDBMu.Unlock()
	log.Info("Write a StateDB instance to the cache", "sealHash", sealHash, "blockNum", blockNum)
	if _, exist := bcc.stateDBCache[sealHash]; !exist {
		bcc.stateDBCache[sealHash] = &stateDBCache{stateDB: stateDB, blockNum: blockNum}
	}
}

// Read the Receipt collection from the cache map
func (bcc *BlockChainCache) clearReceipts(sealHash common.Hash) {
	bcc.receiptsMu.Lock()
	defer bcc.receiptsMu.Unlock()

	//var blockNum uint64
	if obj, exist := bcc.receiptsCache[sealHash]; exist {
		//blockNum = obj.blockNum
		log.Debug("Clear Receipts", "sealHash", sealHash, "number", obj.blockNum)
		delete(bcc.receiptsCache, sealHash)
	}
	//for hash, obj := range bcc.receiptsCache {
	//	if obj.blockNum < blockNum {
	//		delete(bcc.receiptsCache, hash)
	//	}
	//}
}

// Read the StateDB instance from the cache map
func (bcc *BlockChainCache) clearStateDB(sealHash common.Hash) {
	bcc.stateDBMu.Lock()
	defer bcc.stateDBMu.Unlock()

	if obj, exist := bcc.stateDBCache[sealHash]; exist {
		obj.stateDB.ClearReference()
		log.Debug("Clear StateDB", "sealHash", sealHash, "number", obj.blockNum)
		delete(bcc.stateDBCache, sealHash)
		//delete(pbc.stateDBCache, sealHash)
	}
	//for hash, obj := range bcc.stateDBCache {
	//	if obj.blockNum < blockNum {
	//		obj.stateDB.ClearReference()
	//		log.Debug("Clear StateDB", "sealHash", hash, "number", obj.blockNum)
	//		delete(bcc.stateDBCache, hash)
	//	}
	//}
}

// Get the StateDB instance of the corresponding block
func (bcc *BlockChainCache) MakeStateDB(block *types.Block) (*state.StateDB, error) {
	log.Info("Make stateDB", "hash", block.Hash(), "number", block.NumberU64(), "root", block.Root())
	return bcc.MakeStateDBByHeader(block.Header())
}

func (bcc *BlockChainCache) MakeStateDBByHeader(header *types.Header) (*state.StateDB, error) {
	// Read and copy the stateDB instance in the cache
	sealHash, number, root := header.SealHash(), header.Number.Uint64(), header.Root
	if state := bcc.ReadOnlyStateDB(sealHash); state != nil {
		statedb := state.NewStateDB()
		if number > 1 && !statedb.HadParent() {
			panic(fmt.Sprintf("parent is nil:%d", number))
		}

		return statedb, nil
	} else if state, err := bcc.StateAt(root); err == nil && state != nil {
		// Create a StateDB instance from the blockchain based on stateRoot
		return state, nil
	}
	log.Error("Make stateDB err")
	return nil, errMakeStateDB
}

// Get the StateDB instance of the corresponding block
func (bcc *BlockChainCache) ClearCache(block *types.Block) {
	baseNumber := block.NumberU64()
	if baseNumber < 1 {
		return
	}
	log.Debug("Clear cache", "baseBlockHash", block.Hash(), "baseBlockNumber", baseNumber)

	var sh sealHashSort
	bcc.executed.Range(func(key, value interface{}) bool {
		number := value.(uint64)
		if number < baseNumber-1 {
			sealHash := key.(common.Hash)
			sh = append(sh, &sealHashNumber{number: number, hash: sealHash})
		}
		return true
	})
	sort.Sort(sh)
	for _, s := range sh {
		log.Debug("Clear Cache block", "sealHash", s.hash, "number", s.number)
		bcc.clearReceipts(s.hash)
		bcc.clearStateDB(s.hash)
		bcc.executed.Delete(s.hash)
	}
}

func (bcc *BlockChainCache) Execute(block *types.Block, parent *types.Block) error {
	result := make(chan error)

	select {
	case <-bcc.quit:
		return fmt.Errorf("blockChainCache is stopped")
	case bcc.executeCh <- &executeTask{parent: parent, block: block, result: result}:
		return <-result
	}
}

func (bcc *BlockChainCache) executeLoop() {
	defer bcc.executeWG.Done()

	for {
		select {
		case task := <-bcc.executeCh:
			err := bcc.executeBlock(task.block, task.parent)
			task.result <- err
		case <-bcc.quit:
			log.Info("Stop cbft blockChainCache")
			return
		}
	}
}

func (bcc *BlockChainCache) executeBlock(block *types.Block, parent *types.Block) error {
	header := block.Header()
	key := header.SealHash()
	if number, ok := bcc.executed.Load(key); ok && number.(uint64) == block.NumberU64() {
		if err := header.ValidateWithdrawals(block.Withdrawals()); err != nil {
			return err
		}
		// SealHash covers neither the root nor the list. Any valid explicit
		// list is empty and requires Hawking, irrespective of its header root.
		if block.Withdrawals() == nil || bcc.chainConfig.IsHawking(header.Number) {
			return nil
		}
		bcc.stateDBMu.RLock()
		if entry := bcc.stateDBCache[key]; entry != nil {
			defer bcc.stateDBMu.RUnlock()
			st := entry.stateDB.NewStateDB()
			defer st.ClearParentReference()
			return validateWithdrawalFork(header, block.Withdrawals(), bcc.chainConfig, st)
		}
		bcc.stateDBMu.RUnlock()
		// Evicted after the executed lookup. Use the normal execution path.
	}

	log.Debug("Start execute block", "hash", block.Hash(), "number", block.Number(), "sealHash", block.Header().SealHash())
	state, err := bcc.MakeStateDB(parent)
	if err != nil {
		log.Error("BlockChainCache MakeStateDB failed", "err", err)
		return err
	}
	SenderCacher.RecoverFromBlock(types.MakeSigner(bcc.chainConfig, block.Number(), gov.NewGov(snapshotdb.Instance()).Gte150VersionState(state)), block)
	if err != nil {
		return errors.New("execute block error")
	}

	start := time.Now()
	elapse := time.Since(start)
	t := time.Now()
	//to execute
	//stats: 初始化执行区块数据存放对象
	common.InitExeBlockData(block.NumberU64())
	common.InitStatData(block.NumberU64(), block.Hash())

	receipts, err := bcc.ProcessDirectly(block, state, parent)
	log.Debug("Execute block", "number", block.Number(), "hash", block.Hash(), "stateRoot", block.Root().String(),
		"parentNumber", parent.Number(), "parentHash", parent.Hash(), "duration", time.Since(t), "makeState", elapse, "err", err)
	if err == nil {
		//save the receipts and state to consensusCache
		bcc.WriteReceipts(key, receipts, block.NumberU64())
		bcc.WriteStateDB(key, state, block.NumberU64())
		bcc.AddSealBlock(key, block.NumberU64())
		state.UpdateSnaps()

		//stats: 保存 ExeBlockData in snapshotDB

		exeBlockData := common.PopExeBlockData(block.NumberU64())
		exeBlockDataJson, _ := json.Marshal(exeBlockData)

		log.Debug("Execute block finished, write ExeBlockData", "number", block.NumberU64(), "exeBlockData", string(exeBlockDataJson))
		statsdb.Instance().WriteExeBlockData(block.Number(), exeBlockData)

		statData := common.PopStatData(block.NumberU64())
		processStatData(block.Number(), statData)
		statDataJson, _ := json.Marshal(statData)

		log.Debug("Execute block finished, write StatData", "number", block.NumberU64(), "statData", string(statDataJson))
		statsdb.Instance().WriteStatData(block.Number(), statData)

	} else {
		return fmt.Errorf("execute block error, err:%s", err.Error())
	}
	blockExecutedGauage.Update(common.Millis(time.Now()) - common.Millis(start))
	return nil
}

func (bcc *BlockChainCache) AddSealBlock(hash common.Hash, number uint64) {
	bcc.executed.Store(hash, number)
}

func (bcc *BlockChainCache) WriteBlock(block *types.Block) error {
	sealHash := block.Header().SealHash()
	state := bcc.ReadStateDB(sealHash)
	receipts := bcc.ReadReceipts(sealHash)

	if state == nil {
		log.Error("Write Block error, state is nil", "number", block.NumberU64(), "hash", block.Hash())
		return fmt.Errorf("write Block error, state is nil, number:%d, hash:%s", block.NumberU64(), block.Hash().String())
	} else if len(block.Transactions()) > 0 && len(receipts) == 0 {
		log.Error("Write Block error, block has transactions but receipts is nil", "number", block.NumberU64(), "hash", block.Hash())
		return fmt.Errorf("write Block error, block has transactions but receipts is nil, number:%d, hash:%s", block.NumberU64(), block.Hash().String())
	}

	// Different block could share same sealhash, deep copy here to prevent write-write conflict.
	var _receipts = make([]*types.Receipt, len(receipts))
	for i, receipt := range receipts {
		_receipts[i] = new(types.Receipt)
		*_receipts[i] = *receipt
	}
	// Commit block and state to database.
	//block.SetExtraData(extraData)
	log.Debug("Write extra data", "txs", len(block.Transactions()), "extra", len(block.ExtraData()))
	err := bcc.WriteBlockWithState(block, _receipts, nil, state, true, nil)
	if err != nil {
		log.Error("Failed writing block to chain", "hash", block.Hash(), "number", block.NumberU64(), "err", err)
		return fmt.Errorf("failed writing block to chain, number:%d, hash:%s, err:%s", block.NumberU64(), block.Hash().String(), err.Error())
	}

	log.Info("Successfully write new block", "hash", block.Hash(), "number", block.NumberU64())
	return nil
}

func (bcc *BlockChainCache) Stop() {
	log.Info("Stopping blockChain cache")
	close(bcc.quit)
}

type sealHashNumber struct {
	number uint64
	hash   common.Hash
}

type sealHashSort []*sealHashNumber

func (self sealHashSort) Len() int { return len(self) }
func (self sealHashSort) Swap(i, j int) {
	self[i], self[j] = self[j], self[i]
}
func (self sealHashSort) Less(i, j int) bool { return self[i].number < self[j].number }

func processStatData(blockNumber *big.Int, statData *common.StatData) {
	// 将 CandidateDeleted 转换成 Delete数组
	for key := range statData.CandidateDeleted {
		statData.Delete.Candidate = append(statData.Delete.Candidate, statData.CandidateDeleted[key])
	}

	// 将 CandidateChanged 转转成 Put数组
	stakingPlugin := plugin.StakingInstance()
	for key := range statData.CandidateChanged {
		if statData.CandidateDeleted[key] == nil {
			can, err := stakingPlugin.GetCandidateCompactInfo(statData.BlockHash, blockNumber.Uint64(), key)
			if nil != err {
				log.Error("ProcessStatData error, on getCandidateInfo", "blockHash", statData.BlockHash, "nodeAddress", key)
				fmt.Errorf("ProcessStatData error, on getCandidateInfo")
			} else {
				statData.Put.Candidate = append(statData.Put.Candidate, &common.Candidate{
					NodeId:              common.NodeID(can.NodeId),
					StakingAddress:      can.StakingAddress,
					BenefitAddress:      can.BenefitAddress,
					RewardPer:           can.RewardPer,
					NextRewardPer:       can.NextRewardPer,
					StakingTxIndex:      can.StakingTxIndex,
					ProgramVersion:      can.ProgramVersion,
					Status:              uint32(can.Status),
					StakingBlockNum:     can.StakingBlockNum,
					Shares:              can.Shares.ToInt(),
					Released:            can.Released.ToInt(),
					ReleasedHes:         can.ReleasedHes.ToInt(),
					RestrictingPlan:     can.RestrictingPlan.ToInt(),
					RestrictingPlanHes:  can.RestrictingPlanHes.ToInt(),
					ExternalId:          can.ExternalId,
					NodeName:            can.NodeName,
					Website:             can.Website,
					Details:             can.Details,
					DelegateTotal:       can.DelegateTotal.ToInt(),
					DelegateTotalHes:    can.DelegateTotalHes.ToInt(),
					DelegateRewardTotal: can.DelegateRewardTotal.ToInt(),
				})
			}
		}
	}
	// 删除消息中 CandidateDeleted 和 CandidateChanged
	statData.CandidateChanged, statData.CandidateDeleted = nil, nil
}
