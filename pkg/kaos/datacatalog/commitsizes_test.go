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
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/kaos/datacatalog"
	"github.com/treeverse/lakefs/pkg/kv/kvtest"
)

// labelled is sized with each repository's own labels; one without an entry does not exist.
type labelled struct {
	*sized
	labels map[string]graveler.RepositoryMetadata
	asked  []string
}

func (l *labelled) GetRepositoryMetadata(_ context.Context, repo string) (graveler.RepositoryMetadata, error) {
	l.asked = append(l.asked, repo)
	md, ok := l.labels[repo]
	if !ok {
		return nil, errors.New("repository not found")
	}
	return md, nil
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
