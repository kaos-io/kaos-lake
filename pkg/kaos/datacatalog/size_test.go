// KAOS (kaos-lake, PRD novelcore/kaos#3183 F-01): new file, Apache-2.0.

package datacatalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/kaos/datacatalog"
)

// sized is one dataset whose versions, and main's head, are commits with the given metadata; a
// commit without an entry cannot be read.
type sized struct {
	tags    []*catalog.Tag
	head    string
	commits map[string]catalog.Metadata
	parents map[string][]string // first parent is a merge's destination, second its source
	trees   map[string]string   // meta-range id

	mu    sync.Mutex
	reads []string
	lists int
}

func (s *sized) ListRepositories(context.Context, int, string, string, string, ...catalog.ListRepositoriesOptionsFunc) ([]*catalog.Repository, bool, error) {
	return []*catalog.Repository{{Name: "dataset-cars", DefaultBranch: "main"}}, false, nil
}
func (s *sized) GetRepositoryMetadata(context.Context, string) (graveler.RepositoryMetadata, error) {
	return graveler.RepositoryMetadata{"kaos.kind": "dataset"}, nil
}
func (s *sized) ListTags(context.Context, string, string, int, string) ([]*catalog.Tag, bool, error) {
	return s.tags, false, nil
}
func (s *sized) GetBranchReference(context.Context, string, string) (string, error) {
	return s.head, nil
}
func (s *sized) GetCommit(_ context.Context, _, ref string) (*catalog.CommitLog, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = append(s.reads, ref)
	md, ok := s.commits[ref]
	if !ok {
		return nil, errors.New("commit not read")
	}
	return &catalog.CommitLog{Reference: ref, Metadata: md, Parents: s.parents[ref], MetaRangeID: s.trees[ref]}, nil
}

// ListEntries is how objects are walked; sizing a version must never do that.
func (s *sized) ListEntries(context.Context, string, string, string, string, string, int) ([]*catalog.DBEntry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists++
	return nil, false, nil
}

func totals(bytes, files string) catalog.Metadata {
	return catalog.Metadata{"kaos.bytes": bytes, "kaos.files": files}
}

// PRD novelcore/kaos#3183 F-01: a version's size is what its commit records; anything else is
// unknown, which is absent, never zero.
func TestList_Sizes(t *testing.T) {
	cases := []struct {
		name string
		md   catalog.Metadata // nil: the commit cannot be read
		want string           // the size fields of the version, as JSON
	}{
		{"both", totals("1234", "5"), `,"bytes":1234,"files":5`},
		{"recorded zero", totals("0", "0"), `,"bytes":0,"files":0`},
		{"above 32 bits", totals("5000000000", "1"), `,"bytes":5000000000,"files":1`},
		{"no metadata", catalog.Metadata{}, ""},
		{"bytes only", catalog.Metadata{"kaos.bytes": "1"}, ""},
		{"files only", catalog.Metadata{"kaos.files": "1"}, ""},
		{"not a number", totals("abc", "5"), ""},
		{"files not a number", totals("5", "1.5"), ""},
		{"negative bytes", totals("-1", "5"), ""},
		{"negative files", totals("5", "-1"), ""},
		{"empty", totals("", ""), ""},
		{"overflow", totals("99999999999999999999", "1"), ""},
		{"unreadable commit", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &sized{tags: []*catalog.Tag{{ID: "v1", CommitID: "c1"}, {ID: "v2", CommitID: "ok"}}, head: "h",
				commits: map[string]catalog.Metadata{"ok": totals("7", "2")}}
			if tc.md != nil {
				s.commits["c1"], s.commits["h"] = tc.md, tc.md
			}
			got, err := datacatalog.List(t.Context(), s)
			require.NoError(t, err)
			raw, err := json.Marshal(got)
			require.NoError(t, err)
			latest := map[string]string{
				"both":          `,"latestBytes":1234,"latestFiles":5`,
				"recorded zero": `,"latestBytes":0,"latestFiles":0`,
				"above 32 bits": `,"latestBytes":5000000000,"latestFiles":1`,
			}[tc.name]
			require.JSONEq(t, `[{"name":"dataset-cars","latest":"h"`+latest+`,"versions":[
				{"tag":"v2","commit":"ok","bytes":7,"files":2},{"tag":"v1","commit":"c1"`+tc.want+`}]}]`, string(raw))
			slices.Sort(s.reads)
			require.Equal(t, []string{"c1", "h", "ok"}, s.reads, "one commit read per listed version and one for main's head")
			require.Zero(t, s.lists, "no object listing")
		})
	}
}

// Tags the catalog does not list (a kept run's k-*) are never read.
func TestList_SizesOnlyListedVersions(t *testing.T) {
	s := &sized{tags: []*catalog.Tag{{ID: "k-7f3a", CommitID: "kept"}}, head: "h"}
	_, err := datacatalog.List(t.Context(), s)
	require.NoError(t, err)
	require.Equal(t, []string{"h"}, s.reads, "main's head only")
}

// PRD novelcore/kaos#3183 F-01: a release tags main's head, usually the merge of an upload's pull
// request, which records no totals. They are the source commit's (the second parent) when the
// merged tree is exactly the source tree; in every other case the size stays unknown.
func TestList_SizesOfMergeCommits(t *testing.T) {
	merge := []string{"dest", "src"}
	cases := []struct {
		name    string
		md      catalog.Metadata // the tagged and head commit "m"
		parents []string
		dest    catalog.Metadata // nil: the commit cannot be read
		src     catalog.Metadata
		srcTree string
		want    []int64  // bytes, files; nil: unknown
		reads   []string // for one sizing of "m"
	}{
		{name: "source tree equals merged tree", parents: merge, src: totals("10", "2"), srcTree: "t",
			want: []int64{10, 2}, reads: []string{"m", "src"}},
		{name: "invalid own totals", md: catalog.Metadata{"kaos.bytes": "1"}, parents: merge, src: totals("10", "2"), srcTree: "t",
			want: []int64{10, 2}, reads: []string{"m", "src"}},
		{name: "source tree differs", parents: merge, src: totals("10", "2"), srcTree: "other",
			reads: []string{"m", "src"}},
		{name: "source without totals", parents: merge, src: catalog.Metadata{}, srcTree: "t",
			reads: []string{"m", "src"}},
		{name: "first parent is never used", parents: merge, dest: totals("10", "2"), src: catalog.Metadata{}, srcTree: "t",
			reads: []string{"m", "src"}},
		{name: "source unreadable", parents: merge, reads: []string{"m", "src"}},
		{name: "own totals", md: totals("3", "1"), parents: merge, src: totals("10", "2"), srcTree: "t",
			want: []int64{3, 1}, reads: []string{"m"}},
		{name: "single parent", parents: []string{"src"}, src: totals("10", "2"), srcTree: "t", reads: []string{"m"}},
		{name: "three parents", parents: []string{"dest", "src", "more"}, src: totals("10", "2"), srcTree: "t",
			reads: []string{"m"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md := tc.md
			if md == nil {
				md = catalog.Metadata{}
			}
			// "dest" has the merged tree too, and a parent of "src" has totals: neither counts.
			s := &sized{tags: []*catalog.Tag{{ID: "v1", CommitID: "m"}}, head: "m",
				commits: map[string]catalog.Metadata{"m": md, "older": totals("99", "9")},
				parents: map[string][]string{"m": tc.parents, "src": {"dest", "older"}},
				trees:   map[string]string{"m": "t", "dest": "t", "older": "t", "src": tc.srcTree}}
			if tc.dest != nil {
				s.commits["dest"] = tc.dest
			}
			if tc.src != nil {
				s.commits["src"] = tc.src
			}
			got, err := datacatalog.List(t.Context(), s)
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Len(t, got[0].Versions, 1)
			v, d := got[0].Versions[0], got[0]
			if tc.want == nil {
				require.Nil(t, v.Bytes)
				require.Nil(t, v.Files)
				require.Nil(t, d.LatestBytes)
				require.Nil(t, d.LatestFiles)
			} else {
				require.NotNil(t, v.Bytes)
				require.NotNil(t, d.LatestBytes)
				require.Equal(t, tc.want, []int64{*v.Bytes, *v.Files})
				require.Equal(t, tc.want, []int64{*d.LatestBytes, *d.LatestFiles})
			}
			// The version and latest are both "m": each is sized once.
			require.Equal(t, append(slices.Clone(tc.reads), tc.reads...), s.reads)
			require.Zero(t, s.lists, "no object listing")
		})
	}
}
