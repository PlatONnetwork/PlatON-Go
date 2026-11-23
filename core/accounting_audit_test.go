package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/hawkingaudit"
	cvm "github.com/PlatONnetwork/PlatON-Go/common/vm"
	"github.com/PlatONnetwork/PlatON-Go/core/rawdb"
	"github.com/PlatONnetwork/PlatON-Go/core/types"
	"github.com/PlatONnetwork/PlatON-Go/crypto"
	"github.com/PlatONnetwork/PlatON-Go/ethdb"
	"github.com/PlatONnetwork/PlatON-Go/ethdb/leveldb"
	"github.com/PlatONnetwork/PlatON-Go/internal/syncx"
	"github.com/PlatONnetwork/PlatON-Go/trie"
	"github.com/prometheus/tsdb/fileutil"
)

func TestAccountingAuditCanonicalRewardPayments(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	audit := newAccountingAudit(db, path)
	stage := func(block *types.Block, observation hawkingaudit.Observation) {
		t.Helper()
		batch := db.NewBatch()
		if err := audit.stage(batch, block, []hawkingaudit.Observation{observation}); err != nil {
			t.Fatal(err)
		}
		if err := batch.Write(); err != nil {
			t.Fatal(err)
		}
	}
	flush := func(height uint64) {
		t.Helper()
		if _, err := audit.flushPending(height, nil); err != nil {
			t.Fatal(err)
		}
	}
	block := func(height int64, extra byte) *types.Block {
		return types.NewBlockWithHeader(&types.Header{Number: big.NewInt(height), Extra: []byte{extra}})
	}
	node := common.NodeAddress(common.HexToAddress("0x10"))
	benefit := common.HexToAddress("0x20")
	payment := hawkingaudit.RewardUpdate{
		Node: node, StakingBlock: 1, Benefit: benefit, Action: hawkingaudit.PayBenefit,
		Operation: "epoch_benefit_payout", Amount: big.NewInt(7), Paid: true,
	}
	first := block(10, 0)
	orphan := block(10, 1)
	stage(first, hawkingaudit.Observation{Phase: hawkingaudit.EndBlock, Reward: &payment})
	marker, err := json.Marshal(rewardAuditMarker{Paid: "1000"})
	if err != nil {
		t.Fatal(err)
	}
	markerKey := rewardAuditKey{node: node, stakingBlock: 1}
	if err := db.Put(auditBlockKey(markerKey.prefix(legacyAuditRewardPrefix), 10, orphan.Hash()), marker); err != nil {
		t.Fatal(err)
	}
	stage(orphan, hawkingaudit.Observation{Phase: hawkingaudit.EndBlock, Event: hawkingaudit.Event{Kind: "orphan_only"}})
	rawdb.WriteCanonicalHash(db, first.Hash(), 10)
	flush(10)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a first legitimate payment should not be written: %v", err)
	}

	audit = newAccountingAudit(db, path)
	second := block(11, 0)
	repeated := payment
	repeated.Clears = true
	repeated.Amount = big.NewInt(10)
	hash := common.HexToHash("0x31")
	stage(second, hawkingaudit.Observation{Phase: hawkingaudit.Transaction, TxHash: hash, Reward: &repeated})
	flush(10)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a queued candidate block was written: %v", err)
	}
	rawdb.WriteCanonicalHash(db, second.Hash(), 11)

	badPath := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(badPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	audit = newAccountingAudit(db, filepath.Join(badPath, "audit.jsonl"))
	if _, err := audit.flushPending(11, nil); err == nil {
		t.Fatal("expected a report write error")
	}
	audit = newAccountingAudit(db, path)
	flush(11)

	third := block(12, 0)
	stage(third, hawkingaudit.Observation{Phase: hawkingaudit.EndBlock, Reward: &payment})
	rawdb.WriteCanonicalHash(db, third.Hash(), 12)
	flush(12)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var event hawkingaudit.Event
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatalf("expected one event, got %s: %v", data, err)
	}
	if event.Kind != "delegate_reward_duplicate_payment" || event.Discrepancy != "7" ||
		event.Amount != "10" || event.BlockHash != second.Hash() || event.TxHash != hash.Hex() ||
		event.PriorSettlement == nil || event.PriorSettlement.BlockHash != first.Hash() {
		t.Fatalf("unexpected event %+v", event)
	}
}

func TestAccountingAuditRewardDiscardRequiresFailedPayout(t *testing.T) {
	reward := &hawkingaudit.RewardUpdate{Action: hawkingaudit.PayBenefit, Amount: big.NewInt(7), Available: "1"}
	failed := hawkingaudit.Position{BlockNumber: 10, Phase: hawkingaudit.EndBlock}
	marker, event := (rewardAuditMarker{}).observe(reward, failed)
	if event.Kind != "" {
		t.Fatalf("a pending reward was reported as discarded: %+v", event)
	}
	clear := *reward
	clear.Action, clear.Clears = hawkingaudit.DiscardReward, true
	reset := hawkingaudit.Position{BlockNumber: 11, Phase: hawkingaudit.BeginBlock}
	after, event := marker.observe(&clear, reset)
	if after != (rewardAuditMarker{}) || event.Kind != "delegate_reward_unpaid_and_cleared" ||
		event.Discrepancy != "7" || event.PriorSettlement == nil || *event.PriorSettlement != failed {
		t.Fatalf("unpaid clear: marker=%+v, event=%+v", after, event)
	}
	reward.Paid = true
	marker, event = marker.observe(reward, failed)
	if event.Kind != "" {
		t.Fatalf("late first payout: %+v", event)
	}
	_, event = marker.observe(&clear, reset)
	if event.Kind != "" {
		t.Fatalf("clearing an already paid reward: %+v", event)
	}
}

func TestAccountingAuditRewardSettlementToPool(t *testing.T) {
	first := hawkingaudit.Position{BlockNumber: 10, Phase: hawkingaudit.EndBlock}
	penalty := hawkingaudit.Position{BlockNumber: 11, Phase: hawkingaudit.Transaction}
	poolPayment := hawkingaudit.RewardUpdate{
		Benefit: cvm.DelegateRewardPoolAddr, Action: hawkingaudit.PayBenefit,
		Amount: big.NewInt(7), Operation: "epoch_benefit_payout", Paid: true,
	}
	marker, event := (rewardAuditMarker{}).observe(&poolPayment, first)
	if event.Kind != "" || marker.Paid != "7" || marker.Payment == nil || *marker.Payment != first {
		t.Fatalf("settlement to pool = %+v, event = %+v", marker, event)
	}
	payment := poolPayment
	payment.Benefit = common.Address{2}
	payment.Amount = big.NewInt(10)
	payment.Operation, payment.Clears = "slashing_benefit_payout", true
	cleared, event := marker.observe(&payment, penalty)
	if cleared != (rewardAuditMarker{}) || event.Kind != "delegate_reward_duplicate_payment" ||
		event.Discrepancy != "7" || event.PriorSettlement == nil || *event.PriorSettlement != first {
		t.Fatalf("carry-over paid after penalty, marker = %+v, event = %+v", cleared, event)
	}
	poolPayment.Paid = false
	failed, event := (rewardAuditMarker{}).observe(&poolPayment, first)
	if failed != (rewardAuditMarker{}) || event.Kind != "" {
		t.Fatalf("failed pool settlement = %+v, event = %+v", failed, event)
	}
}

func TestAccountingAuditPreservesQueueWhenCanonicalHashUnavailable(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	audit := newAccountingAudit(db, path)
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(10)})
	observation := hawkingaudit.Observation{
		Phase: hawkingaudit.EndBlock, Event: hawkingaudit.Event{Kind: "test_discrepancy"},
	}
	batch := db.NewBatch()
	if err := audit.stage(batch, block, []hawkingaudit.Observation{observation}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Write(); err != nil {
		t.Fatal(err)
	}
	key := auditBlockKey([]byte(auditQueuePrefix), 10, block.Hash())
	if _, err := audit.flushPending(10, nil); err == nil {
		t.Fatal("expected an unavailable canonical hash error")
	}
	if queued, err := db.Has(key); err != nil || !queued {
		t.Fatalf("queue entry lost, queued=%v err=%v", queued, err)
	}
	rawdb.WriteCanonicalHash(db, block.Hash(), 10)
	if _, err := audit.flushPending(10, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var event hawkingaudit.Event
	if err := json.Unmarshal(data, &event); err != nil || event.BlockHash != block.Hash() {
		t.Fatalf("unexpected event %s: %v", data, err)
	}
	if queued, err := db.Has(key); err != nil || queued {
		t.Fatalf("exported entry still queued, queued=%v err=%v", queued, err)
	}
}

func TestAccountingAuditRetainsObservationsUntilPreviousRewardCanBeVerified(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	audit := newAccountingAudit(db, path)
	payment := hawkingaudit.RewardUpdate{
		Node: common.NodeAddress{1}, StakingBlock: 3, Benefit: common.Address{2},
		Action: hawkingaudit.PayBenefit, Amount: big.NewInt(7), Paid: true,
	}
	stage := func(height int64, update hawkingaudit.RewardUpdate) *types.Block {
		t.Helper()
		block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(height)})
		batch := db.NewBatch()
		if err := audit.stage(batch, block, []hawkingaudit.Observation{{Phase: hawkingaudit.EndBlock, Reward: &update}}); err != nil {
			t.Fatal(err)
		}
		if err := batch.Write(); err != nil {
			t.Fatal(err)
		}
		rawdb.WriteCanonicalHash(db, block.Hash(), uint64(height))
		return block
	}
	first := stage(10, payment)
	if _, err := audit.flushPending(10, nil); err != nil {
		t.Fatal(err)
	}
	rawdb.DeleteCanonicalHash(db, 10)
	payment.Clears = true
	second := stage(11, payment)
	if _, err := audit.flushPending(11, nil); err == nil {
		t.Fatal("expected the earlier reward marker to require a canonical hash")
	}
	key := auditBlockKey([]byte(auditQueuePrefix), 11, second.Hash())
	if queued, err := db.Has(key); err != nil || !queued {
		t.Fatalf("unresolved observations lost, queued=%v err=%v", queued, err)
	}
	rawdb.WriteCanonicalHash(db, first.Hash(), 10)
	if _, err := audit.flushPending(11, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var event hawkingaudit.Event
	if err := json.Unmarshal(data, &event); err != nil || event.Kind != "delegate_reward_duplicate_payment" ||
		event.PriorSettlement == nil || event.PriorSettlement.BlockHash != first.Hash() || event.Discrepancy != "7" {
		t.Fatalf("unexpected event %s: %v", data, err)
	}
}

func TestAccountingAuditRetriesWithoutAnotherBlock(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	parent := filepath.Join(t.TempDir(), "report")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "audit.jsonl")
	audit := newAccountingAudit(db, path)
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(10)})
	batch := db.NewBatch()
	if err := audit.stage(batch, block, []hawkingaudit.Observation{{Event: hawkingaudit.Event{Kind: "test_discrepancy"}}}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Write(); err != nil {
		t.Fatal(err)
	}
	rawdb.WriteCanonicalHash(db, block.Hash(), 10)
	quit, stopped := make(chan struct{}), make(chan struct{})
	retries := make(chan struct{}, 2)
	go func() {
		defer close(stopped)
		audit.run(quit, func() uint64 {
			select {
			case retries <- struct{}{}:
			default:
			}
			return 10
		}, 10*time.Millisecond)
	}()
	defer func() {
		close(quit)
		<-stopped
	}()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for i := 0; i < 2; i++ {
		select {
		case <-retries:
		case <-timer.C:
			t.Fatal("worker did not retry after export failed")
		}
	}
	if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	key := auditBlockKey([]byte(auditQueuePrefix), 10, block.Hash())
	for {
		queued, err := db.Has(key)
		if err != nil {
			t.Fatal(err)
		}
		if !queued {
			break
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-timer.C:
			t.Fatal("entry did not export once the path was writable")
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

type accountingAuditAckDB struct {
	ethdb.Database
	deleteErr error
}

func (db *accountingAuditAckDB) Delete(key []byte) error {
	if db.deleteErr != nil && bytes.HasPrefix(key, []byte(auditQueuePrefix)) {
		return db.deleteErr
	}
	return db.Database.Delete(key)
}

func TestAccountingAuditRetriesAcknowledgmentAfterRotation(t *testing.T) {
	deleteErr := errors.New("queue acknowledgment failed")
	db := &accountingAuditAckDB{Database: rawdb.NewMemoryDatabase(), deleteErr: deleteErr}
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	audit := newAccountingAudit(db, path)
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(10)})
	batch := db.NewBatch()
	observation := hawkingaudit.Observation{Event: hawkingaudit.Event{Kind: "test_discrepancy"}}
	if err := audit.stage(batch, block, []hawkingaudit.Observation{observation}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Write(); err != nil {
		t.Fatal(err)
	}
	rawdb.WriteCanonicalHash(db, block.Hash(), 10)
	if _, err := audit.flushPending(10, nil); !errors.Is(err, deleteErr) {
		t.Fatalf("first export = %v, want %v", err, deleteErr)
	}
	archive := filepath.Join(t.TempDir(), "rotated.jsonl")
	lock, _, err := fileutil.Flock(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Rename(path, archive), lock.Release()); err != nil {
		t.Fatal(err)
	}
	db.deleteErr = nil
	if _, err := newAccountingAudit(db, path).flushPending(10, nil); err != nil {
		t.Fatal(err)
	}
	key := auditBlockKey([]byte(auditQueuePrefix), 10, block.Hash())
	if queued, err := db.Has(key); err != nil || queued {
		t.Fatalf("queue entry after retry, queued = %v, err = %v", queued, err)
	}
	data, err := os.ReadFile(archive)
	if err != nil || bytes.Count(data, []byte{'\n'}) != 1 {
		t.Fatalf("archived report = %q, err = %v", data, err)
	}
	if data, err := os.ReadFile(path); err != nil || len(data) != 0 {
		t.Fatalf("retry wrote to the active report: %q, err = %v", data, err)
	}
}

func TestAccountingAuditMigratesRewardHistory(t *testing.T) {
	dir := t.TempDir()
	openDB := func() ethdb.Database {
		t.Helper()
		store, err := leveldb.New(filepath.Join(dir, "chaindata"), 16, 16, "", false)
		if err != nil {
			t.Fatal(err)
		}
		return rawdb.NewDatabase(store)
	}
	db := openDB()
	defer func() { db.Close() }()
	path := filepath.Join(dir, "audit.jsonl")
	audit := newAccountingAudit(db, path)
	key := rewardAuditKey{node: common.NodeAddress{1}, stakingBlock: 5}
	legacy := key.prefix(legacyAuditRewardPrefix)
	for _, entry := range []struct {
		height    uint64
		paid      string
		canonical bool
	}{
		{10, "7", true},
		{20, "", true}, // A clear marker supersedes the earlier payment.
		{30, "99", false},
	} {
		hash := common.Hash{byte(entry.height)}
		canonical := hash
		if !entry.canonical {
			canonical[1] = 1
		}
		rawdb.WriteCanonicalHash(db, canonical, entry.height)
		data, err := json.Marshal(rewardAuditMarker{Paid: entry.paid})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Put(auditBlockKey(legacy, entry.height, hash), data); err != nil {
			t.Fatal(err)
		}
	}
	if marker, err := audit.previousReward(key, 31); err != nil || marker != (rewardAuditMarker{}) {
		t.Fatalf("latest canonical marker = %+v, err = %v", marker, err)
	}
	legacyEntries := db.NewIterator(legacy, nil)
	remaining, iterErr := legacyEntries.Next(), legacyEntries.Error()
	legacyEntries.Release()
	if remaining || iterErr != nil {
		t.Fatalf("legacy markers still present = %v, err = %v", remaining, iterErr)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openDB()
	audit = newAccountingAudit(db, path)
	if marker, err := audit.previousReward(key, 20); err != nil || marker.Paid != "7" {
		t.Fatalf("marker before clear = %+v, err = %v", marker, err)
	}
}

type accountingAuditCountingDB struct {
	ethdb.Database
	canonicalReads int
}

func (db *accountingAuditCountingDB) ReadAncients(fn func(ethdb.AncientReaderOp) error) error {
	db.canonicalReads++
	return db.Database.ReadAncients(fn)
}

func TestAccountingAuditRewardHistoryReads(t *testing.T) {
	db := &accountingAuditCountingDB{Database: rawdb.NewMemoryDatabase()}
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	audit := newAccountingAudit(db, path)
	const count = 512
	for number := 1; number <= count; number++ {
		if number == count/2+1 {
			audit = newAccountingAudit(db, path)
		}
		block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(int64(number))})
		rawdb.WriteCanonicalHash(db, block.Hash(), block.NumberU64())
		update := hawkingaudit.RewardUpdate{
			Node: common.NodeAddress{1}, Benefit: common.Address{2}, StakingBlock: 1,
			Amount: big.NewInt(9), Action: hawkingaudit.PayBenefit, Paid: true,
		}
		if number%2 == 0 {
			update.Action, update.Clears = hawkingaudit.DiscardReward, true
		}
		batch := db.NewBatch()
		if err := audit.stage(batch, block, []hawkingaudit.Observation{{Reward: &update}}); err != nil {
			t.Fatal(err)
		}
		if err := batch.Write(); err != nil {
			t.Fatal(err)
		}
		if _, err := audit.flushPending(block.NumberU64(), nil); err != nil {
			t.Fatal(err)
		}
		if number == count/2 || number == count {
			t.Logf("%d observations, %d canonical hash reads", number, db.canonicalReads)
			if db.canonicalReads > number*2 {
				t.Fatalf("canonical reads = %d, want at most %d", db.canonicalReads, number*2)
			}
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ordinary settlements unexpectedly produced a report: %v", err)
	}
}

func TestAccountingAuditStopLeavesQueueForRestart(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	audit := newAccountingAudit(db, path)
	triedb := trie.NewDatabaseWithConfig(db, &trie.Config{Preimages: true})
	stateTrie, err := trie.NewStateTrie(trie.TrieID(common.Hash{}), triedb)
	if err != nil {
		t.Fatal(err)
	}
	preimage := []byte("pending state preimage")
	preimageHash := crypto.Keccak256Hash(preimage)
	stateTrie.Update(preimage, []byte{1})
	if _, _, err := stateTrie.Commit(false); err != nil {
		t.Fatal(err)
	}
	chain := &BlockChain{
		db: db, accountingAudit: audit, quit: make(chan struct{}), chainmu: syncx.NewClosableMutex(),
		cacheConfig: &CacheConfig{Disabled: true}, triedb: triedb,
	}
	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(10)})
	chain.currentBlock.Store(block)
	rawdb.WriteCanonicalHash(db, block.Hash(), 10)
	batch := db.NewBatch()
	observation := hawkingaudit.Observation{Event: hawkingaudit.Event{Kind: "test_discrepancy"}}
	if err := audit.stage(batch, block, []hawkingaudit.Observation{observation}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Write(); err != nil {
		t.Fatal(err)
	}
	// Simulate an export that is still blocked when the node starts stopping.
	chain.accountingAuditWG.Add(1)
	releaseAudit := sync.OnceFunc(chain.accountingAuditWG.Done)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		chain.Stop()
	}()
	defer func() {
		releaseAudit()
		<-stopped
	}()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !bytes.Equal(rawdb.ReadPreimage(db, preimageHash), preimage) {
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatal("stop did not persist state while the audit was blocked")
		}
	}
	releaseAudit()
	<-stopped
	key := auditBlockKey([]byte(auditQueuePrefix), 10, block.Hash())
	if queued, err := db.Has(key); err != nil || !queued {
		t.Fatalf("pending block missing after stop, queued = %v, err = %v", queued, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stop unexpectedly exported the pending block: %v", err)
	}
	if _, err := newAccountingAudit(db, path).flushPending(10, nil); err != nil {
		t.Fatal(err)
	}
	if queued, err := db.Has(key); err != nil || queued {
		t.Fatalf("pending block remained after restart, queued = %v, err = %v", queued, err)
	}
}
