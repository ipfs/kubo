package test

import (
	"math"
	"strings"
	"testing"

	"github.com/ipfs/boxo/files"
	"github.com/ipfs/boxo/path"
	"github.com/ipfs/go-cid"
	ipldcbor "github.com/ipfs/go-ipld-cbor"
	ipld "github.com/ipfs/go-ipld-format"
	"github.com/ipfs/kubo/core/coreapi"
	coreiface "github.com/ipfs/kubo/core/coreiface"
	"github.com/ipfs/kubo/core/coreiface/options"
	coremock "github.com/ipfs/kubo/core/mock"
	"github.com/stretchr/testify/require"
)

// TestPinLsAllMissingBlockOfPinnedDAG checks that listing all pins reports an
// error, rather than silently skipping, when a DAG that is still recursively
// pinned has lost one of its blocks.
func TestPinLsAllMissingBlockOfPinnedDAG(t *testing.T) {
	ctx := t.Context()

	node, err := coremock.NewMockNode()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, node.Close()) })
	api, err := coreapi.NewCoreAPI(node)
	require.NoError(t, err)

	dir := files.NewMapDirectory(map[string]files.Node{
		"sub": files.NewMapDirectory(map[string]files.Node{
			"file": files.NewBytesFile([]byte("content")),
		}),
	})
	root, err := api.Unixfs().Add(ctx, dir, options.Unixfs.Pin(true, ""), options.Unixfs.CidVersion(1))
	require.NoError(t, err)

	rootNode, err := api.Dag().Get(ctx, root.RootCid())
	require.NoError(t, err)
	require.Len(t, rootNode.Links(), 1)
	child := rootNode.Links()[0].Cid

	// The child is a directory node, which the walk has to read to find its
	// links. Bypass the API, which refuses to remove a pinned block.
	require.NoError(t, node.Blockstore.DeleteBlock(ctx, child))

	pins := make(chan coreiface.Pin)
	lsErr := make(chan error, 1)
	go func() {
		lsErr <- api.Pin().Ls(ctx, pins, options.Pin.Ls.All())
	}()
	for range pins {
	}
	err = <-lsErr
	require.Error(t, err)
	require.True(t, ipld.IsNotFound(err), "want a not-found error, got: %v", err)
	require.ErrorContains(t, err, root.RootCid().String())
}

// TestPinLsAllSkippedRootDoesNotHideMissingBlock checks that a root skipped
// because it was unpinned during the walk does not mark the nodes it reached
// as done. A second root that is still pinned and shares a missing node with
// the skipped one must still be reported as missing data.
func TestPinLsAllSkippedRootDoesNotHideMissingBlock(t *testing.T) {
	ctx := t.Context()

	node, err := coremock.NewMockNode()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, node.Close()) })
	api, err := coreapi.NewCoreAPI(node)
	require.NoError(t, err)

	cborNode := func(json string) ipld.Node {
		nd, err := ipldcbor.FromJSON(strings.NewReader(json), math.MaxUint64, -1)
		require.NoError(t, err)
		return nd
	}
	leaf := cborNode(`{"data": "leaf"}`)
	shared := cborNode(`{"lnk": {"/": "` + leaf.Cid().String() + `"}}`)
	rootA := cborNode(`{"n": 1, "lnk": {"/": "` + shared.Cid().String() + `"}}`)
	rootB := cborNode(`{"n": 2, "lnk": {"/": "` + shared.Cid().String() + `"}}`)
	require.NoError(t, api.Dag().AddMany(ctx, []ipld.Node{leaf, shared, rootA, rootB}))
	require.NoError(t, api.Pin().Add(ctx, path.FromCid(rootA.Cid())))
	require.NoError(t, api.Pin().Add(ctx, path.FromCid(rootB.Cid())))

	pins := make(chan coreiface.Pin)
	lsErr := make(chan error, 1)
	go func() {
		lsErr <- api.Pin().Ls(ctx, pins, options.Pin.Ls.All())
	}()

	// Reading only the two recursive entries holds the walk of the first
	// root at its first indirect result, the shared node, which it has
	// visited but not read yet.
	var roots []cid.Cid
	for range 2 {
		p := <-pins
		require.Equal(t, "recursive", p.Type())
		roots = append(roots, p.Path().RootCid())
	}

	// Unpin the first root and delete the shared node, bypassing the API,
	// which refuses to remove a block the second root still pins.
	require.NoError(t, api.Pin().Rm(ctx, path.FromCid(roots[0])))
	require.NoError(t, node.Blockstore.DeleteBlock(ctx, shared.Cid()))

	for range pins {
	}
	err = <-lsErr
	require.Error(t, err)
	require.True(t, ipld.IsNotFound(err), "want a not-found error, got: %v", err)
	require.ErrorContains(t, err, roots[1].String())
}
