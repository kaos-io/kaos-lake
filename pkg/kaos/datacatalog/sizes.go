// KAOS (kaos-lake, PRD novelcore/kaos#3183 F-16, D-11): new file, Apache-2.0.

package datacatalog

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/kv"
	"github.com/treeverse/lakefs/pkg/logging"
)

// What an answer says of a version's size, next to the size itself.
const (
	// SizeKnown: bytes and files are present, recorded on the commit or computed here.
	SizeKnown = "known"
	// SizeCalculating: no size yet, it is being computed; ask again.
	SizeCalculating = "calculating"
	// SizeUnknown: no size, and none is on its way (the computation failed or ran out of time, or
	// the commit could not be read).
	SizeUnknown = "unknown"
)

const (
	// SizeParallel is how many versions are listed at once; the others wait their turn.
	SizeParallel = 2
	// SizeTimeout bounds the listing of one version, from the moment it has its turn.
	SizeTimeout = 10 * time.Minute
	// SizeFailureMemory is how long a failed computation answers SizeUnknown before a request
	// starts it again. Each further failure of the same version in a row doubles the wait, up to
	// SizeFailureMax, so a version that can never be sized does not take a slot every half hour.
	SizeFailureMemory = 30 * time.Minute
	SizeFailureMax    = 24 * time.Hour

	// sizesPartition and sizeKeyPrefix place the side records in lakeFS's key-value store: one per
	// repository and commit, at kaos/datasize/<repository>/<commit>.
	sizesPartition = "kaos"
	sizeKeyPrefix  = "datasize/"
	// sizePage is how many objects one listing call asks for.
	sizePage = 10000
)

// Entries is what Sizes reads of the lakeFS catalog: the objects of a commit, never their data.
type Entries interface {
	ListEntries(ctx context.Context, repositoryID, reference, prefix, after, delimiter string, limit int) ([]*catalog.DBEntry, bool, error)
}

// Sizes gives a size to the dataset versions whose commit records none (an older kaos-lib, an edit
// in the lake's own screen, a squashed merge), PRD novelcore/kaos#3183 D-11. The first request for
// such a version answers SizeCalculating at once and starts one computation in the background: a
// listing of the commit that sums the objects' sizes and counts them. The result is kept in the
// key-value store by repository and commit; a commit never changes, so it is never computed again
// and never goes stale, and it outlives the process. A failure is remembered in memory for
// SizeFailureMemory, twice as long after each further failure in a row, up to SizeFailureMax. A computation the process did not finish left nothing and starts again on
// the next request.
type Sizes struct {
	store   kv.Store
	entries Entries
	timeout time.Duration
	now     func() time.Time
	slots   chan struct{}
	wg      sync.WaitGroup

	mu      sync.Mutex
	running map[string]struct{}    // by key: computing, or waiting for a slot
	failed  map[string]sizeFailure // by key: the failures since the last success
}

// sizeFailure is what is remembered of a version whose computation failed.
type sizeFailure struct {
	at    time.Time // the last failure
	count int       // failures in a row
}

// failureWait is how long the nth failure in a row is remembered: SizeFailureMemory, doubled for
// each failure after the first, at most SizeFailureMax.
func failureWait(n int) time.Duration {
	wait := SizeFailureMemory
	for i := 1; i < n && wait < SizeFailureMax; i++ {
		wait *= 2
	}
	return min(wait, SizeFailureMax)
}

// NewSizes returns a Sizes that keeps its results in store and lists with entries.
func NewSizes(store kv.Store, entries Entries) *Sizes {
	return &Sizes{store: store, entries: entries, timeout: SizeTimeout, now: time.Now,
		slots: make(chan struct{}, SizeParallel), running: map[string]struct{}{}, failed: map[string]sizeFailure{}}
}

// sizeRecord is the stored result of one computation.
type sizeRecord struct {
	Bytes      int64     `json:"bytes"`
	Files      int64     `json:"files"`
	ComputedAt time.Time `json:"computedAt"`
}

// Get returns the kept size of commit with SizeKnown; else no size, with SizeCalculating when a
// computation is running or was just started, or SizeUnknown. It never waits for a computation.
func (s *Sizes) Get(ctx context.Context, repo, commit string) (bytes, files *int64, state string) {
	key := repo + "/" + commit
	s.mu.Lock()
	state = s.pending(key)
	s.mu.Unlock()
	if state != "" {
		return nil, nil, state
	}
	rec, err := s.load(ctx, key)
	switch {
	case err == nil:
		return &rec.Bytes, &rec.Files, SizeKnown
	case !errors.Is(err, kv.ErrNotFound):
		// Not a reason to list: the result could not be kept either.
		logging.FromContext(ctx).WithError(err).WithField("repository", repo).WithField("commit", commit).
			Warn("Dataset size record not read")
		return nil, nil, SizeUnknown
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if state = s.pending(key); state != "" {
		return nil, nil, state
	}
	s.running[key] = struct{}{}
	s.wg.Add(1)
	go s.compute(repo, commit, key)
	return nil, nil, SizeCalculating
}

// pending returns SizeCalculating when key is being computed, SizeUnknown when its failure is
// still remembered, else nothing. A failure whose wait is over stays counted until a success. The
// caller holds mu.
func (s *Sizes) pending(key string) string {
	if _, ok := s.running[key]; ok {
		return SizeCalculating
	}
	if f, ok := s.failed[key]; ok && s.now().Sub(f.at) < failureWait(f.count) {
		return SizeUnknown
	}
	return ""
}

// compute sizes commit in its turn and keeps the result, or remembers the failure. It runs under
// its own context: the request that started it has been answered.
func (s *Sizes) compute(repo, commit, key string) {
	defer s.wg.Done()
	s.slots <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	err := s.sum(ctx, repo, commit, key)
	cancel()
	<-s.slots
	log := logging.ContextUnavailable().WithField("repository", repo).WithField("commit", commit)
	// The record is written before the key stops running, so no request in between starts again.
	s.mu.Lock()
	delete(s.running, key)
	if err != nil {
		s.failed[key] = sizeFailure{at: s.now(), count: s.failed[key].count + 1}
	} else {
		delete(s.failed, key)
	}
	s.mu.Unlock()
	if err != nil {
		log.WithError(err).Warn("Dataset size not computed")
	}
}

// sum lists commit's objects, page by page, and stores their total size and count.
func (s *Sizes) sum(ctx context.Context, repo, commit, key string) error {
	// Another replica, or a computation that was finishing when this one was asked for, kept it.
	if _, err := s.load(ctx, key); err == nil {
		return nil
	}
	rec := sizeRecord{}
	after := ""
	for {
		// The time limit ends the listing here even when the catalog would go on.
		if err := ctx.Err(); err != nil {
			return err
		}
		page, more, err := s.entries.ListEntries(ctx, repo, commit, "", after, "", sizePage)
		if err != nil {
			return err
		}
		for _, e := range page {
			after = e.Path
			if e.CommonLevel {
				continue
			}
			rec.Bytes += e.Size
			rec.Files++
		}
		if !more || len(page) == 0 {
			break
		}
	}
	rec.ComputedAt = s.now().UTC()
	value, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.store.Set(ctx, []byte(sizesPartition), []byte(sizeKeyPrefix+key), value)
}

// load returns the stored record of key; kv.ErrNotFound when there is none or it cannot be parsed
// (it is then computed again and replaced).
func (s *Sizes) load(ctx context.Context, key string) (*sizeRecord, error) {
	res, err := s.store.Get(ctx, []byte(sizesPartition), []byte(sizeKeyPrefix+key))
	if err != nil {
		return nil, err
	}
	rec := &sizeRecord{}
	if err := json.Unmarshal(res.Value, rec); err != nil || rec.Bytes < 0 || rec.Files < 0 {
		return nil, kv.ErrNotFound
	}
	return rec, nil
}

// of returns commit's size as size does and its state: recorded on the commit, else from s. A nil
// *Sizes answers what size does, with no state.
func (s *Sizes) of(ctx context.Context, c Catalog, repo, commit string) (bytes, files *int64, state string) {
	bytes, files, read := size(ctx, c, repo, commit)
	switch {
	case s == nil:
		return bytes, files, ""
	case bytes != nil:
		return bytes, files, SizeKnown
	case !read:
		return nil, nil, SizeUnknown
	}
	return s.Get(ctx, repo, commit)
}

// withSizes is a Catalog whose listings state each size's state and compute the missing ones.
type withSizes struct {
	Catalog
	sizes *Sizes
}

// WithSizes returns c for List, SharedWith and Cache.List to give every version a SizeState and
// compute the sizes no commit records; c itself when s is nil.
func WithSizes(c Catalog, s *Sizes) Catalog {
	if s == nil {
		return c
	}
	return withSizes{Catalog: c, sizes: s}
}

func sizesOf(c Catalog) *Sizes {
	if w, ok := c.(withSizes); ok {
		return w.sizes
	}
	return nil
}

var (
	activeMu    sync.RWMutex
	activeSizes *Sizes
)

// ConfigureSizes makes the Sizes over store and entries the one the API serves (called once, by
// lakefs run). A nil store configures none.
func ConfigureSizes(store kv.Store, entries Entries) {
	activeMu.Lock()
	defer activeMu.Unlock()
	if store == nil {
		activeSizes = nil
		return
	}
	activeSizes = NewSizes(store, entries)
}

// ActiveSizes returns the configured Sizes, or nil.
func ActiveSizes() *Sizes {
	activeMu.RLock()
	defer activeMu.RUnlock()
	return activeSizes
}
