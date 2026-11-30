package pruner

import (
	"math/big"
	"path/filepath"
	"testing"

	"github.com/PlatONnetwork/PlatON-Go/common"
	cvm "github.com/PlatONnetwork/PlatON-Go/common/vm"
	"github.com/PlatONnetwork/PlatON-Go/core/rawdb"
	"github.com/PlatONnetwork/PlatON-Go/core/state"
	"github.com/PlatONnetwork/PlatON-Go/core/state/snapshot"
	"github.com/PlatONnetwork/PlatON-Go/core/types"
	"github.com/PlatONnetwork/PlatON-Go/params"
	"github.com/stretchr/testify/require"
)

type migrationPrecompileCheck struct{}

func (migrationPrecompileCheck) IsPlatONPrecompiledContract(common.Address) bool { return false }

func TestPruneRepairsMigratedStorageAtHawking(t *testing.T) {
	previous := cvm.PrecompiledContractCheckInstance
	cvm.PrecompiledContractCheckInstance = migrationPrecompileCheck{}
	t.Cleanup(func() { cvm.PrecompiledContractCheckInstance = previous })
	disk := rawdb.NewMemoryDatabase()
	t.Cleanup(func() { disk.Close() })
	db := state.NewDatabase(disk)
	snaps, err := snapshot.New(snapshot.Config{CacheSize: 1}, disk, db.TrieDB(), emptyRoot)
	require.NoError(t, err)
	commit := func(s *state.StateDB) common.Hash {
		t.Helper()
		require.NoError(t, s.UpdateSnaps())
		root, err := s.Commit(true)
		require.NoError(t, err)
		require.NoError(t, db.TrieDB().Commit(root, false, false))
		return root
	}
	from, to := common.Address{1}, common.Address{2}
	key, value := []byte("inherited key"), []byte("inherited value")
	s, err := state.New(emptyRoot, db, snaps)
	require.NoError(t, err)
	s.SetNonce(from, 1)
	s.SetState(from, key, value)
	genesis := types.NewBlockWithHeader(&types.Header{Root: commit(s), Number: new(big.Int)})
	rawdb.WriteBlock(disk, genesis)
	rawdb.WriteCanonicalHash(disk, genesis.Hash(), 0)

	migration, err := state.New(genesis.Root(), db, snaps)
	require.NoError(t, err)
	migration.CreateAccount(to)
	migration.SetNonce(to, 1)
	migration.MigrateStorage(from, to)
	migration.SetState(to, []byte("new key"), []byte("new value"))
	migration.Suicide(from)
	root := commit(migration)
	require.ErrorIs(t, snaps.Verify(root), snapshot.ErrMigratedStorageMismatch)
	require.NoError(t, snaps.Cap(root, 0))
	_, err = snaps.Journal(root)
	require.NoError(t, err)

	head := types.NewBlockWithHeader(&types.Header{Root: root, Number: big.NewInt(10), ParentHash: genesis.Hash()})
	rawdb.WriteBlock(disk, head)
	rawdb.WriteHeadBlockHash(disk, head.Hash())
	offline, err := snapshot.New(snapshot.Config{CacheSize: 1, NoBuild: true}, disk, db.TrieDB(), root)
	require.NoError(t, err)
	bloom, err := newStateBloomWithSize(1)
	require.NoError(t, err)
	datadir := t.TempDir()
	p := &Pruner{
		config:      Config{Datadir: datadir, Cachedir: filepath.Join(datadir, "triecache")},
		chainHeader: head.Header(), db: disk, snaptree: offline, stateBloom: bloom,
	}
	config := &params.ChainConfig{GenesisVersion: params.FORKVERSION_1_5_0, HawkingBlock: big.NewInt(11)}
	rawdb.WriteChainConfig(disk, genesis.Hash(), config)
	require.ErrorIs(t, p.Prune(root), snapshot.ErrMigratedStorageMismatch)
	config.HawkingBlock = big.NewInt(10)
	rawdb.WriteChainConfig(disk, genesis.Hash(), config)
	require.NoError(t, p.Prune(root))
	require.NoError(t, offline.Verify(root))

	pruned, err := state.New(root, state.NewDatabase(disk), nil)
	require.NoError(t, err)
	require.Equal(t, value, pruned.GetState(to, key))
}
