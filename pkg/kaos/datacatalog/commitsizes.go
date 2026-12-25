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
	"time"

	"github.com/treeverse/lakefs/pkg/graveler"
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
	// SizeError: the lake could not read the repository or the commit this time. It says nothing
	// about the commit: ask again, and keep no answer from it.
	SizeError = "error"

	// MaxCommitSizes is how many commits one request may ask for.
	MaxCommitSizes = 64
	// maxCommitSizesBody bounds the request body.
	maxCommitSizesBody = 32 << 10
	// commitSizesParallel bounds the commits being read at once.
	commitSizesParallel = 8
	// commitSizesTimeout bounds one request: what is not read by then answers SizeError.
	commitSizesTimeout = 5 * time.Second
)

// commitID is a full commit id. A branch, a tag or an expression is not asked for by this route.
var commitID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// CommitRef names one commit of one repository.
type CommitRef struct {
	Repository string `json:"repository"`
	Commit     string `json:"commit"`
}

// CommitSize is the answer for one CommitRef: State is SizeKnown (with Bytes and Files),
// SizeUnknown (the commit is there, no size is recorded or kept for it), SizeNotFound or
// SizeError.
type CommitSize struct {
	CommitRef
	State string `json:"state"`
	Bytes *int64 `json:"bytes,omitempty"`
	Files *int64 `json:"files,omitempty"`
}

// Kept returns the size an earlier computation kept for commit, or nils. It never starts one.
func (s *Sizes) Kept(ctx context.Context, repo, commit string) (bytes, files *int64) {
	bytes, files, err := s.kept(ctx, repo, commit)
	if err != nil {
		logging.FromContext(ctx).WithError(err).WithField("repository", repo).WithField("commit", commit).
			Warn("Dataset size record not read")
	}
	return bytes, files
}

// kept is Kept, with the store's error: nils and no error mean that nothing is kept.
func (s *Sizes) kept(ctx context.Context, repo, commit string) (bytes, files *int64, err error) {
	if s == nil {
		return nil, nil, nil
	}
	rec, err := s.load(ctx, repo+"/"+commit)
	if errors.Is(err, kv.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &rec.Bytes, &rec.Files, nil
}

// CommitSizes answers refs in order, within commitSizesTimeout. A reference that is not a
// `dataset-*` name with a full commit id, a repository that is not labelled a dataset and a
// commit the repository does not have are SizeNotFound; a read the store failed (or that ran out
// of time) is SizeError, never SizeNotFound, so that nobody keeps a wrong "no such commit". It
// reads each repository's labels once and each asked commit once (twice for a merge), however
// often a pair is repeated, commitSizesParallel at a time, and no object.
func CommitSizes(ctx context.Context, c Catalog, refs []CommitRef) []CommitSize {
	ctx, cancel := context.WithTimeout(ctx, commitSizesTimeout)
	defer cancel()
	out := make([]CommitSize, len(refs))
	repoState := map[string]*string{}
	pairs := map[CommitRef]*CommitSize{}
	for i, ref := range refs {
		out[i] = CommitSize{CommitRef: ref, State: SizeNotFound}
		if !repos.ValidName(ref.Repository, repos.DatasetPrefix) || !commitID.MatchString(ref.Commit) {
			continue
		}
		if repoState[ref.Repository] == nil {
			repoState[ref.Repository] = new(string)
		}
		if pairs[ref] == nil {
			pairs[ref] = &CommitSize{CommitRef: ref}
		}
	}
	var g errgroup.Group
	g.SetLimit(commitSizesParallel)
	for repo, state := range repoState {
		g.Go(func() error {
			*state = datasetState(ctx, c, repo)
			return nil
		})
	}
	_ = g.Wait()
	kept := sizesOf(c)
	for ref, answer := range pairs {
		if answer.State = *repoState[ref.Repository]; answer.State != "" {
			continue
		}
		g.Go(func() error {
			answer.State, answer.Bytes, answer.Files = commitSize(ctx, c, kept, ref)
			return nil
		})
	}
	_ = g.Wait()
	for i, ref := range refs {
		if answer := pairs[ref]; answer != nil {
			out[i] = *answer
		}
	}
	return out
}

// datasetState is "" for a repository labelled a dataset, else the state of every commit asked
// of it.
func datasetState(ctx context.Context, c Catalog, repo string) string {
	md, err := c.GetRepositoryMetadata(ctx, repo)
	switch {
	case errors.Is(err, graveler.ErrNotFound):
		return SizeNotFound
	case err != nil:
		logging.FromContext(ctx).WithError(err).WithField("repository", repo).Warn("Dataset labels not read for a size by commit")
		return SizeError
	case md[repos.KeyKind] != repos.KindDataset:
		return SizeNotFound
	}
	return ""
}

// commitSize answers one commit of a dataset. The catalog resolves what it is given as a
// reference: a full commit id the repository does not have falls through to a branch or a tag of
// that name. So the answer counts only when the commit read is the one asked for.
func commitSize(ctx context.Context, c Catalog, kept *Sizes, ref CommitRef) (state string, bytes, files *int64) {
	failed := func(err error) (string, *int64, *int64) {
		if errors.Is(err, graveler.ErrNotFound) {
			return SizeNotFound, nil, nil
		}
		logging.FromContext(ctx).WithError(err).WithField("repository", ref.Repository).WithField("commit", ref.Commit).
			Warn("Dataset size by commit not read")
		return SizeError, nil, nil
	}
	log, err := c.GetCommit(ctx, ref.Repository, ref.Commit)
	if err != nil {
		return failed(err)
	}
	if log.Reference != ref.Commit {
		return SizeNotFound, nil, nil
	}
	bytes, files = totals(log.Metadata)
	if bytes == nil && len(log.Parents) == 2 {
		// A merge whose tree is exactly its source's has its source's size, as in size.
		src, err := c.GetCommit(ctx, ref.Repository, log.Parents[1])
		switch {
		case err != nil && !errors.Is(err, graveler.ErrNotFound):
			return failed(err)
		case err == nil && src.Reference == log.Parents[1] && src.MetaRangeID == log.MetaRangeID:
			bytes, files = totals(src.Metadata)
		}
	}
	if bytes == nil {
		if bytes, files, err = kept.kept(ctx, ref.Repository, ref.Commit); err != nil {
			return failed(err)
		}
	}
	if bytes == nil || files == nil {
		return SizeUnknown, nil, nil
	}
	return SizeKnown, bytes, files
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
