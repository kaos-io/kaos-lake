// KAOS (kaos-lake, PRD novelcore/kaos#2777 F-26, D-14): new file, Apache-2.0.

// Package storagesize keeps what the bucket holds for each repository: on a timer it lists the
// repository's own storage namespace and sums the objects there, so every version's data once,
// data not yet committed and files no version uses any more that the bucket still keeps. lakeFS's
// metadata objects (_lakefs/) are summed apart. Data imported from outside the namespace is not
// there and is not counted, nor are what the bucket keeps of deleted or overwritten objects
// (object versioning, soft delete), which a listing does not show.
package storagesize

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/treeverse/lakefs/pkg/auth"
	"github.com/treeverse/lakefs/pkg/block"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/kv"
	"github.com/treeverse/lakefs/pkg/logging"
	"github.com/treeverse/lakefs/pkg/permissions"
)

const (
	// Path is where the sizes are read.
	Path = "/kaos/v1/storage"

	partition = "kaos"
	sizesKey  = "storage/sizes"
	claimKey  = "storage/claim"

	metaPrefix = "_lakefs/"
	// startDelay is how long after a start the first measurement runs.
	startDelay = 30 * time.Second
	// lease is how long a running measurement holds the claim without renewing it, so a replica
	// that dies in the middle does not block the others for a whole interval.
	lease = 5 * time.Minute
	// minListTimeout bounds the listing of one repository when the interval is shorter.
	minListTimeout = 10 * time.Minute
	maxErrorBytes  = 512
)

var errCap = errors.New("object cap reached")

// Repo is what the bucket holds for one repository.
type Repo struct {
	Repo string `json:"repo"`
	// Bytes and Objects are the data objects under the storage namespace; MetaBytes the size of
	// lakeFS's own objects under its _lakefs/.
	Bytes      int64     `json:"bytes"`
	Objects    int64     `json:"objects"`
	MetaBytes  int64     `json:"meta_bytes"`
	MeasuredAt time.Time `json:"measured_at"`
	// Complete is false when the listing stopped at the cap: the figures are a lower bound.
	Complete bool `json:"complete"`
	// Error is why the latest measurement failed; the figures are then the previous ones.
	Error *string `json:"error"`
}

// entry is a Repo as stored, with what tells a repository from a later one of the same name.
type entry struct {
	Repo
	Namespace string    `json:"namespace"`
	Created   time.Time `json:"created"`
}

// claim says which replica measures, and until when the others leave it to it.
type claim struct {
	Holder string    `json:"holder"`
	Until  time.Time `json:"until"`
}

// Catalog lists the repositories.
type Catalog interface {
	ListRepositories(ctx context.Context, limit int, prefix, searchString, after string, opts ...catalog.ListRepositoriesOptionsFunc) ([]*catalog.Repository, bool, error)
}

// Walkers lists a block store (block.Adapter).
type Walkers interface {
	GetWalker(storageID string, opts block.WalkerOptions) (block.Walker, error)
}

// Options bound the measurement.
type Options struct {
	Interval   time.Duration
	MaxObjects int64
}

// Service measures and keeps the sizes, in lakeFS's own key-value database.
type Service struct {
	// Now is the clock; nil: time.Now.
	Now func() time.Time

	kv      kv.Store
	catalog Catalog
	blocks  Walkers
	opts    Options
	log     logging.Logger
	id      string
}

// New returns a Service.
func New(store kv.Store, c Catalog, blocks Walkers, opts Options, log logging.Logger) *Service {
	return &Service{kv: store, catalog: c, blocks: blocks, opts: opts,
		log: log.WithField("service", "kaos_storage_size"), id: uuid.NewString()}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Run measures shortly after start and then every interval, until ctx ends.
func (s *Service) Run(ctx context.Context) {
	timer := time.NewTimer(startDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		wait, err := s.Pass(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.WithError(err).Error("Stored sizes not measured")
		}
		timer.Reset(wait)
	}
}

// Pass measures every repository, unless another replica holds the claim. It returns how long to
// wait before the next one.
func (s *Service) Pass(ctx context.Context) (time.Duration, error) {
	start := s.now()
	until, err := s.claim(ctx, start)
	if err != nil {
		return s.opts.Interval, fmt.Errorf("claim: %w", err)
	}
	if !until.IsZero() {
		return max(min(until.Sub(start), s.opts.Interval), time.Second), nil
	}
	err = s.measureAll(ctx, start)
	if err == nil {
		// Held for the rest of the interval: the others have nothing to do before.
		err = s.hold(ctx, start.Add(s.opts.Interval))
	}
	return max(s.opts.Interval-s.now().Sub(start), time.Second), err
}

// claim takes the measurement for this replica. A non-zero time: another one has it until then.
func (s *Service) claim(ctx context.Context, now time.Time) (time.Time, error) {
	var predicate kv.Predicate
	res, err := s.kv.Get(ctx, []byte(partition), []byte(claimKey))
	switch {
	case errors.Is(err, kv.ErrNotFound):
	case err != nil:
		return time.Time{}, err
	default:
		predicate = res.Predicate
		var cur claim
		// An unreadable claim is taken over.
		if json.Unmarshal(res.Value, &cur) == nil && cur.Holder != s.id && now.Before(cur.Until) {
			return cur.Until, nil
		}
	}
	data, err := json.Marshal(claim{Holder: s.id, Until: now.Add(min(lease, s.opts.Interval))})
	if err != nil {
		return time.Time{}, err
	}
	err = s.kv.SetIf(ctx, []byte(partition), []byte(claimKey), data, predicate)
	if errors.Is(err, kv.ErrPredicateFailed) { // another replica was faster
		return now.Add(min(lease, s.opts.Interval)), nil
	}
	return time.Time{}, err
}

func (s *Service) hold(ctx context.Context, until time.Time) error {
	data, err := json.Marshal(claim{Holder: s.id, Until: until})
	if err != nil {
		return err
	}
	return s.kv.Set(ctx, []byte(partition), []byte(claimKey), data)
}

func (s *Service) repositories(ctx context.Context) ([]*catalog.Repository, error) {
	var all []*catalog.Repository
	after := ""
	for {
		page, more, err := s.catalog.ListRepositories(ctx, 100, "", "", after)
		if err != nil {
			return nil, fmt.Errorf("list repositories: %w", err)
		}
		all = append(all, page...)
		if !more || len(page) == 0 {
			return all, nil
		}
		after = page[len(page)-1].Name
	}
}

func (s *Service) load(ctx context.Context) ([]entry, error) {
	res, err := s.kv.Get(ctx, []byte(partition), []byte(sizesKey))
	if errors.Is(err, kv.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read stored sizes: %w", err)
	}
	var entries []entry
	if err := json.Unmarshal(res.Value, &entries); err != nil {
		return nil, fmt.Errorf("stored sizes: %w", err)
	}
	return entries, nil
}

// measureAll measures each repository and stores the result as it goes. A repository that fails
// keeps its previous figure; one that is gone leaves.
func (s *Service) measureAll(ctx context.Context, start time.Time) error {
	repos, err := s.repositories(ctx)
	if err != nil {
		return err
	}
	stored, err := s.load(ctx)
	if err != nil {
		return err
	}
	previous := map[string]entry{}
	for _, e := range stored {
		previous[e.Repo.Repo] = e
	}
	known := map[string]entry{}
	for _, r := range repos {
		if e, ok := previous[r.Name]; ok && e.Namespace == r.StorageNamespace && e.Created.Equal(r.CreationDate) {
			known[r.Name] = e
		}
	}
	save := func() error {
		entries := []entry{}
		for _, r := range repos { // sorted by name, as listed
			if e, ok := known[r.Name]; ok {
				entries = append(entries, e)
			}
		}
		data, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		if err := s.kv.Set(ctx, []byte(partition), []byte(sizesKey), data); err != nil {
			return fmt.Errorf("store sizes: %w", err)
		}
		return nil
	}

	renewed := start
	renew := func() {
		if now := s.now(); now.Sub(renewed) >= lease/5 {
			renewed = now
			if err := s.hold(ctx, now.Add(min(lease, s.opts.Interval))); err != nil {
				s.log.WithError(err).Warn("Claim not renewed")
			}
		}
	}

	for _, r := range repos {
		measured, err := s.measure(ctx, r, renew)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			s.log.WithError(err).WithField("repository", r.Name).Error("Stored size not measured")
			if e, ok := known[r.Name]; ok {
				msg := truncate(err.Error(), maxErrorBytes)
				e.Error = &msg
				known[r.Name] = e
			}
		} else {
			known[r.Name] = entry{Repo: measured, Namespace: r.StorageNamespace, Created: r.CreationDate}
		}
		if err := save(); err != nil {
			return err
		}
		renew()
	}
	return save() // also when there is no repository left
}

// measure lists r's storage namespace.
func (s *Service) measure(ctx context.Context, r *catalog.Repository, renew func()) (Repo, error) {
	out := Repo{Repo: r.Name, Complete: true}
	// The trailing slash keeps "…/dataset-a" from listing "…/dataset-a-2" as well.
	uri, err := url.Parse(strings.TrimSuffix(r.StorageNamespace, "/") + "/")
	if err != nil {
		return out, fmt.Errorf("storage namespace: %w", err)
	}
	walker, err := s.blocks.GetWalker(r.StorageID, block.WalkerOptions{StorageURI: uri})
	if err != nil {
		return out, fmt.Errorf("list %s: %w", r.StorageNamespace, err)
	}
	ctx, cancel := context.WithTimeout(ctx, max(s.opts.Interval, minListTimeout))
	defer cancel()
	var listed int64
	err = walker.Walk(ctx, uri, block.WalkOptions{}, func(e block.ObjectStoreEntry) error {
		if listed >= s.opts.MaxObjects {
			out.Complete = false
			return errCap
		}
		listed++
		if strings.HasPrefix(e.RelativeKey, metaPrefix) {
			out.MetaBytes += e.Size
		} else {
			out.Bytes += e.Size
			out.Objects++
		}
		renew()
		return ctx.Err()
	})
	if err != nil && out.Complete {
		return out, fmt.Errorf("list %s: %w", r.StorageNamespace, err)
	}
	out.MeasuredAt = s.now()
	return out, nil
}

// Sizes returns what was last measured, sorted by repository. A repository never measured is not
// in it.
func (s *Service) Sizes(ctx context.Context) ([]Repo, error) {
	entries, err := s.load(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Repo, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Repo)
	}
	return out, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Authorizer says what a user may do (auth.Service).
type Authorizer interface {
	Authorize(ctx context.Context, req *auth.AuthorizationRequest) (*auth.AuthorizationResponse, error)
}

// Handler serves GET /kaos/v1/storage to signed-in callers: the repositories they may read.
type Handler struct {
	Service *Service
	Auth    Authorizer
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user, err := auth.GetUser(ctx)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "sign in to see what is stored"})
		return
	}
	all, err := h.Service.Sizes(ctx)
	if err != nil {
		h.Service.log.WithError(err).Error("Stored sizes not read")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "the stored sizes cannot be read"})
		return
	}
	repos := []Repo{}
	for _, repo := range all {
		resp, err := h.Auth.Authorize(ctx, &auth.AuthorizationRequest{Username: user.Username, RequiredPermissions: permissions.Node{
			Permission: permissions.Permission{Action: permissions.ReadRepositoryAction, Resource: permissions.RepoArn(repo.Repo)},
		}})
		if err != nil {
			h.Service.log.WithError(err).Error("Stored sizes: authorization")
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "authorization failed"})
			return
		}
		if resp.Error == nil && resp.Allowed {
			repos = append(repos, repo)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"server_time":      h.Service.now().Truncate(time.Second),
		"interval_seconds": int64(h.Service.opts.Interval / time.Second),
		"repos":            repos,
	})
}

var (
	activeMu sync.RWMutex
	active   *Service
)

// SetActive makes s the Service the API serves (called once, by lakefs run); nil: none.
func SetActive(s *Service) {
	activeMu.Lock()
	defer activeMu.Unlock()
	active = s
}

// Active returns the Service the API serves, or nil.
func Active() *Service {
	activeMu.RLock()
	defer activeMu.RUnlock()
	return active
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
