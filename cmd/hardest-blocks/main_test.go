package main

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/adamdecaf/bitaxe-stats/pkg/blockchain"
	"github.com/adamdecaf/hardest-blocks/pkg/blockchaininfo"
	"github.com/adamdecaf/hardest-blocks/pkg/mempoolspace"

	"github.com/stretchr/testify/require"
)

// fakeChain holds a main chain and any number of stale blocks.
type fakeChain struct {
	main   []string // main[i] is the hash of height base+i
	base   int64
	blocks map[string]mempoolspace.Block
}

func hashOf(name string) string { return fmt.Sprintf("%064s", name) }

func newFakeChain(base int64, names ...string) *fakeChain {
	c := &fakeChain{base: base, blocks: make(map[string]mempoolspace.Block)}
	for i, name := range names {
		c.addMain(base+int64(i), name)
	}
	return c
}

func (c *fakeChain) addMain(height int64, name string) {
	c.main = append(c.main[:height-c.base], hashOf(name))
	prev := ""
	if height > c.base {
		prev = c.main[height-c.base-1]
	}
	c.blocks[hashOf(name)] = mempoolspace.Block{Hash: hashOf(name), Height: height, PreviousBlock: prev, Time: time.Unix(1700000000+height, 0).UTC()}
}

func (c *fakeChain) HashAtHeight(_ context.Context, height int64) (string, error) {
	i := height - c.base
	if i < 0 || i >= int64(len(c.main)) {
		return "", mempoolspace.ErrNotFound
	}
	return c.main[i], nil
}

func (c *fakeChain) Block(_ context.Context, hash string) (mempoolspace.Block, error) {
	b, ok := c.blocks[hash]
	if !ok {
		return mempoolspace.Block{}, mempoolspace.ErrNotFound
	}
	return b, nil
}

func newTestScanner(t *testing.T, chain chainSource, latest string) (*scanner, *[]int64) {
	t.Helper()
	dir := t.TempDir()
	s := &scanner{
		chain:             chain,
		latestPath:        filepath.Join(dir, "LATEST"),
		dataPath:          filepath.Join(dir, "data.json"),
		networkDifficulty: func(int64) (int64, error) { return 1, nil },
		notify:            func(blockchaininfo.RawBlock, blockchain.Difficulty) {},
	}
	var scanned []int64
	inner := s.networkDifficulty
	s.networkDifficulty = func(h int64) (int64, error) { scanned = append(scanned, h); return inner(h) }
	require.NoError(t, s.save(latest))
	return s, &scanned
}

func TestScanner_ContiguousFromLatest(t *testing.T) {
	chain := newFakeChain(100, "a", "b", "c", "d", "e")
	s, scanned := newTestScanner(t, chain, hashOf("b"))

	require.NoError(t, s.run(context.Background(), hashOf("b")))
	require.Equal(t, []int64{101, 102, 103, 104}, *scanned) // LATEST block itself is scanned again, then every height
	latest, err := readFile(s.latestPath)
	require.NoError(t, err)
	require.Equal(t, hashOf("e"), latest)
}

func TestScanner_BudgetStopsAndResumes(t *testing.T) {
	chain := newFakeChain(100, "a", "b", "c", "d", "e")
	s, scanned := newTestScanner(t, chain, hashOf("a"))
	s.deadline = time.Now().Add(-time.Second) // budget already used

	require.NoError(t, s.run(context.Background(), hashOf("a")))
	require.Equal(t, []int64{100}, *scanned)

	latest, err := readFile(s.latestPath)
	require.NoError(t, err)
	require.Equal(t, hashOf("a"), latest)

	s.deadline = time.Time{}
	require.NoError(t, s.run(context.Background(), latest))
	require.Equal(t, []int64{100, 100, 101, 102, 103, 104}, *scanned)
}

func TestScanner_ReorgFallsBackAndRescansEveryHeight(t *testing.T) {
	chain := newFakeChain(100, "a", "b", "c", "d")
	s, scanned := newTestScanner(t, chain, hashOf("a"))

	// Scan up to d, then reorg: c and d are replaced by c2, d2, e2.
	require.NoError(t, s.run(context.Background(), hashOf("a")))
	require.Len(t, s.data.LargestDifficulties, 4)

	chain.addMain(102, "c2")
	chain.addMain(103, "d2")
	chain.addMain(104, "e2")

	*scanned = nil
	require.NoError(t, s.run(context.Background(), hashOf("d")))
	require.Equal(t, []int64{102, 103, 104}, *scanned) // resumed at the ancestor b (101), nothing skipped

	var hashes []string
	for _, b := range s.data.LargestDifficulties {
		hashes = append(hashes, b.Hash)
	}
	require.ElementsMatch(t, []string{hashOf("a"), hashOf("b"), hashOf("c2"), hashOf("d2"), hashOf("e2")}, hashes)

	latest, err := readFile(s.latestPath)
	require.NoError(t, err)
	require.Equal(t, hashOf("e2"), latest)
}

func TestScanner_DeepReorg(t *testing.T) {
	chain := newFakeChain(100, "a", "b", "c", "d", "e")
	s, scanned := newTestScanner(t, chain, hashOf("a"))
	require.NoError(t, s.run(context.Background(), hashOf("a")))

	chain.addMain(101, "b2") // a stays, b..e are replaced
	chain.addMain(102, "c2")
	chain.addMain(103, "d2")

	*scanned = nil
	require.NoError(t, s.run(context.Background(), hashOf("e")))
	require.Equal(t, []int64{101, 102, 103}, *scanned)

	latest, err := readFile(s.latestPath)
	require.NoError(t, err)
	require.Equal(t, hashOf("d2"), latest)
}
