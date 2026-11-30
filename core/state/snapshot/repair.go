// Copyright 2020 The go-ethereum Authors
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

package snapshot

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/core/rawdb"
	"github.com/PlatONnetwork/PlatON-Go/ethdb"
	"github.com/PlatONnetwork/PlatON-Go/rlp"
	"github.com/VictoriaMetrics/fastcache"
)

// RepairMigratedStorage materializes inherited slots before offline pruning.
// The caller provides an empty scratch database and exclusively owns the tree.
// The snapshot is promoted only after the staged flat view reproduces the
// target root. If dst is set, it receives the regenerated trie during verification.
func (t *Tree) RepairMigratedStorage(root common.Hash, staging ethdb.KeyValueStore, dst ethdb.KeyValueWriter) error {
	if !t.config.NoBuild {
		return errors.New("offline snapshot repair requires exclusive access")
	}
	repairs, err := t.migratedStorageRepairs(root)
	if err != nil {
		return err
	}
	staged := &diskLayer{
		diskdb:         staging,
		triedb:         t.triedb,
		root:           root,
		cache:          fastcache.New(1024 * 1024),
		storageRepairs: maps.Clone(repairs),
	}
	if err := staged.repairStorage(&generatorStats{start: time.Now()}); err != nil {
		return fmt.Errorf("stage migrated snapshot storage: %w", err)
	}
	err = generateTrie(t, root, t.diskdb, dst, func(account common.Hash) (StorageIterator, error) {
		if _, ok := repairs[account]; ok {
			it, _ := staged.StorageIterator(account, common.Hash{})
			return it, nil
		}
		return t.StorageIterator(root, account, common.Hash{})
	})
	if err != nil {
		return fmt.Errorf("verify repaired snapshot: %w", err)
	}
	if len(repairs) == 0 {
		return nil
	}
	if diff, ok := t.Snapshot(root).(*diffLayer); ok {
		diff.storageRepairs = maps.Clone(diff.storageRepairs)
		if diff.storageRepairs == nil {
			diff.storageRepairs = make(map[common.Hash]struct{}, len(repairs))
		}
		maps.Copy(diff.storageRepairs, repairs)
		if err := t.Cap(root, 0); err != nil {
			return err
		}
	}
	disk, ok := t.Snapshot(root).(*diskLayer)
	if !ok {
		return errors.New("missing disk snapshot for storage repair")
	}
	return disk.publishStorageRepairs(staging, repairs)
}

func (t *Tree) migratedStorageRepairs(root common.Hash) (map[common.Hash]struct{}, error) {
	it, err := t.AccountIterator(root, common.Hash{})
	if err != nil {
		return nil, err
	}
	defer it.Release()

	repairs := make(map[common.Hash]struct{})
	for it.Next() {
		hash := it.Hash()
		var account Account
		if err := rlp.DecodeBytes(it.Account(), &account); err != nil {
			return nil, err
		}
		if account.hasMigratedStorage(hash) || t.storageRepairPending(root, hash) {
			repairs[hash] = struct{}{}
		}
	}
	return repairs, it.Error()
}

func (dl *diskLayer) publishStorageRepairs(staging ethdb.KeyValueStore, repairs map[common.Hash]struct{}) error {
	// Persist pending repairs before touching any slots. A restart can always
	// regenerate them from the retained storage tries.
	pending := make(map[common.Hash]struct{}, len(dl.storageRepairs)+len(repairs))
	maps.Copy(pending, dl.storageRepairs)
	maps.Copy(pending, repairs)
	marker := dl.repairMarker
	if len(marker) == 2*common.HashLength {
		if _, replacing := repairs[common.BytesToHash(marker[:common.HashLength])]; replacing {
			marker = nil
		}
	}
	batch := dl.diskdb.NewBatch()
	journalProgress(batch, dl.genMarker, nil, pending, marker)
	if err := batch.Write(); err != nil {
		return err
	}
	dl.storageRepairs, dl.repairMarker = pending, marker

	for account := range repairs {
		if err := dl.publishAccountStorage(staging, account); err != nil {
			return fmt.Errorf("publish migrated snapshot storage for %x: %w", account, err)
		}
	}
	return nil
}

func (dl *diskLayer) publishAccountStorage(staging ethdb.Iteratee, account common.Hash) error {
	disk := rawdb.IterateStorageSnapshots(dl.diskdb, account)
	defer disk.Release()
	staged := rawdb.IterateStorageSnapshots(staging, account)
	defer staged.Release()
	batch := dl.diskdb.NewBatch()

	onDisk, inStage := disk.Next(), staged.Next()
	for onDisk || inStage {
		if !inStage || (onDisk && bytes.Compare(disk.Key(), staged.Key()) < 0) {
			if err := batch.Delete(disk.Key()); err != nil {
				return err
			}
			dl.cache.Del(disk.Key()[len(rawdb.SnapshotStoragePrefix):])
			onDisk = disk.Next()
		} else {
			sameKey := onDisk && bytes.Equal(disk.Key(), staged.Key())
			if !sameKey || !bytes.Equal(disk.Value(), staged.Value()) {
				if err := batch.Put(staged.Key(), staged.Value()); err != nil {
					return err
				}
				dl.cache.Del(staged.Key()[len(rawdb.SnapshotStoragePrefix):])
			}
			if sameKey {
				onDisk = disk.Next()
			}
			inStage = staged.Next()
		}
		if batch.ValueSize() >= ethdb.IdealBatchSize {
			if err := batch.Write(); err != nil {
				return err
			}
			batch.Reset()
		}
	}
	if err := disk.Error(); err != nil {
		return err
	}
	if err := staged.Error(); err != nil {
		return err
	}
	return dl.finishStorageRepair(batch, nil, account)
}
