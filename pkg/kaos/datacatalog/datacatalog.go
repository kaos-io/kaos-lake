// KAOS (kaos-lake, PRD novelcore/kaos#1283 F-07, D-05, F-12): new file, Apache-2.0.

// Package datacatalog serves the project's datasets and their versions, read-only, to the trusted
// step that offers them in pipelines' dataset dropdown: names, versions and locations, never data.
// Callers are pods of the project's own namespaces, by their service-account token. With sharing
// on (pkg/kaos/sharing), the datasets sibling projects share with this one follow the project's
// own, named <owner>/<dataset>.
package datacatalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/kaos/repos"
	"github.com/treeverse/lakefs/pkg/logging"
	"golang.org/x/sync/errgroup"
)

// Catalog is what the handler reads of the lakeFS catalog.
type Catalog interface {
	ListRepositories(ctx context.Context, limit int, prefix, searchString, after string, opts ...catalog.ListRepositoriesOptionsFunc) ([]*catalog.Repository, bool, error)
	GetRepositoryMetadata(ctx context.Context, repository string) (graveler.RepositoryMetadata, error)
	ListTags(ctx context.Context, repositoryID string, prefix string, limit int, after string) ([]*catalog.Tag, bool, error)
	GetBranchReference(ctx context.Context, repositoryID string, branch string) (string, error)
	GetCommit(ctx context.Context, repositoryID string, reference string) (*catalog.CommitLog, error)
}

// The totals kaos-lib records on a commit it seals, as decimal strings (PRD novelcore/kaos#3183).
const (
	metaBytes = "kaos.bytes"
	metaFiles = "kaos.files"
)

// Version is one version of a dataset: a release people numbered (vN), or a commit someone named
// with any other tag (PRD novelcore/kaos#1911 D-03).
type Version struct {
	Tag    string `json:"tag"`
	Commit string `json:"commit"`
	// Bytes and Files are the version's size (see size); both nil when unknown.
	Bytes *int64 `json:"bytes,omitempty"`
	Files *int64 `json:"files,omitempty"`
	// SizeState says why: SizeKnown, SizeCalculating or SizeUnknown (see Sizes); empty when the
	// catalog is listed without Sizes.
	SizeState string `json:"sizeState,omitempty"`
}

// Dataset is one dataset of the catalog.
type Dataset struct {
	Name string `json:"name"`
	// Owner is the project a shared dataset belongs to; empty for the project's own datasets.
	Owner       string    `json:"owner,omitempty"`
	Default     bool      `json:"default,omitempty"`
	Description string    `json:"description,omitempty"`
	Location    string    `json:"location,omitempty"`
	Template    string    `json:"template,omitempty"` // kaos.template, when made from one
	Latest      string    `json:"latest,omitempty"`   // main's head commit
	Versions    []Version `json:"versions"`           // vN newest first, then named versions by name
	// LatestBytes and LatestFiles are the size at Latest; both nil when unknown.
	LatestBytes *int64 `json:"latestBytes,omitempty"`
	LatestFiles *int64 `json:"latestFiles,omitempty"`
	// LatestSizeState is the SizeState of the size at Latest.
	LatestSizeState string `json:"latestSizeState,omitempty"`
}

// List returns the datasets (dataset-* repositories labelled a dataset) with their versions.
func List(ctx context.Context, c Catalog) ([]Dataset, error) {
	return list(ctx, c, func(graveler.RepositoryMetadata) bool { return true })
}

// SharedWith returns the datasets whose kaos.shared_with names one of projects, as another project
// sees them: never the default, and nothing about who else they are shared with.
func SharedWith(ctx context.Context, c Catalog, projects []string) ([]Dataset, error) {
	out, err := list(ctx, c, func(md graveler.RepositoryMetadata) bool {
		return slices.ContainsFunc(repos.SharedWith(md[repos.KeySharedWith]), func(p string) bool {
			return slices.Contains(projects, p)
		})
	})
	for i := range out {
		out[i].Default = false
	}
	return out, err
}

// listParallel bounds the datasets being read (metadata, tags, branch head, commits) at once.
const listParallel = 8

// list returns the datasets whose metadata keep accepts, in the catalog's order.
func list(ctx context.Context, c Catalog, keep func(graveler.RepositoryMetadata) bool) ([]Dataset, error) {
	var all []*catalog.Repository
	after := ""
	for {
		page, more, err := c.ListRepositories(ctx, 100, repos.DatasetPrefix, "", after)
		if err != nil {
			return nil, err
		}
		if len(page) > 0 {
			after = page[len(page)-1].Name
		}
		all = append(all, page...)
		if !more || len(page) == 0 {
			break
		}
	}
	sizes := sizesOf(c)
	// One slot per repository, so the order does not depend on which read finishes first.
	found := make([]*Dataset, len(all))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(listParallel)
	for i, r := range all {
		g.Go(func() error {
			md, err := c.GetRepositoryMetadata(gctx, r.Name)
			if err != nil {
				return err
			}
			if md[repos.KeyKind] != repos.KindDataset || !keep(md) {
				return nil
			}
			d := &Dataset{Name: r.Name, Default: md[repos.KeyDefault] == "true",
				Description: md[repos.KeyDescription], Location: md[repos.KeyLocation], Template: md[repos.KeyTemplate]}
			if d.Versions, err = versions(gctx, c, r.Name); err != nil {
				return err
			}
			for i := range d.Versions {
				v := &d.Versions[i]
				v.Bytes, v.Files, v.SizeState = sizes.of(gctx, c, r.Name, v.Commit)
			}
			if head, err := c.GetBranchReference(gctx, r.Name, r.DefaultBranch); err == nil {
				d.Latest = head
				d.LatestBytes, d.LatestFiles, d.LatestSizeState = sizes.of(gctx, c, r.Name, head)
			}
			found[i] = d
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	var out []Dataset
	for _, d := range found {
		if d != nil {
			out = append(out, *d)
		}
	}
	return out, nil
}

// size returns commit's totals, without reading any object: the ones it records, else, for a merge
// whose tree is exactly its source's, the source's. A release tags main's head, usually the merge of
// an upload's pull request, which records none (PRD novelcore/kaos#3183 F-01). It returns nils when
// the size is not known: a size is never worth failing the catalog for. read reports whether commit
// itself could be read.
func size(ctx context.Context, c Catalog, repo, commit string) (bytes, files *int64, read bool) {
	log := readCommit(ctx, c, repo, commit)
	if log == nil {
		return nil, nil, false
	}
	if b, f := totals(log.Metadata); b != nil {
		return b, f, true
	}
	if len(log.Parents) != 2 {
		return nil, nil, true
	}
	// The second parent is the merge's source, the first its destination. One step only.
	src := readCommit(ctx, c, repo, log.Parents[1])
	if src == nil || src.MetaRangeID != log.MetaRangeID {
		return nil, nil, true
	}
	b, f := totals(src.Metadata)
	return b, f, true
}

// readCommit returns commit, or nil when it cannot be read.
func readCommit(ctx context.Context, c Catalog, repo, commit string) *catalog.CommitLog {
	log, err := c.GetCommit(ctx, repo, commit)
	if err != nil {
		logging.FromContext(ctx).WithError(err).WithField("repository", repo).WithField("commit", commit).
			Debug("Dataset size not read")
		return nil
	}
	return log
}

// totals parses the totals in md; both nil unless it records both.
func totals(md catalog.Metadata) (*int64, *int64) {
	// 63 bits: a non-negative value that fits an int64.
	bytes, errBytes := strconv.ParseUint(md[metaBytes], 10, 63)
	files, errFiles := strconv.ParseUint(md[metaFiles], 10, 63)
	if errBytes != nil || errFiles != nil {
		return nil, nil
	}
	b, f := int64(bytes), int64(files)
	return &b, &f
}

// versions lists repo's vN tags, newest first, then every other tag by name, as named versions.
// The k-* tags of kept runs are left out: they are not names anyone picks.
func versions(ctx context.Context, c Catalog, repo string) ([]Version, error) {
	numbered, named := []Version{}, []Version{}
	after := ""
	for {
		page, more, err := c.ListTags(ctx, repo, "", 1000, after)
		if err != nil {
			return nil, err
		}
		for _, t := range page {
			after = t.ID
			switch {
			case repos.VersionTag.MatchString(t.ID):
				numbered = append(numbered, Version{Tag: t.ID, Commit: t.CommitID})
			case repos.VersionName(t.ID):
				named = append(named, Version{Tag: t.ID, Commit: t.CommitID})
			}
		}
		if !more || len(page) == 0 {
			break
		}
	}
	n := func(tag string) int { v, _ := strconv.Atoi(strings.TrimPrefix(tag, "v")); return v }
	slices.SortFunc(numbered, func(a, b Version) int { return n(b.Tag) - n(a.Tag) })
	slices.SortFunc(named, func(a, b Version) int { return strings.Compare(a.Tag, b.Tag) })
	return append(numbered, named...), nil
}

// Handler answers GET /kaos/v1/catalog to pods of Namespaces, by their service-account token.
type Handler struct {
	Catalog    Catalog
	Verify     func(ctx context.Context, token string, namespaces []string) (string, error)
	Namespaces []string
	// VerifyWorkload, when set with Workloads, also admits those single service accounts by a
	// token bound to this project's audience; it is tried after Verify.
	VerifyWorkload func(ctx context.Context, token string, workloads []string, project string) (string, error)
	Workloads      []string
	Project        string
	// Shared, when set, returns the datasets sibling projects share with this one, named
	// <owner>/<dataset>, to list after the project's own (pkg/kaos/sharing). It never fails: a
	// peer that cannot be read is left out.
	Shared func(ctx context.Context) []Dataset
	// Cache, when set, shares the project's own datasets between concurrent and near-in-time
	// reads; nil reads the catalog on every request.
	Cache *Cache
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "a service-account token is required as bearer"})
		return
	}
	if err := h.authorize(r.Context(), token); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "token not accepted for the catalog"})
		return
	}
	// The answer depends on nothing about the caller beyond having passed Verify, so every
	// accepted caller of this handler shares one cached listing. The peers' datasets are read
	// after it, from the aggregator's own cache.
	own, err := h.Cache.List(r.Context(), h.Catalog)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	datasets := slices.Clone(own) // own is shared with other readers: never append into it
	if h.Shared != nil {
		datasets = append(datasets, h.Shared(r.Context())...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"datasets": datasets})
}

// Served reports whether GET /kaos/v1/catalog is registered: when any namespace or workload may
// read it.
func Served(namespaces, workloads []string) bool {
	return len(namespaces) > 0 || len(workloads) > 0
}

// authorize admits a token of a namespace, else of a listed workload. A refusal is logged at Debug
// (it happens per request) with every error, which names the namespace and service account, never
// the token.
func (h Handler) authorize(ctx context.Context, token string) error {
	var nsErr, wlErr error
	if len(h.Namespaces) > 0 && h.Verify != nil {
		if _, nsErr = h.Verify(ctx, token, h.Namespaces); nsErr == nil {
			return nil
		}
	}
	if len(h.Workloads) > 0 && h.VerifyWorkload != nil {
		if _, wlErr = h.VerifyWorkload(ctx, token, h.Workloads, h.Project); wlErr == nil {
			return nil
		}
	}
	err := errors.Join(nsErr, wlErr)
	if err == nil {
		err = errors.New("no verifier")
	}
	logging.FromContext(ctx).WithError(err).Debug("Catalog token refused")
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
