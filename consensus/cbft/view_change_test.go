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

package cbft

import (
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/consensus/cbft/evidence"
	"github.com/PlatONnetwork/PlatON-Go/consensus/cbft/fetcher"
	"github.com/PlatONnetwork/PlatON-Go/consensus/cbft/network"
	"github.com/PlatONnetwork/PlatON-Go/consensus/cbft/protocols"
	"github.com/PlatONnetwork/PlatON-Go/consensus/cbft/rules"
	"github.com/PlatONnetwork/PlatON-Go/consensus/cbft/state"
	ctypes "github.com/PlatONnetwork/PlatON-Go/consensus/cbft/types"
	"github.com/PlatONnetwork/PlatON-Go/consensus/cbft/utils"
	"github.com/PlatONnetwork/PlatON-Go/consensus/cbft/validator"
	"github.com/PlatONnetwork/PlatON-Go/core/types"
	"github.com/PlatONnetwork/PlatON-Go/log"
)

type ViewChangeTestSuite struct {
	view          *testView
	blockOne      *types.Block
	blockOneQC    *protocols.BlockQuorumCert
	oldViewNumber uint64
}

func (suit *ViewChangeTestSuite) insertOneBlock() {
	for _, cbft := range suit.view.allCbft {
		insertBlock(cbft, suit.blockOne, suit.blockOneQC.BlockQC)
	}
}

func (suit *ViewChangeTestSuite) createEvPool(paths []string) {
	if len(paths) != len(suit.view.allNode) {
		panic("paths len err")
	}
	for i, path := range paths {
		pool, _ := evidence.NewBaseEvidencePool(path)
		suit.view.allCbft[i].evPool = pool
	}
}

func SetupViewChangeTestSuite(period uint64) *ViewChangeTestSuite {
	suit := new(ViewChangeTestSuite)
	suit.view = newTestView(false, period)
	suit.blockOne = NewBlockWithSign(suit.view.genesisBlock.Hash(), 1, suit.view.allNode[0])
	suit.blockOneQC = mockBlockQC(suit.view.allNode, suit.blockOne, 0, nil)
	suit.oldViewNumber = suit.view.firstCbft.state.ViewNumber()
	return suit
}

// Initiate viewChange
// Verify local viewChangeLen=1
func TestViewChangeBuild(t *testing.T) {
	suit := SetupViewChangeTestSuite(3000)
	time.Sleep((3000 + 200) * time.Millisecond)
	if suit.view.secondProposer().state.ViewChangeLen() != 1 {
		t.Error("fail")
	}
}

// Initiate viewChange
// Non-consensus nodes do not Initiate viewChange, check local viewChangeLen=0
func TestViewChangeBuildWithNotConsensus(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	period := uint64(3000)
	notConsensusNodes := mockNotConsensusNode(suit.view.nodeParams, 1, period)
	time.Sleep(time.Duration(period+200) * time.Millisecond)
	if notConsensusNodes[0].engine.state.ViewChangeLen() != 0 {
		t.Error("fail")
	}
}

// viewChange message basic check
// 1.Missing signed viewChange message
// 2.blockChange message that blockNumber does not match blockHash
// 3.Signature inconsistency with the certifier viewChange message
// 4.Proposal non-consensus node viewChange message
// 5.prepareQC forged viewChange message
// 6.prepareQC with blockNumber not zero is an empty viewChange message
// 7.Carrying prepareQC does not satisfy N-f
// 8.Epoch is larger than local
// 9.Epoch is smaller than local
func TestViewChangeCheckErr(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	notConsensusNodes := mockNotConsensusNode(suit.view.nodeParams, 4, testPeriod)
	errQC := mockErrBlockQC(notConsensusNodes, suit.view.genesisBlock, 0, nil)
	notEmpty := mockBlockQC(suit.view.allNode[0:1], suit.view.genesisBlock, 0, nil)
	suit.insertOneBlock()
	testcases := []struct {
		name string
		data *protocols.ViewChange
		err  error
	}{
		{
			name: "Missing signed viewChange message",
			data: mockViewChange(nil, suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(), suit.blockOne.Hash(),
				suit.blockOne.NumberU64(), suit.view.secondProposerIndex(), suit.blockOneQC.BlockQC),
		},
		{
			name: "blockChange message that blockNumber does not match blockHash",
			data: mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(),
				suit.blockOne.Hash(), suit.blockOne.NumberU64()+1, suit.view.secondProposerIndex(),
				suit.blockOneQC.BlockQC),
		},
		{
			name: "Signature inconsistency with the certifier viewChange message",
			data: mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(),
				suit.blockOne.Hash(), suit.blockOne.NumberU64(), suit.view.secondProposerIndex()+1,
				suit.blockOneQC.BlockQC),
		},
		{
			name: "Proposal non-consensus node viewChange message",
			data: mockViewChange(notConsensusNodes[0].engine.config.Option.BlsPriKey, suit.view.Epoch(),
				suit.view.secondProposer().state.ViewNumber(), suit.blockOne.Hash(),
				suit.blockOne.NumberU64(), suit.view.secondProposerIndex(), suit.blockOneQC.BlockQC),
		},
		{
			name: "prepareQC forged viewChange message",
			data: mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(),
				suit.blockOne.Hash(), suit.blockOne.NumberU64(), suit.view.secondProposerIndex(),
				errQC.BlockQC),
		},
		{
			name: "prepareQC is empty viewChange message",
			data: mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(),
				suit.blockOne.Hash(), suit.blockOne.NumberU64(),
				suit.view.secondProposerIndex(), nil),
		},
		{
			name: "prepareQC is not 2f+1 viewChange message",
			data: mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(),
				suit.blockOne.Hash(), suit.blockOne.NumberU64(),
				suit.view.secondProposerIndex(), notEmpty.BlockQC),
		},
		{
			name: "epoch big",
			data: mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch()+1, suit.view.secondProposer().state.ViewNumber(),
				suit.blockOne.Hash(), suit.blockOne.NumberU64(),
				suit.view.secondProposerIndex(), suit.blockOneQC.BlockQC),
		},
		{
			name: "epoch small",
			data: mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch()-1, suit.view.secondProposer().state.ViewNumber(),
				suit.blockOne.Hash(), suit.blockOne.NumberU64(),
				suit.view.secondProposerIndex(), suit.blockOneQC.BlockQC),
		},
	}
	for _, testcase := range testcases {
		if err := suit.view.firstProposer().OnViewChange(suit.view.secondProposer().Node().ID().String(), testcase.data); err == nil {
			t.Errorf("CASE:%s is failefd", testcase.name)
		} else {
			fmt.Println(err.Error())
		}
	}
}

// Block and HighestQCBlock local consistent viewChange message
// Verification passed, ViewChangeLen=1
func TestViewChangeCheckCorrect(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	suit.insertOneBlock()
	viewChange := mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(),
		suit.blockOne.Hash(), suit.blockOne.NumberU64(), suit.view.secondProposerIndex(), suit.blockOneQC.BlockQC)
	if err := suit.view.firstProposer().OnViewChange(suit.view.secondProposer().Node().ID().String(), viewChange); err != nil {
		t.Fatal(err.Error())
	}
	if suit.view.firstProposer().state.ViewChangeLen() != 1 {
		t.Error("fail")
	}
}

// prepareQC with blockNumber zero is an empty viewChange message
// Verification passed, ViewChangeLen=1
func TestViewChangeCheckZero(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	viewChange := mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(),
		suit.view.genesisBlock.Hash(), suit.view.genesisBlock.NumberU64(), suit.view.secondProposerIndex(), nil)
	if err := suit.view.firstProposer().OnViewChange(suit.view.secondProposer().Node().ID().String(), viewChange); err != nil {
		t.Fatal(err.Error())
	}
	if 1 != suit.view.firstProposer().state.ViewChangeLen() {
		t.Error("fail")
	}
}

// prepareQC with blockNumber zero is not empty viewChange message
// Verification passed, ViewChangeLen=1
func TestViewChangeCheckZeroPrepareQCNotNil(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	suit.view.setBlockQC(9, suit.view.allNode[0])
	_, h := suit.view.firstProposer().HighestQCBlockBn()
	notConsensusNodes := mockNotConsensusNode(suit.view.nodeParams, 4, testPeriod)
	block := NewBlockWithSign(h, 12, suit.view.allNode[1])
	errQC := mockErrBlockQC(notConsensusNodes, block, 8, nil)
	errViewChange := mockViewChange(suit.view.firstProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(),
		h, 0, suit.view.firstProposerIndex(), errQC.BlockQC)
	if err := suit.view.firstProposer().OnViewChange(suit.view.secondProposer().Node().ID().String(), errViewChange); err == nil {
		t.Fatal("fail")
	}
}

// Block leads the local HighestQCBlock viewChange message
// Verification passed, ViewChangeLen=1
func TestViewChangeLeadHighestQCBlock(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	block2 := NewBlockWithSign(suit.blockOne.Hash(), 2, suit.view.allNode[0])
	block2QC := mockBlockQC(suit.view.allNode, block2, 1, suit.blockOneQC.BlockQC)
	suit.insertOneBlock()
	suit.view.firstProposer().insertQCBlock(block2, block2QC.BlockQC)
	viewChange := mockViewChange(suit.view.firstProposerBlsKey(), suit.view.Epoch(), suit.view.firstProposer().state.ViewNumber(), block2.Hash(),
		block2.NumberU64(), suit.view.firstProposerIndex(), block2QC.BlockQC)
	if err := suit.view.secondProposer().OnViewChange(suit.view.firstProposer().Node().ID().String(), viewChange); err != nil {
		t.Fatal(err.Error())
	}
	if 1 != suit.view.secondProposer().state.ViewChangeLen() {
		t.Error("fail")
	}
}

// Block behind the local HighestQCBlock viewChange message
// Verification passed, ViewChangeLen=1
func TestViewChangeBehindHighestQCBlock(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	block2 := NewBlockWithSign(suit.blockOne.Hash(), 2, suit.view.allNode[0])
	block2QC := mockBlockQC(suit.view.allNode, block2, 1, suit.blockOneQC.BlockQC)
	suit.insertOneBlock()
	suit.view.secondProposer().insertQCBlock(block2, block2QC.BlockQC)
	viewChange := mockViewChange(suit.view.firstProposerBlsKey(), suit.view.Epoch(), suit.view.firstProposer().state.ViewNumber(), suit.blockOne.Hash(),
		suit.blockOne.NumberU64(), suit.view.firstProposerIndex(), suit.blockOneQC.BlockQC)
	if err := suit.view.secondProposer().OnViewChange(suit.view.firstProposer().Node().ID().String(), viewChange); err != nil {
		t.Fatal(err.Error())
	}
	if 1 != suit.view.secondProposer().state.ViewChangeLen() {
		t.Error("fail")
	}
}

// viewNumber is less than the current viewNumber
// The verification fails, ViewChangeLen=0
func TestViewChangeViewNumberBehind(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	suit.insertOneBlock()
	suit.view.secondProposer().state.ResetView(1, 2)
	viewChange := mockViewChange(suit.view.firstProposerBlsKey(), suit.view.Epoch(), suit.view.firstProposer().state.ViewNumber(), suit.blockOne.Hash(),
		suit.blockOne.NumberU64(), suit.view.firstProposerIndex(), suit.blockOneQC.BlockQC)
	if err := suit.view.secondProposer().OnViewChange(suit.view.firstProposer().Node().ID().String(), viewChange); err == nil {
		t.Fatal("FAIL")
	} else if err.Error() != "viewNumber too low(local:2, msg:0)" {
		t.Fatal(err.Error())
	}
	if 0 != suit.view.secondProposer().state.ViewChangeLen() {
		t.Error("fail")
	}
}

// viewNumber is greater than the current viewNumber
// The verification fails, ViewChangeLen=0
func TestViewChangeViewNumberLead(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	suit.insertOneBlock()
	viewChange := mockViewChange(suit.view.firstProposerBlsKey(), suit.view.Epoch(), suit.view.firstProposer().state.ViewNumber()+1, suit.blockOne.Hash(),
		suit.blockOne.NumberU64(), suit.view.firstProposerIndex(), suit.blockOneQC.BlockQC)
	if err := suit.view.secondProposer().OnViewChange(suit.view.firstProposer().Node().ID().String(), viewChange); err == nil {
		t.Fatal("FAIL")
	} else {
		if err.Error() != "viewNumber higher than local(local:0, msg:1)" {
			t.Fatal("fail:", err)
		}
	}
	if suit.view.secondProposer().state.ViewChangeLen() != 0 {
		t.Fatalf("fail,secondProposer viewChangeLen %d", suit.view.secondProposer().state.ViewChangeLen())
	}
}

func TestViewChangeFetchAcrossEpoch(t *testing.T) {
	const epoch = state.DefaultEpoch
	_, keys, validators := GenerateCbftNode(4)
	base := NewBlock(common.Hash{}, 0)
	missing := NewBlock(base.Hash(), 1)
	votes := make(map[uint32]*protocols.PrepareVote)
	for i, key := range keys {
		votes[uint32(i)] = mockPrepareVote(key, epoch, 0, 0, uint32(i), missing.Hash(), missing.NumberU64(), nil)
	}
	qc := mockPrepareQC(uint32(len(validators)), votes)
	require.NotNil(t, qc)
	invalidQC := *qc
	invalidQC.Signature = ctypes.Signature{}
	malformedQC := *qc
	malformedQC.ValidatorSet = &utils.BitArray{Bits: qc.ValidatorSet.Size()}
	for _, test := range []struct {
		name        string
		msgEpoch    uint64
		poolEpoch   uint64
		qc          *ctypes.QuorumCert
		wantFetch   bool
		badViewSign bool
	}{
		{name: "next epoch with current QC", msgEpoch: epoch + 1, poolEpoch: epoch, qc: qc, wantFetch: true},
		{name: "invalid current QC", msgEpoch: epoch + 1, poolEpoch: epoch, qc: &invalidQC},
		{name: "malformed current QC bitmap", msgEpoch: epoch + 1, poolEpoch: epoch, qc: &malformedQC},
		{name: "missing QC", msgEpoch: epoch + 1, poolEpoch: epoch},
		{name: "distant epoch", msgEpoch: epoch + 2, poolEpoch: epoch, qc: qc},
		{name: "known next epoch requires a valid signature", msgEpoch: epoch + 1, poolEpoch: epoch + 1, qc: qc, badViewSign: true},
		{name: "same epoch with a valid signature", msgEpoch: epoch, poolEpoch: epoch, qc: qc, wantFetch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			view := state.NewViewState(10000, nil)
			view.ResetView(epoch, 0)
			view.SetHighestQCBlock(base)
			pool := validator.NewValidatorPool(validator.NewStaticAgency(validators), 0, test.poolEpoch, validators[0].Node.ID())
			engine := &Cbft{
				state:         view,
				validatorPool: pool,
				safetyRules:   rules.NewSafetyRules(view, nil, nil, pool),
				fetcher:       fetcher.NewFetcher(),
				log:           log.New(),
			}
			engine.network = network.NewEngineManger(engine)
			engine.fetcher.Start()
			t.Cleanup(engine.fetcher.Stop)

			msg := mockViewChange(keys[0], test.msgEpoch, 1, missing.Hash(), missing.NumberU64(), 0, test.qc)
			if test.badViewSign {
				msg.Signature = ctypes.Signature{}
			}
			err := engine.OnViewChange("peer", msg)
			require.Error(t, err)
			if test.badViewSign {
				require.IsType(t, authFailedError{}, err)
			}
			require.Equal(t, uint64(epoch), view.Epoch())
			require.Zero(t, view.ViewChangeLen())

			// The fetcher registers tasks asynchronously. Wait until a task
			// enqueued after OnViewChange has been registered and removed.
			engine.fetcher.AddTask("barrier", func(ctypes.Message) bool { return true }, func(ctypes.Message) {}, nil)
			require.Eventually(t, func() bool {
				return engine.fetcher.MatchTask("barrier", &protocols.QCBlockList{})
			}, time.Second, 5*time.Millisecond)
			if test.wantFetch {
				require.Equal(t, 1, engine.fetcher.Len())
			} else {
				require.Zero(t, engine.fetcher.Len())
			}
		})
	}
}

// Received a viewChange message that has been processed
// Verification passed, ViewChangeLen unchanged
func TestCheckCorrectViewChangeRepeat(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	suit.insertOneBlock()
	viewChange := mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(), suit.blockOne.Hash(),
		suit.blockOne.NumberU64(), suit.view.secondProposerIndex(), suit.blockOneQC.BlockQC)

	if err := suit.view.firstProposer().OnViewChange(suit.view.secondProposer().Node().ID().String(), viewChange); err != nil {
		t.Fatal(err.Error())
	}
	if err := suit.view.firstProposer().OnViewChange(suit.view.secondProposer().Node().ID().String(), viewChange); err != nil {
		t.Fatal(err.Error())
	}
	if 1 != suit.view.firstProposer().state.ViewChangeLen() {
		t.Error("fail")
	}
}

// The same person, viewChange message based on different blocks
// The verification fails, and the error of returning double viewChange is returned.
func TestViewChangeRepeatWithDifBlock(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	paths := createPaths(len(suit.view.allCbft), t)
	defer removePaths(paths)
	suit.createEvPool(paths)
	suit.insertOneBlock()
	viewChange1 := mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(),
		suit.blockOne.Hash(), suit.blockOne.NumberU64(), suit.view.secondProposerIndex(), suit.blockOneQC.BlockQC)
	viewChange2 := mockViewChange(suit.view.secondProposerBlsKey(), suit.view.Epoch(), suit.view.secondProposer().state.ViewNumber(),
		suit.view.genesisBlock.Hash(), suit.view.genesisBlock.NumberU64(), suit.view.secondProposerIndex(), nil)
	if err := suit.view.firstProposer().OnViewChange(suit.view.secondProposer().Node().ID().String(), viewChange1); err != nil {
		t.Fatal(err.Error())
	}
	if err := suit.view.firstProposer().OnViewChange(suit.view.secondProposer().Node().ID().String(), viewChange2); err == nil {
		t.Fatal("fail")
	} else {
		reg := regexp.MustCompile(`DuplicateViewChangeEvidence`)
		if len(reg.FindAllString(err.Error(), -1)) == 0 {
			t.Fatal(err.Error())
		}
	}
	if 1 != suit.view.firstProposer().state.ViewChangeLen() {
		t.Error("fail")
	}
}

// Non-consensus nodes receive viewChange
// Verification pass
func TestViewChangeNotConsensus(t *testing.T) {
	suit := SetupViewChangeTestSuite(10000)
	notConsensusNodes := mockNotConsensusNode(suit.view.nodeParams, 1, testPeriod)
	suit.insertOneBlock()
	viewChange := mockViewChange(suit.view.firstProposerBlsKey(), suit.view.Epoch(), suit.view.firstProposer().state.ViewNumber(), suit.blockOne.Hash(),
		suit.blockOne.NumberU64(), suit.view.firstProposerIndex(), suit.blockOneQC.BlockQC)
	if err := notConsensusNodes[0].engine.OnViewChange(suit.view.firstProposer().Node().ID().String(), viewChange); err != nil {
		t.Error(err.Error())
	}
}
