package mempoolspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrNotFound is returned when a block (or a height above the chain tip) does not exist.
var ErrNotFound = errors.New("block not found")

// Block is the minimal block data needed to walk the chain.
type Block struct {
	Hash          string
	Height        int64
	PreviousBlock string
	Time          time.Time
}

// Source is a block data provider.
type Source interface {
	Name() string
	HashAtHeight(ctx context.Context, height int64) (string, error)
	Block(ctx context.Context, hash string) (Block, error)
}

// Chain queries several sources in order and returns the first answer.
// A "not found" answer from a source is returned right away, other errors fall through to the next source.
type Chain struct {
	sources []Source
}

// NewChain returns a Chain that tries mempool.space, then blockstream.info and finally blockchain.info.
func NewChain() *Chain {
	return NewChainWithSources(
		NewEsplora("mempool.space", "https://mempool.space/api", nil),
		NewEsplora("blockstream.info", "https://blockstream.info/api", nil),
		NewBlockchainInfo(nil),
	)
}

func NewChainWithSources(sources ...Source) *Chain {
	return &Chain{sources: sources}
}

func (c *Chain) HashAtHeight(ctx context.Context, height int64) (string, error) {
	var errs []error
	for _, src := range c.sources {
		hash, err := src.HashAtHeight(ctx, height)
		if err == nil {
			return hash, nil
		}
		if errors.Is(err, ErrNotFound) {
			return "", err
		}
		errs = append(errs, fmt.Errorf("%s: %w", src.Name(), err))
	}
	return "", fmt.Errorf("all sources failed for height %d: %w", height, errors.Join(errs...))
}

func (c *Chain) Block(ctx context.Context, hash string) (Block, error) {
	var errs []error
	for _, src := range c.sources {
		block, err := src.Block(ctx, hash)
		if err == nil {
			return block, nil
		}
		if errors.Is(err, ErrNotFound) {
			return Block{}, err
		}
		errs = append(errs, fmt.Errorf("%s: %w", src.Name(), err))
	}
	return Block{}, fmt.Errorf("all sources failed for block %s: %w", hash, errors.Join(errs...))
}

// Esplora talks to an Esplora-compatible API (mempool.space and blockstream.info).
type Esplora struct {
	name    string
	baseURL string
	client  *http.Client
}

func NewEsplora(name, baseURL string, client *http.Client) *Esplora {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &Esplora{name: name, baseURL: strings.TrimSuffix(baseURL, "/"), client: client}
}

func (e *Esplora) Name() string { return e.name }

func (e *Esplora) HashAtHeight(ctx context.Context, height int64) (string, error) {
	body, err := get(ctx, e.client, fmt.Sprintf("%s/block-height/%d", e.baseURL, height))
	if err != nil {
		return "", err
	}
	hash := strings.TrimSpace(string(body))
	if len(hash) != 64 {
		return "", fmt.Errorf("unexpected block hash %q", hash)
	}
	return hash, nil
}

func (e *Esplora) Block(ctx context.Context, hash string) (Block, error) {
	body, err := get(ctx, e.client, fmt.Sprintf("%s/block/%s", e.baseURL, hash))
	if err != nil {
		return Block{}, err
	}
	var aux struct {
		ID        string `json:"id"`
		Height    int64  `json:"height"`
		Previous  string `json:"previousblockhash"`
		Timestamp int64  `json:"timestamp"`
	}
	if err := json.Unmarshal(body, &aux); err != nil {
		return Block{}, fmt.Errorf("decoding block: %w", err)
	}
	if aux.ID != hash {
		return Block{}, fmt.Errorf("asked for block %s but got %q", hash, aux.ID)
	}
	return Block{
		Hash:          aux.ID,
		Height:        aux.Height,
		PreviousBlock: aux.Previous,
		Time:          time.Unix(aux.Timestamp, 0).UTC(),
	}, nil
}

// BlockchainInfo is the heavy last-resort source (every response is several MB).
type BlockchainInfo struct {
	client *http.Client
}

func NewBlockchainInfo(client *http.Client) *BlockchainInfo {
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	return &BlockchainInfo{client: client}
}

func (b *BlockchainInfo) Name() string { return "blockchain.info" }

type blockchainInfoBlock struct {
	Hash      string `json:"hash"`
	PrevBlock string `json:"prev_block"`
	MainChain bool   `json:"main_chain"`
	Height    int64  `json:"height"`
	Time      int64  `json:"time"`
}

func (b *BlockchainInfo) HashAtHeight(ctx context.Context, height int64) (string, error) {
	body, err := get(ctx, b.client, fmt.Sprintf("https://blockchain.info/block-height/%d?format=json", height))
	if err != nil {
		return "", err
	}
	var wrapper struct {
		Blocks []blockchainInfoBlock `json:"blocks"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return "", fmt.Errorf("decoding block-height: %w", err)
	}
	for _, blk := range wrapper.Blocks {
		if blk.MainChain {
			return blk.Hash, nil
		}
	}
	return "", ErrNotFound
}

func (b *BlockchainInfo) Block(ctx context.Context, hash string) (Block, error) {
	body, err := get(ctx, b.client, "https://blockchain.info/rawblock/"+hash)
	if err != nil {
		return Block{}, err
	}
	var blk blockchainInfoBlock
	if err := json.Unmarshal(body, &blk); err != nil {
		return Block{}, fmt.Errorf("decoding rawblock: %w", err)
	}
	if blk.Hash != hash {
		return Block{}, fmt.Errorf("asked for block %s but got %q", hash, blk.Hash)
	}
	return Block{Hash: blk.Hash, Height: blk.Height, PreviousBlock: blk.PrevBlock, Time: time.Unix(blk.Time, 0).UTC()}, nil
}

const maxAttempts = 3

// get performs a GET with a few retries on transport errors and 5xx/429 responses.
func get(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 750 * time.Millisecond):
			}
		}
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; hardest-blocks; +https://hardestblocks.org)")

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("reading %s: %w", url, err)
			continue
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			return body, nil
		case resp.StatusCode == http.StatusNotFound:
			return nil, ErrNotFound
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			lastErr = fmt.Errorf("GET %s: HTTP %s", url, strconv.Itoa(resp.StatusCode))
			continue
		default:
			return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
		}
	}
	return nil, lastErr
}
