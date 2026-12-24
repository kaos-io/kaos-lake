// KAOS (kaos-lake, PRD novelcore/kaos#2777 F-23): new file, Apache-2.0.

package repos_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/kaos/repos"
)

// AC-50, AC-52: a dataset gets both labels from a username; anything else gets none.
func TestCreatorLabels(t *testing.T) {
	require.Equal(t, map[string]string{repos.KeyOwner: "alice@acme.com", repos.KeyCreatedBy: "alice@acme.com"},
		repos.CreatorLabels("dataset-cars", "alice@acme.com"))
	require.Equal(t, map[string]string{repos.KeyOwner: "acme-bob", repos.KeyCreatedBy: "acme-bob"},
		repos.CreatorLabels("dataset-cars", "acme-bob"))
	require.Empty(t, repos.CreatorLabels("dataset-cars", ""), "no signed-in account")
	require.Empty(t, repos.CreatorLabels("dataset-cars", "a,b@acme.com"), "not a valid owner")
	require.Empty(t, repos.CreatorLabels("scratch", "alice@acme.com"), "not a dataset")
	require.Empty(t, repos.CreatorLabels("dataset-ab", "alice@acme.com"), "not a dataset's name")
}

// AC-51: kaos.created_by is the platform's; kaos.owner and kaos.tags are people's, in a valid form.
func TestValidateMetadata_OwnerAndTags(t *testing.T) {
	numbered := func(n int) string {
		tags := make([]string, n)
		for i := range tags {
			tags[i] = fmt.Sprintf("t%d", i)
		}
		return strings.Join(tags, ",")
	}
	for _, c := range []struct {
		key, value string
		ok         bool
	}{
		{repos.KeyCreatedBy, "alice@acme.com", false},
		{repos.KeyCreatedBy, "", false},
		{repos.KeyOwner, "bob@acme.com", true},
		{repos.KeyOwner, "Vision team", true},
		{repos.KeyOwner, strings.Repeat("é", 254), true},
		{repos.KeyOwner, strings.Repeat("a", 255), false},
		{repos.KeyOwner, "", false},
		{repos.KeyOwner, "a@acme.com,b@acme.com", false},
		{repos.KeyOwner, "bob\n@acme.com", false},
		{repos.KeyTags, "cars, night,,4k-video,", true},
		{repos.KeyTags, "", true},
		{repos.KeyTags, strings.Repeat("a", 32), true},
		{repos.KeyTags, strings.Repeat("a", 33), false},
		{repos.KeyTags, "Cars", false},
		{repos.KeyTags, "two words", false},
		{repos.KeyTags, "-cars", false},
		{repos.KeyTags, "cars-", false},
		{repos.KeyTags, numbered(20), true},
		{repos.KeyTags, numbered(21), false},
	} {
		err := repos.ValidateMetadata("dataset-cars", map[string]string{c.key: c.value})
		if c.ok {
			require.NoError(t, err, "%s=%q", c.key, c.value)
		} else {
			require.ErrorIs(t, err, repos.ErrInvalid, "%s=%q", c.key, c.value)
		}
	}
	require.ErrorIs(t, repos.ValidateDelete([]string{repos.KeyCreatedBy}), repos.ErrInvalid)
	require.NoError(t, repos.ValidateDelete([]string{repos.KeyOwner, repos.KeyTags}))
}

// AC-52: what the platform creates has no owner and no creator. AC-50: a dataset a person made
// without a template keeps both when the platform labels its kind.
func TestReconcile_OwnerAndCreator(t *testing.T) {
	f := newFake()
	f.add("dataset-cars", repos.CreatorLabels("dataset-cars", "alice@acme.com"))
	declared := repos.Desired("dataset-default", nil, map[string]string{"dataset-clean": "yolo"})
	_, err := repos.Reconcile(t.Context(), f, "", prefix, "", declared)
	require.NoError(t, err)
	for _, name := range []string{"dataset-default", "dataset-clean"} {
		require.Equal(t, repos.KindDataset, f.md[name][repos.KeyKind], name)
		require.NotContains(t, f.md[name], repos.KeyOwner, name)
		require.NotContains(t, f.md[name], repos.KeyCreatedBy, name)
	}
	require.Equal(t, graveler.RepositoryMetadata{repos.KeyKind: repos.KindDataset,
		repos.KeyOwner: "alice@acme.com", repos.KeyCreatedBy: "alice@acme.com"}, f.md["dataset-cars"])
}
