// Copyright 2026 The PlatON Network Authors
// This file is part of the PlatON-Go library.

package state

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/common/vm"
	"github.com/PlatONnetwork/PlatON-Go/core/rawdb"
	"github.com/PlatONnetwork/PlatON-Go/core/state/snapshot"
	"github.com/PlatONnetwork/PlatON-Go/crypto"
	"github.com/PlatONnetwork/PlatON-Go/params"
	"github.com/PlatONnetwork/PlatON-Go/rlp"
	"github.com/stretchr/testify/require"
)

func TestMigratedStorageWithSnapshots(t *testing.T) {
	useMigrationTestPrecompiles(t)
	for _, test := range []struct {
		name    string
		hawking bool
	}{
		{name: "historical migration"},
		{name: "Hawking migration", hawking: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			disk := rawdb.NewMemoryDatabase()
			t.Cleanup(func() { disk.Close() })
			db := NewDatabase(disk)
			snaps, err := snapshot.New(snapshot.Config{CacheSize: 1}, disk, db.TrieDB(), emptyRoot)
			if err != nil {
				t.Fatal(err)
			}
			from, to := common.Address{1}, common.Address{2}
			key, value := []byte("migration-key"), bytes.Repeat([]byte{0x33}, 32)

			before, err := New(emptyRoot, db, snaps)
			if err != nil {
				t.Fatal(err)
			}
			before.SetNonce(from, 1)
			before.SetState(from, key, value)
			before.SetBalance(to, big.NewInt(1)) // Exercise migration into a prefunded address.
			root := commitMigrationState(t, before)

			migration, err := New(root, db, snaps)
			if err != nil {
				t.Fatal(err)
			}
			migration.Prepare(params.Rules{IsHawking: test.hawking}, common.Address{}, common.Address{}, nil, nil, nil)
			migration.CreateAccount(to)
			migration.SetNonce(to, 1)
			migration.MigrateStorage(from, to)
			migration.Suicide(from)

			// The new contract can read inherited state from its initializer.
			var want []byte
			if test.hawking {
				want = value
			}
			if got := migration.GetState(to, key); !bytes.Equal(got, want) {
				t.Fatalf("storage during migration = %x, want %x", got, want)
			}
			root = commitMigrationState(t, migration)
			if test.hawking {
				require.NoError(t, snaps.Verify(root))
			} else {
				require.ErrorContains(t, snaps.Verify(root), "invalid subroot")
			}
			it, err := snaps.StorageRangeIterator(root, crypto.Keccak256Hash(to[:]), common.Hash{})
			require.NoError(t, err)
			defer it.Release()
			require.True(t, it.Next())
			require.Equal(t, crypto.Keccak256Hash(key), it.Hash())
			var slot []byte
			require.NoError(t, rlp.DecodeBytes(it.Slot(), &slot))
			require.Equal(t, value, slot[common.HashLength:])
			require.False(t, it.Next())
			require.NoError(t, it.Error())

			historical, err := New(root, db, snaps)
			if err != nil {
				t.Fatal(err)
			}
			if got := historical.GetState(to, key); !bytes.Equal(got, want) {
				t.Fatalf("unprepared state returned %x, want %x", got, want)
			}

			for _, snapshots := range []*snapshot.Tree{nil, snaps} {
				after, err := New(root, db, snapshots)
				if err != nil {
					t.Fatal(err)
				}
				after.Prepare(params.Rules{IsHawking: true}, common.Address{}, common.Address{}, nil, nil, nil)
				if after.Exist(from) {
					t.Fatal("source account still exists after migration")
				}
				if got := after.GetState(to, key); !bytes.Equal(got, value) {
					t.Fatalf("migrated value with snapshot=%t: %x, want %x", snapshots != nil, got, value)
				}
				overrideKey, overrideValue := common.Hash{4}, common.Hash{5}
				after.SetStorage(to, map[common.Hash]common.Hash{overrideKey: overrideValue})
				after.Finalise(false)
				require.Equal(t, overrideValue.Bytes(), after.GetState(to, overrideKey[:]))
				if got := after.GetState(to, key); len(got) != 0 {
					t.Fatalf("inherited storage visible after full storage override: %x", got)
				}
			}

			historical.SetHawkingStorageMigration(true)
			if got := historical.GetState(to, key); !bytes.Equal(got, value) {
				t.Fatalf("active state returned %x, want %x", got, value)
			}
			if err := historical.Reset(root); err != nil {
				t.Fatal(err)
			}
			if got := historical.GetState(to, key); !bytes.Equal(got, want) {
				t.Fatalf("reset state returned %x, want %x", got, want)
			}
			if !test.hawking {
				return
			}

			flat := rawdb.NewMemoryDatabase()
			t.Cleanup(func() { flat.Close() })
			_, err = snapshot.New(snapshot.Config{CacheSize: 1}, flat, db.TrieDB(), root)
			require.NoError(t, err)
			restored := rawdb.NewMemoryDatabase()
			t.Cleanup(func() { restored.Close() })
			restoredDB := NewDatabase(restored)
			flatOnly, err := snapshot.New(snapshot.Config{CacheSize: 1, NoBuild: true}, flat, restoredDB.TrieDB(), root)
			require.NoError(t, err)
			require.NoError(t, flatOnly.Verify(root))
			require.NoError(t, snapshot.GenerateTrie(flatOnly, root, flat, restored))
			reopened, err := New(root, restoredDB, nil)
			require.NoError(t, err)
			reopened.SetHawkingStorageMigration(true)
			require.Equal(t, value, reopened.GetState(to, key))

			readErr := errors.New("storage reader unavailable")
			broken, err := New(root, &unavailableStorageDB{Database: db, err: readErr}, snaps)
			require.NoError(t, err)
			broken.SetHawkingStorageMigration(true)
			broken.GetState(to, key)
			require.ErrorIs(t, broken.Error(), readErr)
			require.ErrorIs(t, broken.Copy().ExecutionError(), readErr)
			require.ErrorIs(t, broken.UpdateSnaps(), readErr)
			_, err = broken.Commit(true)
			require.ErrorIs(t, err, readErr)
			require.NoError(t, broken.Reset(root))
			require.NoError(t, broken.Error())
		})
	}
}

type unavailableStorageDB struct {
	Database
	err error
}

func (db *unavailableStorageDB) OpenStorageTrie(common.Hash, common.Hash, common.Hash) (Trie, error) {
	return nil, db.err
}

func TestMigratedStorageCommitsWithDestinationOwner(t *testing.T) {
	useMigrationTestPrecompiles(t)
	disk := rawdb.NewMemoryDatabase()
	t.Cleanup(func() { disk.Close() })
	db := NewDatabase(disk)
	s, err := New(emptyRoot, db, nil)
	require.NoError(t, err)
	s.SetHawkingStorageMigration(true)
	from, to := common.Address{1}, common.Address{2}
	key := []byte("shared key")
	s.SetNonce(from, 1)
	s.SetState(from, key, []byte("source value"))
	s.IntermediateRoot(true)
	s.CreateAccount(to)
	s.SetNonce(to, 1)
	s.MigrateStorage(from, to)
	require.Equal(t, []byte("source value"), s.GetState(to, key))
	s.SetState(to, key, []byte("destination value"))
	committed, err := New(commitMigrationState(t, s), db, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("source value"), committed.GetState(from, key))
	require.Equal(t, []byte("destination value"), committed.GetState(to, key))
}

func TestMigratedStorageSnapshotRepair(t *testing.T) {
	useMigrationTestPrecompiles(t)
	for _, offline := range []bool{false, true} {
		t.Run(fmt.Sprintf("offline=%v", offline), func(t *testing.T) {
			disk := rawdb.NewMemoryDatabase()
			t.Cleanup(func() { disk.Close() })
			db := NewDatabase(disk)
			snaps, err := snapshot.New(snapshot.Config{CacheSize: 1}, disk, db.TrieDB(), emptyRoot)
			require.NoError(t, err)
			from, to := common.Address{1}, common.Address{2}
			ordinary := common.Address{3}
			before, err := New(emptyRoot, db, snaps)
			require.NoError(t, err)
			before.SetNonce(from, 1)
			for i := 0; i < 600; i++ {
				before.SetState(from, []byte(fmt.Sprintf("slot %d", i)), []byte("inherited value"))
			}
			if offline {
				before.SetNonce(ordinary, 1)
				before.SetState(ordinary, []byte("ordinary slot"), []byte("ordinary value"))
			}
			baseRoot := commitMigrationState(t, before)
			if offline {
				require.NoError(t, snaps.Cap(baseRoot, 0))
			}
			root := baseRoot
			migration, err := New(root, db, snaps)
			require.NoError(t, err)
			migration.SetHawkingStorageMigration(true)
			migration.CreateAccount(to)
			migration.SetNonce(to, 1)
			migration.MigrateStorage(from, to)
			migration.Suicide(from)
			root = commitMigrationState(t, migration)
			require.ErrorIs(t, snaps.Verify(root), snapshot.ErrSnapshotStoragePending)

			// A restart retains the pending per-account repair in the diff journal.
			_, err = snaps.Journal(root)
			require.NoError(t, err)
			snaps, err = snapshot.New(snapshot.Config{CacheSize: 1, NoBuild: offline}, disk, db.TrieDB(), root)
			require.NoError(t, err)
			require.ErrorIs(t, snaps.Verify(root), snapshot.ErrSnapshotStoragePending)
			want := []byte("inherited value")
			if offline {
				// A verification error outside the migrated account must leave
				// the original disk layer and its descendants intact.
				hash := crypto.Keccak256Hash(ordinary[:])
				slots := rawdb.IterateStorageSnapshots(disk, hash)
				require.True(t, slots.Next())
				slot := common.BytesToHash(slots.Key())
				value := common.CopyBytes(slots.Value())
				slots.Release()
				rawdb.DeleteStorageSnapshot(disk, hash, slot)
				invalidStage := rawdb.NewMemoryDatabase()
				t.Cleanup(func() { invalidStage.Close() })
				require.ErrorContains(t, snaps.RepairMigratedStorage(root, invalidStage, nil), "verify repaired snapshot")
				require.Equal(t, baseRoot, rawdb.ReadSnapshotRoot(disk))
				require.NotNil(t, snaps.Snapshot(baseRoot))
				require.NotNil(t, snaps.Snapshot(root))
				rawdb.WriteStorageSnapshot(disk, hash, slot, value)

				staging := rawdb.NewMemoryDatabase()
				t.Cleanup(func() { staging.Close() })
				require.NoError(t, snaps.RepairMigratedStorage(root, staging, nil))
			} else {
				// The newer diff keeps its slot edit when the migration is
				// repaired at the older, durable snapshot root.
				next, err := New(root, db, snaps)
				require.NoError(t, err)
				next.SetHawkingStorageMigration(true)
				want = []byte("updated value")
				next.SetState(to, []byte("slot 599"), want)
				root = commitMigrationState(t, next)
				require.NoError(t, snaps.Cap(root, 1))
				require.Eventually(t, func() bool { return snaps.Verify(root) == nil }, 10*time.Second, 25*time.Millisecond)
				_, err = snaps.Journal(root)
				require.NoError(t, err)
			}

			restored := rawdb.NewMemoryDatabase()
			t.Cleanup(func() { restored.Close() })
			restoredDB := NewDatabase(restored)
			flatOnly, err := snapshot.New(snapshot.Config{CacheSize: 1, NoBuild: true}, disk, restoredDB.TrieDB(), root)
			require.NoError(t, err)
			require.NoError(t, flatOnly.Verify(root))
			require.NoError(t, snapshot.GenerateTrie(flatOnly, root, disk, restored))
			after, err := New(root, restoredDB, nil)
			require.NoError(t, err)
			require.Equal(t, want, after.GetState(to, []byte("slot 599")))
			require.Equal(t, []byte("inherited value"), after.GetState(to, []byte("slot 598")))
		})
	}
}

func TestMigrateStoragePendingChanges(t *testing.T) {
	useMigrationTestPrecompiles(t)
	disk := rawdb.NewMemoryDatabase()
	t.Cleanup(func() { disk.Close() })
	db := NewDatabase(disk)
	from, to := common.Address{1}, common.Address{2}
	updated, added, removed := []byte("updated"), []byte("added"), []byte("removed")
	before, err := New(emptyRoot, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	before.SetNonce(from, 1)
	before.SetState(from, updated, []byte("original"))
	before.SetState(from, removed, []byte("to remove"))
	root := commitMigrationState(t, before)

	s, err := New(root, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.SetState(from, updated, []byte("updated value"))
	s.SetState(from, added, []byte("added value"))
	s.SetState(from, removed, nil)
	s.Finalise(true)

	migrate := func(hawking bool) {
		s.Prepare(params.Rules{IsHawking: hawking}, common.Address{}, common.Address{}, nil, nil, nil)
		s.CreateAccount(to)
		s.SetNonce(to, 1)
		s.MigrateStorage(from, to)
		s.Suicide(from)
	}
	check := func(s *StateDB, addr common.Address, wantUpdated string) {
		t.Helper()
		for key, want := range map[string]string{
			string(updated): wantUpdated,
			string(added):   "added value",
			string(removed): "",
		} {
			if got := s.GetState(addr, []byte(key)); string(got) != want {
				t.Errorf("storage %q at %x = %q, want %q", key, addr[:], got, want)
			}
		}
	}

	revision := s.Snapshot()
	migrate(false)
	if got := s.GetState(to, updated); string(got) != "original" {
		t.Fatalf("historical migration changed: got %q, want original", got)
	}
	s.RevertToSnapshot(revision)

	revision = s.Snapshot()
	migrate(true)
	check(s, to, "updated value")
	s.SetState(to, updated, []byte("initializer edit"))
	s.RevertToSnapshot(revision)
	if s.Exist(to) || s.HasSuicided(from) {
		t.Fatal("reverted migration changed the source or destination account")
	}
	check(s, from, "updated value")

	migrate(true)
	s.SetState(to, updated, []byte("initializer edit"))
	root = commitMigrationState(t, s)
	after, err := New(root, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	check(after, to, "initializer edit")
}

func useMigrationTestPrecompiles(t *testing.T) {
	t.Helper()
	previous := vm.PrecompiledContractCheckInstance
	vm.PrecompiledContractCheckInstance = &TestPrecompiledContractCheck{}
	t.Cleanup(func() { vm.PrecompiledContractCheckInstance = previous })
}

func commitMigrationState(t *testing.T, s *StateDB) common.Hash {
	t.Helper()
	if err := s.UpdateSnaps(); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, s.UpdateSnaps())
	root, err := s.Commit(true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.TrieDB().Commit(root, false, false); err != nil {
		t.Fatal(err)
	}
	return root
}
