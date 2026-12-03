package plugin

import (
	"math/big"
	"testing"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/hawkingaudit"
	"github.com/PlatONnetwork/PlatON-Go/common/mock"
	"github.com/PlatONnetwork/PlatON-Go/common/vm"
	"github.com/PlatONnetwork/PlatON-Go/core/snapshotdb"
	"github.com/PlatONnetwork/PlatON-Go/params"
	"github.com/PlatONnetwork/PlatON-Go/x/restricting"
	"github.com/PlatONnetwork/PlatON-Go/x/staking"
	"github.com/PlatONnetwork/PlatON-Go/x/xcom"
	"github.com/PlatONnetwork/PlatON-Go/x/xutil"
)

type recordingAccountState struct {
	xcom.StateDB
	observations []hawkingaudit.Observation
}

func TestAccountingAuditDiscardsUnpaidRewardWhenCandidateIsRemoved(t *testing.T) {
	params.GetEc(params.DefaultTestNet)
	for _, tc := range []struct {
		name      string
		immediate bool
	}{
		{name: "mature_unstake"},
		{name: "immediate_withdrawal", immediate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := mock.NewChain()
			defer chain.SnapDB.Clear()
			state := &recordingAccountState{StateDB: chain.StateDB}
			sk := &StakingPlugin{db: staking.NewStakingDBWithDB(chain.SnapDB)}
			rm := &RewardMgrPlugin{db: chain.SnapDB, stakingPlugin: sk}
			can, addr := newZeroDelegateCandidate(big.NewInt(7))
			can.StakingAddress = common.Address{3}
			can.StakingEpoch = 1
			if tc.immediate {
				can.ReleasedHes.SetInt64(50)
			} else {
				can.Released.SetInt64(50)
			}
			state.AddBalance(vm.StakingContractAddr, big.NewInt(50))
			hash := common.HexToHash("0x441")
			if err := chain.SnapDB.NewBlock(big.NewInt(1), common.ZeroHash, hash); err != nil {
				t.Fatal(err)
			}
			if err := sk.db.SetCandidateStore(hash, addr, can); err != nil {
				t.Fatal(err)
			}
			if err := rm.HandleDelegatePerReward(hash, 1, []*staking.Candidate{can}, state); err != nil {
				t.Fatal(err)
			}
			if tc.immediate {
				if err := sk.db.SetCanPowerStore(hash, addr, can); err != nil {
					t.Fatal(err)
				}
				if err := sk.db.AddAccountStakeRc(hash, can.StakingAddress); err != nil {
					t.Fatal(err)
				}
				if err := sk.WithdrewStaking(state, hash, big.NewInt(1), addr, can); err != nil {
					t.Fatal(err)
				}
			} else if err := sk.handleUnStake(state, 20, hash, 5, addr, can); err != nil {
				t.Fatal(err)
			}
			if _, err := sk.db.GetCandidateStore(hash, addr); err != snapshotdb.ErrNotFound {
				t.Fatalf("expected deleted candidate, got %v", err)
			}
			if len(state.observations) != 2 {
				t.Fatalf("expected a failed payout and a discard, got %+v", state.observations)
			}
			failed, discarded := state.observations[0].Reward, state.observations[1].Reward
			if failed == nil || discarded == nil || failed.Action != hawkingaudit.PayBenefit || failed.Paid || failed.Clears ||
				discarded.Action != hawkingaudit.DiscardReward || !discarded.Clears || discarded.Amount.Int64() != 7 ||
				discarded.Node != addr || discarded.StakingBlock != can.StakingBlockNum ||
				discarded.Operation != "unstake_candidate_removed" {
				t.Fatalf("unexpected reward observations: failed=%+v discarded=%+v", failed, discarded)
			}
		})
	}
}

func (*recordingAccountState) AccountingAuditEnabled() bool { return true }

func (s *recordingAccountState) RecordAccountingAudit(observation hawkingaudit.Observation) {
	s.observations = append(s.observations, observation)
}

func TestAccountingAuditRestrictingDebtIsLegitimate(t *testing.T) {
	plugin, db, from, recipient := setupRestrictingDebt(t)
	state := &recordingAccountState{StateDB: db}
	amount := big.NewInt(2e18)
	plans := []restricting.RestrictingPlan{{Epoch: 1, Amount: amount}}
	if err := plugin.AddRestrictingRecord(from, recipient, xutil.CalcBlocksEachEpoch()+10, common.ZeroHash, plans, state, RestrictingTxHash); err != nil {
		t.Fatal(err)
	}
	if err := plugin.releaseRestricting(1, 2, state); err != nil {
		t.Fatal(err)
	}
	if err := plugin.ReturnLockFunds(recipient, amount, state); err != nil {
		t.Fatal(err)
	}
	if got := state.GetBalance(recipient); got.Cmp(big.NewInt(4e18)) != 0 {
		t.Fatalf("paid %s, want both deposits", got)
	}
	if len(state.observations) != 0 {
		t.Fatalf("legitimate debt settlement was flagged: %+v", state.observations)
	}
}

func TestAccountingAuditRestrictingUnscheduledPrincipal(t *testing.T) {
	plugin, db, _, recipient := setupRestrictingDebt(t)
	state := &recordingAccountState{StateDB: db}
	key, info, err := plugin.mustGetRestrictingInfoByDecode(state, recipient)
	if err != nil {
		t.Fatal(err)
	}
	// Model a record that has lost its release obligations while the
	// principal is still in staking.
	info.NeedRelease.SetInt64(0)
	plugin.storeRestrictingInfo(state, key, info)
	amount := big.NewInt(2e18)
	if err := plugin.ReturnLockFunds(recipient, amount, state); err != nil {
		t.Fatal(err)
	}
	if len(state.observations) != 1 {
		t.Fatalf("observations: %+v", state.observations)
	}
	event := state.observations[0].Event
	if event.Kind != "restricting_principal_without_schedule" || event.Account != recipient.Hex() ||
		event.Discrepancy != amount.String() || state.GetBalance(recipient).Sign() != 0 {
		t.Fatalf("unexpected observation: %+v", event)
	}
}
