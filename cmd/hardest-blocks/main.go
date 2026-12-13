package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/adamdecaf/bitaxe-stats/pkg/blockchain"
	"github.com/adamdecaf/hardest-blocks/internal/notify"
	"github.com/adamdecaf/hardest-blocks/pkg/blockchaininfo"
	"github.com/adamdecaf/hardest-blocks/pkg/mempoolspace"
)

const (
	blockHistory = 1000 // Keep the largest 1000 blocks

	iterationDelay = 100 * time.Millisecond

	// defaultScanBudget is how long one run keeps scanning before it saves its progress and exits cleanly.
	// The workflow timeout must be comfortably larger than this. Override with SCAN_BUDGET (e.g. "9m").
	defaultScanBudget = 9 * time.Minute
)

var (
	errNoMoreBlocks = errors.New("no more blocks")
	errReorg        = errors.New("previous block hash does not match, chain reorganized")
)

type chainSource interface {
	HashAtHeight(ctx context.Context, height int64) (string, error)
	Block(ctx context.Context, hash string) (mempoolspace.Block, error)
}

func main() {
	// Read the latest block hash and the current data
	latestHashFilepath := filepath.Join("docs", "LATEST")
	latestHash, err := readFile(latestHashFilepath)
	if err != nil {
		log.Fatalf("ERROR reading last block processed: %v", err)
	}

	dataFilepath := filepath.Join("docs", "data.json")
	data, err := readLatestData(dataFilepath)
	if err != nil {
		log.Fatalf("ERROR reading hardest blocks data: %v", err)
	}

	budget := defaultScanBudget
	if v := os.Getenv("SCAN_BUDGET"); v != "" {
		budget, err = time.ParseDuration(v)
		if err != nil {
			log.Fatalf("ERROR parsing SCAN_BUDGET: %v", err)
		}
	}

	s := &scanner{
		chain:             mempoolspace.NewChain(),
		latestPath:        latestHashFilepath,
		dataPath:          dataFilepath,
		data:              data,
		networkDifficulty: findNetworkDifficulty,
		notify:            notifyOnInterestingBlocks,
		deadline:          time.Now().Add(budget),
		delay:             iterationDelay,
	}

	err = s.run(context.Background(), latestHash)
	if err != nil {
		// Every processed block is already saved (LATEST and data.json are written after each block),
		// so keep that progress and let the workflow commit it. Only fail when nothing was done.
		if s.processed > 0 {
			log.Printf("WARN: stopping after %d blocks: %v", s.processed, err)
			return
		}
		log.Fatalf("ERROR: %v", err)
	}
}

// scanner walks the chain one height at a time, starting at the block recorded in LATEST.
type scanner struct {
	chain chainSource

	latestPath string
	dataPath   string
	data       Data

	networkDifficulty func(height int64) (int64, error)
	notify            func(block blockchaininfo.RawBlock, diff blockchain.Difficulty)

	deadline time.Time // zero means no limit
	delay    time.Duration

	processed int
}

func (s *scanner) run(ctx context.Context, latestHash string) error {
	start, err := s.chain.Block(ctx, latestHash)
	if err != nil {
		return fmt.Errorf("looking up LATEST block %s: %w", latestHash, err)
	}

	// If LATEST was orphaned fall back to the nearest ancestor that is still on the main chain.
	cur, err := s.reconcile(ctx, start)
	if err != nil {
		return err
	}
	if cur.Hash == start.Hash {
		// LATEST is on the main chain. Scan it again, so every run starts from a verified block.
		if err := s.record(cur, false); err != nil {
			return err
		}
	}

	for {
		if !s.deadline.IsZero() && time.Now().After(s.deadline) {
			log.Printf("INFO: scan budget used, stopped at block %d, will resume next run", cur.Height)
			return nil
		}
		time.Sleep(s.delay)

		next, err := s.nextBlock(ctx, cur)
		switch {
		case errors.Is(err, errNoMoreBlocks):
			// Make sure the tip we stopped on was not replaced while we were scanning.
			again, err := s.reconcile(ctx, cur)
			if err != nil {
				return err
			}
			if again.Hash == cur.Hash {
				log.Printf("INFO: no more blocks found after %d", cur.Height)
				return nil
			}
			cur = again
			continue

		case errors.Is(err, errReorg):
			log.Printf("WARN: %v at height %d", err, cur.Height+1)
			cur, err = s.reconcile(ctx, cur)
			if err != nil {
				return err
			}
			continue

		case err != nil:
			return err
		}

		if err := s.record(next, true); err != nil {
			return err
		}
		cur = next
	}
}

// nextBlock returns the main chain block directly above cur. The block above is found by height and its
// previous block hash must be cur, so no height is ever skipped.
func (s *scanner) nextBlock(ctx context.Context, cur mempoolspace.Block) (mempoolspace.Block, error) {
	height := cur.Height + 1

	hash, err := s.chain.HashAtHeight(ctx, height)
	if errors.Is(err, mempoolspace.ErrNotFound) {
		return mempoolspace.Block{}, errNoMoreBlocks
	}
	if err != nil {
		return mempoolspace.Block{}, fmt.Errorf("finding block at height %d: %w", height, err)
	}

	block, err := s.chain.Block(ctx, hash)
	if err != nil {
		return mempoolspace.Block{}, fmt.Errorf("getting block %s at height %d: %w", hash, height, err)
	}
	if block.Height != height {
		return mempoolspace.Block{}, fmt.Errorf("block %s has height %d, expected %d", hash, block.Height, height)
	}
	if block.PreviousBlock != cur.Hash {
		return mempoolspace.Block{}, errReorg
	}
	return block, nil
}

// reconcile checks start is on the main chain. When it is not, it walks back through previous blocks until it finds
// one that is, logs a REORG, removes the orphaned blocks from the data, and points LATEST at that ancestor.
func (s *scanner) reconcile(ctx context.Context, start mempoolspace.Block) (mempoolspace.Block, error) {
	ancestor := start
	for {
		mainHash, err := s.chain.HashAtHeight(ctx, ancestor.Height)
		// A height above the current tip means the chain got shorter in a reorg, so the block is orphaned.
		if err != nil && !errors.Is(err, mempoolspace.ErrNotFound) {
			return mempoolspace.Block{}, fmt.Errorf("finding main chain block at height %d: %w", ancestor.Height, err)
		}
		if err == nil && mainHash == ancestor.Hash {
			break
		}
		if ancestor.PreviousBlock == "" || ancestor.Height == 0 {
			return mempoolspace.Block{}, fmt.Errorf("no main chain ancestor found for block %s", start.Hash)
		}
		ancestor, err = s.chain.Block(ctx, ancestor.PreviousBlock)
		if err != nil {
			return mempoolspace.Block{}, fmt.Errorf("getting previous block of height %d: %w", ancestor.Height, err)
		}
	}
	if ancestor.Hash == start.Hash {
		return start, nil
	}

	log.Printf("REORG: block %d %s is not on the main chain, resuming from block %d %s",
		start.Height, start.Hash, ancestor.Height, ancestor.Hash)

	// Drop everything above the ancestor, blocks that are still on the main chain are scanned again.
	before := len(s.data.LargestDifficulties)
	s.data.LargestDifficulties = slices.DeleteFunc(s.data.LargestDifficulties, func(b Block) bool {
		return b.Raw.Height > ancestor.Height && b.Raw.Height <= start.Height
	})
	if removed := before - len(s.data.LargestDifficulties); removed > 0 {
		log.Printf("REORG: removed %d orphaned entries from data", removed)
	}
	if err := s.save(ancestor.Hash); err != nil {
		return mempoolspace.Block{}, err
	}
	return ancestor, nil
}

// record scans one block: it is added to the data (when it ranks) and LATEST is moved to it.
func (s *scanner) record(block mempoolspace.Block, notify bool) error {
	diff, err := blockchain.HashDifficulty(block.Hash)
	if err != nil {
		return fmt.Errorf("calculating difficulty of block %s: %w", block.Hash, err)
	}

	log.Printf("INFO: found block %v (%v) %v (%v)",
		block.Height, block.Time.Format(time.RFC3339), block.Hash, diff.Format())

	raw := blockchaininfo.RawBlock{
		Hash:          block.Hash,
		PreviousBlock: block.PreviousBlock,
		MainChain:     true,
		Time:          block.Time,
		Height:        block.Height,
	}
	if notify && s.notify != nil {
		s.notify(raw, diff)
	}

	// Find network difficulty and over-achievement
	networkDiff, err := s.networkDifficulty(block.Height)
	if err != nil {
		return err
	}
	overAch := float64(diff.RawValue) / float64(networkDiff)

	// Add the block, replacing an earlier entry for the same hash, then sort and trim to our length
	s.data.LargestDifficulties = slices.DeleteFunc(s.data.LargestDifficulties, func(b Block) bool {
		return b.Hash == block.Hash
	})
	s.data.LargestDifficulties = append(s.data.LargestDifficulties, Block{
		Hash:              block.Hash,
		Difficulty:        diff,
		NetworkDifficulty: networkDiff,
		OverAchievement:   overAch,
		Raw:               raw,
	})
	slices.SortFunc(s.data.LargestDifficulties, func(b1, b2 Block) int {
		return -1 * cmp.Compare(b1.Difficulty.RawValue, b2.Difficulty.RawValue)
	})
	if len(s.data.LargestDifficulties) > blockHistory {
		s.data.LargestDifficulties = s.data.LargestDifficulties[:blockHistory]
	}

	if err := s.save(block.Hash); err != nil {
		return err
	}
	s.processed++
	return nil
}

// save writes both files.
func (s *scanner) save(latestHash string) error {
	bs, err := json.Marshal(s.data)
	if err != nil {
		return fmt.Errorf("marshaling block data: %w", err)
	}
	if err := os.WriteFile(s.dataPath, bs, 0644); err != nil {
		return fmt.Errorf("writing block data: %w", err)
	}
	if err := os.WriteFile(s.latestPath, []byte(latestHash), 0644); err != nil {
		return fmt.Errorf("writing latest hash: %w", err)
	}
	return nil
}

type Data struct {
	LargestDifficulties []Block
}

type Block struct {
	Hash              string
	Difficulty        blockchain.Difficulty
	NetworkDifficulty int64
	OverAchievement   float64
	Raw               blockchaininfo.RawBlock
}

func readFile(path string) (string, error) {
	bs, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading %s failed: %w", path, err)
	}
	return string(bytes.TrimSpace(bs)), nil
}

func findNetworkDifficulty(height int64) (int64, error) {
	adjustments, err := mempoolspace.EnsureDifficultyAdjustmentsCover(context.Background(), height)
	if err != nil {
		return 0, fmt.Errorf("loading difficulty adjustments: %w", err)
	}

	// Find the most recent adjustment where Height <= height
	var maxHeight int64 = -1
	var networkDiff int64 = 0
	for _, adj := range adjustments {
		adjHeight := int64(adj.Height)
		if adjHeight <= height && adjHeight > maxHeight {
			maxHeight = adjHeight
			networkDiff = int64(adj.Difficulty)
		}
	}
	return networkDiff, nil
}

func readLatestData(path string) (Data, error) {
	bs, err := os.ReadFile(path)
	if err != nil {
		return Data{}, fmt.Errorf("reading %s failed: %w", path, err)
	}

	var data Data
	err = json.Unmarshal(bs, &data)
	if err != nil {
		return Data{}, fmt.Errorf("json unmarshal of data: %w", err)
	}
	return data, nil
}

var (
	needle          = cmp.Or(os.Getenv("INTERESTING_DIFFICULTY"), "1E")
	interestingDiff = must(blockchain.ParseDifficulty(needle))
)

// notifyOnInterestingBlocks sends an SMS for very hard blocks. A failed notification is logged and does not stop the scan.
func notifyOnInterestingBlocks(block blockchaininfo.RawBlock, diff blockchain.Difficulty) {
	if diff.RawValue < interestingDiff.RawValue {
		return
	}

	var body bytes.Buffer
	body.WriteString(fmt.Sprintf("hardestblocks: interesting block %v diff %v", block.Height, diff.Format()))
	body.WriteString(" ")
	body.WriteString(fmt.Sprintf("https://mempool.space/block/%v", block.Height))

	config := notify.DefaultConfig()
	message := notify.Message{
		From: os.Getenv("FROM_NUMBER"),
		To:   os.Getenv("TO_NUMBER"),
		Body: body.String(),
	}

	err := notify.Send(config, message)
	if err != nil {
		log.Printf("ERROR: sending block diff notification: %v", err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err) //nolint:forbidigo
	}
	return v
}
