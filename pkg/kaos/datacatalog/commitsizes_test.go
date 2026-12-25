// KAOS (kaos-lake, PRD novelcore/kaos#3183 F-19, AC-49): new file, Apache-2.0.

package datacatalog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/kaos/datacatalog"
	"github.com/treeverse/lakefs/pkg/kv/kvtest"
)

// labelled is sized with each repository's own labels; one without an entry does not exist. It
// answers a missing repository or commit as the catalog does, a name in broken with a store
// error, and a name in named as the branch or tag of that name: with the commit it points at.
type labelled struct {
	*sized
	labels map[string]graveler.RepositoryMetadata
	broken map[string]bool
	named  map[string]string
	asked  []string
}

var errStore = errors.New("store: connection refused")

func (l *labelled) GetRepositoryMetadata(_ context.Context, repo string) (graveler.RepositoryMetadata, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, repo)
	if l.broken[repo] {
		return nil, errStore
	}
	md, ok := l.labels[repo]
	if !ok {
		return nil, graveler.ErrRepositoryNotFound
	}
	return md, nil
}

func (l *labelled) GetCommit(ctx context.Context, repo, ref string) (*catalog.CommitLog, error) {
	if l.broken[ref] {
		return nil, errStore
	}
	if to, ok := l.named[ref]; ok {
		return l.sized.GetCommit(ctx, repo, to)
	}
	if _, ok := l.commits[ref]; !ok {
		l.mu.Lock()
		l.reads = append(l.reads, ref)
		l.mu.Unlock()
		return nil, graveler.ErrCommitNotFound
	}
	return l.sized.GetCommit(ctx, repo, ref)
}

func id(c byte) string { return strings.Repeat(string(c), 64) }

// A run's sealed commit (tagged k-* only, so never in the catalog) and an old head of main are
// sized by commit: what the commit records, a merge's source, else unknown; never a listing.
func TestCommitSizes(t *testing.T) {
	s := &labelled{
		sized: &sized{
			commits: map[string]catalog.Metadata{id('a'): totals("1234", "5"), id('b'): {}, id('c'): {}, id('d'): totals("10", "2")},
			parents: map[string][]string{id('c'): {id('b'), id('d')}},
			trees:   map[string]string{id('c'): "t", id('d'): "t"},
		},
		labels: map[string]graveler.RepositoryMetadata{"dataset-cars": {"kaos.kind": "dataset"}, "dataset-draft": {}},
	}
	got := datacatalog.CommitSizes(t.Context(), s, []datacatalog.CommitRef{
		{Repository: "dataset-cars", Commit: id('a')},
		{Repository: "dataset-cars", Commit: id('b')},
		{Repository: "dataset-cars", Commit: id('c')},
		{Repository: "dataset-cars", Commit: id('e')},  // no such commit
		{Repository: "dataset-draft", Commit: id('a')}, // nobody labelled it a dataset
		{Repository: "dataset-gone", Commit: id('a')},
		{Repository: "outputs-cars", Commit: id('a')}, // not a dataset name: never read
		{Repository: "dataset-cars", Commit: "main"},  // a branch is not a commit id
		{Repository: "dataset-cars", Commit: "v1"},
	})
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`[
		{"repository":"dataset-cars","commit":%q,"state":"known","bytes":1234,"files":5},
		{"repository":"dataset-cars","commit":%q,"state":"unknown"},
		{"repository":"dataset-cars","commit":%q,"state":"known","bytes":10,"files":2},
		{"repository":"dataset-cars","commit":%q,"state":"not_found"},
		{"repository":"dataset-draft","commit":%q,"state":"not_found"},
		{"repository":"dataset-gone","commit":%q,"state":"not_found"},
		{"repository":"outputs-cars","commit":%q,"state":"not_found"},
		{"repository":"dataset-cars","commit":"main","state":"not_found"},
		{"repository":"dataset-cars","commit":"v1","state":"not_found"}]`,
		id('a'), id('b'), id('c'), id('e'), id('a'), id('a'), id('a')), string(raw))
	require.Zero(t, s.lists, "no object listing")
	require.ElementsMatch(t, []string{"dataset-cars", "dataset-draft", "dataset-gone"}, s.asked, "each repository's labels once")
	require.NotContains(t, s.reads, "main")
	require.NotContains(t, s.reads, "v1")
}

// A commit with no recorded size answers unknown and starts no computation; a size an earlier
// catalog listing computed and kept is given.
func TestCommitSizes_NeverComputes(t *testing.T) {
	w := &sized{tags: []*catalog.Tag{{ID: "v1", CommitID: id('b')}}, head: id('b'),
		commits: map[string]catalog.Metadata{id('a'): {}, id('b'): {}}}
	sizes := datacatalog.NewSizes(kvtest.GetStore(t.Context(), t), w)
	c := datacatalog.WithSizes(w, sizes)
	refs := []datacatalog.CommitRef{{Repository: "dataset-cars", Commit: id('a')}, {Repository: "dataset-cars", Commit: id('b')}}

	got := datacatalog.CommitSizes(t.Context(), c, refs)
	sizes.Wait()
	require.Equal(t, []string{datacatalog.SizeUnknown, datacatalog.SizeUnknown}, []string{got[0].State, got[1].State})
	require.Zero(t, w.lists, "asking by commit lists nothing")

	// The picker's listing computes the version's size (F-16); by commit it is then known.
	_, err := datacatalog.List(t.Context(), c)
	require.NoError(t, err)
	sizes.Wait()
	got = datacatalog.CommitSizes(t.Context(), c, refs)
	require.Equal(t, datacatalog.SizeUnknown, got[0].State)
	require.Equal(t, datacatalog.SizeKnown, got[1].State)
	require.Equal(t, []int64{0, 0}, []int64{*got[1].Bytes, *got[1].Files})
}

// A full commit id the repository does not have is resolved by the catalog as a branch or a tag
// of that name: that other commit's size is not this one's.
func TestCommitSizes_NotABranchNamedLikeACommit(t *testing.T) {
	s := &labelled{
		sized:  &sized{commits: map[string]catalog.Metadata{id('a'): totals("1234", "5")}},
		labels: map[string]graveler.RepositoryMetadata{"dataset-cars": {"kaos.kind": "dataset"}},
		named:  map[string]string{id('f'): id('a')},
	}
	got := datacatalog.CommitSizes(t.Context(), s, []datacatalog.CommitRef{
		{Repository: "dataset-cars", Commit: id('f')}, {Repository: "dataset-cars", Commit: id('a')}})
	require.Equal(t, datacatalog.SizeNotFound, got[0].State)
	require.Nil(t, got[0].Bytes)
	require.Equal(t, datacatalog.SizeKnown, got[1].State)
}

// What the store failed to read is an error, never "no such commit": a caller would keep that.
func TestCommitSizes_StoreErrorIsNotNotFound(t *testing.T) {
	s := &labelled{
		sized: &sized{
			commits: map[string]catalog.Metadata{id('a'): totals("1", "1"), id('c'): {}},
			parents: map[string][]string{id('c'): {id('a'), id('d')}},
		},
		labels: map[string]graveler.RepositoryMetadata{"dataset-cars": {"kaos.kind": "dataset"}},
		broken: map[string]bool{"dataset-down": true, id('b'): true, id('d'): true},
	}
	got := datacatalog.CommitSizes(t.Context(), s, []datacatalog.CommitRef{
		{Repository: "dataset-down", Commit: id('a')}, // its labels cannot be read
		{Repository: "dataset-cars", Commit: id('b')}, // the commit cannot be read
		{Repository: "dataset-cars", Commit: id('c')}, // a merge whose source cannot be read
		{Repository: "dataset-cars", Commit: id('a')},
		{Repository: "dataset-cars", Commit: id('e')},
	})
	states := make([]string, len(got))
	for i, g := range got {
		states[i] = g.State
	}
	require.Equal(t, []string{datacatalog.SizeError, datacatalog.SizeError, datacatalog.SizeError,
		datacatalog.SizeKnown, datacatalog.SizeNotFound}, states)

	// A request whose time ran out answers error too.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	late := &expiring{labelled: s}
	got = datacatalog.CommitSizes(ctx, late, []datacatalog.CommitRef{{Repository: "dataset-cars", Commit: id('a')}})
	require.Equal(t, datacatalog.SizeError, got[0].State)
}

// expiring fails every read whose context is done, as a store does.
type expiring struct{ *labelled }

func (e *expiring) GetRepositoryMetadata(ctx context.Context, repo string) (graveler.RepositoryMetadata, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return e.labelled.GetRepositoryMetadata(ctx, repo)
}

// A pair asked twice is read once and answered at each place; reads run a few at a time.
func TestCommitSizes_DuplicatesAndBoundedParallelism(t *testing.T) {
	commits := map[string]catalog.Metadata{}
	refs := []datacatalog.CommitRef{}
	for _, c := range "0123456789abcdef" {
		for _, d := range "0123" {
			commit := strings.Repeat(string(c)+string(d), 32)
			commits[commit] = totals("3", "1")
			refs = append(refs, datacatalog.CommitRef{Repository: "dataset-cars", Commit: commit})
		}
	}
	refs = append(refs, refs[:10]...) // repeated pairs
	s := &gauged{labelled: &labelled{
		sized:  &sized{commits: commits},
		labels: map[string]graveler.RepositoryMetadata{"dataset-cars": {"kaos.kind": "dataset"}},
	}}
	got := datacatalog.CommitSizes(t.Context(), s, refs)
	require.Len(t, got, 74)
	for i, g := range got {
		require.Equal(t, datacatalog.SizeKnown, g.State, i)
		require.Equal(t, refs[i], g.CommitRef, "in the order asked")
	}
	require.Len(t, s.reads, 64, "each pair once")
	require.Equal(t, []string{"dataset-cars"}, s.asked)
	require.LessOrEqual(t, s.most.Load(), int32(8))
	require.Greater(t, s.most.Load(), int32(1), "in parallel")
}

// gauged records how many commits are being read at once.
type gauged struct {
	*labelled
	now, most atomic.Int32
}

func (g *gauged) GetCommit(ctx context.Context, repo, ref string) (*catalog.CommitLog, error) {
	n := g.now.Add(1)
	defer g.now.Add(-1)
	for {
		m := g.most.Load()
		if n <= m || g.most.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(2 * time.Millisecond)
	return g.labelled.GetCommit(ctx, repo, ref)
}

// The route admits whom the catalog admits, and bounds what it is asked.
func TestServeSizes(t *testing.T) {
	s := &sized{commits: map[string]catalog.Metadata{id('a'): totals("7", "2")}}
	h := datacatalog.Handler{Catalog: s, Namespaces: []string{"vision-ci"},
		Verify: func(_ context.Context, token string, _ []string) (string, error) {
			if token == "ci-token" {
				return "vision-ci", nil
			}
			return "", errors.New("denied")
		}}
	post := func(auth, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/kaos/v1/catalog/sizes", bytes.NewBufferString(body))
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeSizes(rec, r)
		return rec
	}
	one := `{"commits":[{"repository":"dataset-cars","commit":"` + id('a') + `"}]}`
	require.Equal(t, http.StatusUnauthorized, post("", one).Code)
	require.Equal(t, http.StatusUnauthorized, post("Bearer other", one).Code)
	require.Empty(t, s.reads, "nothing is read for a caller that is not admitted")

	rec := post("Bearer ci-token", one)
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `{"sizes":[{"repository":"dataset-cars","commit":"`+id('a')+`","state":"known","bytes":7,"files":2}]}`, rec.Body.String())
	require.JSONEq(t, `{"sizes":[]}`, post("Bearer ci-token", `{}`).Body.String())

	require.Equal(t, http.StatusBadRequest, post("Bearer ci-token", `not json`).Code)
	many := make([]datacatalog.CommitRef, datacatalog.MaxCommitSizes+1)
	raw, err := json.Marshal(map[string]any{"commits": many})
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, post("Bearer ci-token", string(raw)).Code)
	require.Equal(t, http.StatusBadRequest, post("Bearer ci-token", `{"commits":[],"pad":"`+strings.Repeat("x", 40<<10)+`"}`).Code)
}
