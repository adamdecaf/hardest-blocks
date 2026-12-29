package mempoolspace_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/adamdecaf/hardest-blocks/pkg/mempoolspace"

	"github.com/stretchr/testify/require"
)

// A cached adjustment covers every block until the next retarget, 2016 blocks later,
// so scanning a block above the last retarget height must not refetch.
func TestEnsureDifficultyAdjustmentsCover_UsesCacheUntilNextRetarget(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs"), 0o755))
	cached := []byte(`[[1798348127,981792,126670117964737,0.940553],[1797059800,979776,134676186573113,0.928232]]`)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docs", "difficulty-adjustments.json"), cached, 0o644))
	t.Chdir(dir)

	// Make any network fetch fail, so the test only passes when the cache is used.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	for _, height := range []int64{981792, 982104, 982208, 981792 + 2015} {
		adjustments, err := mempoolspace.EnsureDifficultyAdjustmentsCover(context.Background(), height)
		require.NoError(t, err, "height %d should be covered by the cache", height)
		require.Len(t, adjustments, 2)
	}

	got, err := os.ReadFile(filepath.Join(dir, "docs", "difficulty-adjustments.json"))
	require.NoError(t, err)
	require.Equal(t, string(cached), string(got), "cache should be left unchanged")
}
