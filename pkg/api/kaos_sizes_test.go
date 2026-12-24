// KAOS (kaos-lake, PRD novelcore/kaos#3183 F-16): new file, Apache-2.0.

package api_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/config"
	"github.com/treeverse/lakefs/pkg/kaos/datacatalog"
	"github.com/treeverse/lakefs/pkg/kv/kvtest"
)

// PRD novelcore/kaos#3183 AC-39, over the real catalog: the size computed for a commit is the sum
// and the count of every object under it, at any depth, and what main gets later does not change it.
func TestKaosSizes_RealCatalog(t *testing.T) {
	_, deps := setupClientWithAdmin(t)
	ctx := t.Context()
	repo := testUniqueRepoName()
	_, err := deps.catalog.CreateRepository(ctx, repo, config.SingleBlockstoreID, onBlock(deps, repo), "main", false)
	require.NoError(t, err)
	put := func(path string, size int64) {
		require.NoError(t, deps.catalog.CreateEntry(ctx, repo, "main", catalog.DBEntry{
			Path: path, PhysicalAddress: path + "-addr", CreationDate: time.Now(), Size: size, Checksum: path,
		}))
	}
	put("images/train/a.jpg", 5_000_000_000)
	put("images/b.jpg", 20)
	put("labels/train/a.txt", 3)
	put("data.yaml", 0)
	sealed, err := deps.catalog.Commit(ctx, repo, "main", "upload", DefaultUserID, nil, nil, nil, false)
	require.NoError(t, err)
	put("images/later.jpg", 1000)
	_, err = deps.catalog.Commit(ctx, repo, "main", "more", DefaultUserID, nil, nil, nil, false)
	require.NoError(t, err)

	s := datacatalog.NewSizes(kvtest.GetStore(ctx, t), deps.catalog)
	_, _, state := s.Get(ctx, repo, sealed.Reference)
	require.Equal(t, datacatalog.SizeCalculating, state)
	var bytes, files *int64
	require.Eventually(t, func() bool {
		bytes, files, state = s.Get(ctx, repo, sealed.Reference)
		return state != datacatalog.SizeCalculating
	}, 10*time.Second, 5*time.Millisecond)
	require.Equal(t, datacatalog.SizeKnown, state)
	require.Equal(t, []int64{5_000_000_023, 4}, []int64{*bytes, *files})
}
