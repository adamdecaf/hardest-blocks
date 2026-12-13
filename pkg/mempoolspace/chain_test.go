package mempoolspace

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChain_FallsBackToNextSource(t *testing.T) {
	hash := strings.Repeat("a", 64)

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer broken.Close()

	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/block-height/5"):
			_, _ = w.Write([]byte(hash))
		case strings.HasPrefix(r.URL.Path, "/block-height/"):
			http.Error(w, "Block height out of range", http.StatusNotFound)
		case r.URL.Path == "/block/"+hash:
			_, _ = w.Write([]byte(`{"id":"` + hash + `","height":5,"previousblockhash":"` + strings.Repeat("b", 64) + `","timestamp":1700000000}`))
		}
	}))
	defer working.Close()

	chain := NewChainWithSources(
		NewEsplora("broken", broken.URL, nil),
		NewEsplora("working", working.URL, nil),
	)

	got, err := chain.HashAtHeight(context.Background(), 5)
	require.NoError(t, err)
	require.Equal(t, hash, got)

	block, err := chain.Block(context.Background(), hash)
	require.NoError(t, err)
	require.Equal(t, int64(5), block.Height)
	require.Equal(t, strings.Repeat("b", 64), block.PreviousBlock)

	_, err = chain.HashAtHeight(context.Background(), 6)
	require.ErrorIs(t, err, ErrNotFound)
}
