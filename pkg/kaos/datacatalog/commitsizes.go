// KAOS (kaos-lake, PRD novelcore/kaos#3183 F-19, AC-49): new file, Apache-2.0.

package datacatalog

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/treeverse/lakefs/pkg/kaos/repos"
	"github.com/treeverse/lakefs/pkg/kv"
	"github.com/treeverse/lakefs/pkg/logging"
	"golang.org/x/sync/errgroup"
)

// POST /kaos/v1/catalog/sizes answers the size of given commits of the project's datasets, to the
// callers of GET /kaos/v1/catalog (same tokens, same lake, so the same project). The pool's read
// API asks it for the commits a pipeline's last run read and wrote: a run's sealed commit carries
// only a k-* tag, which the catalog leaves out, and a version read as `latest` is no longer
// main's head once main moves (PRD novelcore/kaos#3183 AC-49).
//
// A size is what the commit records (size), else what an earlier listing kept for it (Sizes).
// Nothing is listed and no computation is started here: a commit with neither answers
// SizeUnknown, at once.

const (
	// SizeNotFound: the repository is not a dataset of this lake, or it has no such commit.
	SizeNotFound = "not_found"

	// MaxCommitSizes is how many commits one request may ask for.
	MaxCommitSizes = 64
	// maxCommitSizesBody bounds the request body.
	maxCommitSizesBody = 32 << 10
	// commitSizesParallel bounds the commits being read at once.
	commitSizesParallel = 8
)

// commitID is a full commit id. A branch, a tag or an expression is not asked for by this route.
var commitID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// CommitRef names one commit of one repository.
type CommitRef struct {
	Repository string `json:"repository"`
	Commit     string `json:"commit"`
}

// CommitSize is the answer for one CommitRef: State is SizeKnown (with Bytes and Files),
// SizeUnknown (the commit is there, no size is recorded or kept for it) or SizeNotFound.
type CommitSize struct {
	CommitRef
	State string `json:"state"`
	Bytes *int64 `json:"bytes,omitempty"`
	Files *int64 `json:"files,omitempty"`
}

// Kept returns the size an earlier computation kept for commit, or nils. It never starts one.
func (s *Sizes) Kept(ctx context.Context, repo, commit string) (bytes, files *int64) {
	if s == nil {
		return nil, nil
	}
	rec, err := s.load(ctx, repo+"/"+commit)
	if err != nil {
		if !errors.Is(err, kv.ErrNotFound) {
			logging.FromContext(ctx).WithError(err).WithField("repository", repo).WithField("commit", commit).
				Warn("Dataset size record not read")
		}
		return nil, nil
	}
	return &rec.Bytes, &rec.Files
}

// CommitSizes answers refs in order. A reference that is not a `dataset-*` name with a full
// commit id, a repository that is not labelled a dataset and a commit that cannot be read are
// SizeNotFound. It reads each repository's labels once and each commit once (twice for a merge),
// and no object.
func CommitSizes(ctx context.Context, c Catalog, refs []CommitRef) []CommitSize {
	out := make([]CommitSize, len(refs))
	datasets := map[string]bool{}
	for i, ref := range refs {
		out[i] = CommitSize{CommitRef: ref, State: SizeNotFound}
		if !repos.ValidName(ref.Repository, repos.DatasetPrefix) || !commitID.MatchString(ref.Commit) {
			continue
		}
		if _, seen := datasets[ref.Repository]; !seen {
			md, err := c.GetRepositoryMetadata(ctx, ref.Repository)
			datasets[ref.Repository] = err == nil && md[repos.KeyKind] == repos.KindDataset
		}
	}
	kept := sizesOf(c)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(commitSizesParallel)
	for i, ref := range refs {
		if !datasets[ref.Repository] || !commitID.MatchString(ref.Commit) {
			continue
		}
		g.Go(func() error {
			bytes, files, read := size(gctx, c, ref.Repository, ref.Commit)
			if !read {
				return nil
			}
			if bytes == nil {
				bytes, files = kept.Kept(gctx, ref.Repository, ref.Commit)
			}
			out[i].State = SizeUnknown
			if bytes != nil && files != nil {
				out[i].State, out[i].Bytes, out[i].Files = SizeKnown, bytes, files
			}
			return nil
		})
	}
	_ = g.Wait()
	return out
}

// ServeSizes answers POST /kaos/v1/catalog/sizes: {"commits":[{"repository","commit"}]}, at most
// MaxCommitSizes of them, with {"sizes":[{"repository","commit","state","bytes","files"}]} in the
// same order. It admits whom ServeHTTP admits.
func (h Handler) ServeSizes(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "a service-account token is required as bearer"})
		return
	}
	if err := h.authorize(r.Context(), token); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "token not accepted for the catalog"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxCommitSizesBody+1))
	var req struct {
		Commits []CommitRef `json:"commits"`
	}
	if err != nil || len(body) > maxCommitSizesBody || json.Unmarshal(body, &req) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": `the body must be {"commits":[{"repository":"dataset-...","commit":"<commit id>"}]}`})
		return
	}
	if len(req.Commits) > MaxCommitSizes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "at most 64 commits in one request"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sizes": CommitSizes(r.Context(), h.Catalog, req.Commits)})
}
