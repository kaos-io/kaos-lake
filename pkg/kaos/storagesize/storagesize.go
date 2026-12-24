// KAOS (kaos-lake, PRD novelcore/kaos#2777 F-26, D-14): new file, Apache-2.0.

// Package storagesize keeps what the bucket holds for each repository: on a timer it lists the
// repository's own storage namespace and sums the objects there, so every version's data once,
// data not yet committed and files no version uses any more that the bucket still keeps. lakeFS's
// metadata objects (_lakefs/) are summed apart. Data imported from outside the namespace is not
// there and is not counted, nor are what the bucket keeps of deleted or overwritten objects
// (object versioning, soft delete), which a listing does not show. An object under the namespaces of
// several repositories is counted once, for the deepest one.
package storagesize

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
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
	// that dies in the middle does not block the others for a whole interval. Never longer than the
	// interval, and renewed renewals times within it.
	lease    = 5 * time.Minute
	renewals = 5
	// retryAfter is the wait after a measurement in which every repository failed.
	retryAfter = 5 * time.Minute
	// minListTimeout bounds the listing of one repository when the interval is shorter.
	minListTimeout = 10 * time.Minute
	maxErrorBytes  = 512
)

var (
	errCap = errors.New("object cap reached")
	// errNamespace: a storage namespace that cannot be listed.
	errNamespace = errors.New("storage namespace")
	// errLost: another replica took the claim; what this one measured is not stored.
	errLost = errors.New("another replica took over the measurement")
)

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

// claim says which replica measures, and until when the others leave it to it. A replica set to a
// shorter interval than the holder's does not wait.
type claim struct {
	Holder   string        `json:"holder"`
	Until    time.Time     `json:"until"`
	Interval time.Duration `json:"interval"`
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
	// claimMu keeps this replica's own claim writes apart.
	claimMu sync.Mutex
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

	passCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.heartbeat(passCtx, cancel)
	}()
	allFailed, err := s.measureAll(passCtx)
	lost := passCtx.Err() != nil && ctx.Err() == nil
	cancel()
	<-done

	next := s.opts.Interval
	if allFailed {
		next = min(next, retryAfter)
	}
	if err == nil && !lost {
		// Held until the next measurement is due: the others have nothing to do before.
		err = s.hold(ctx, start.Add(next))
	}
	if lost || errors.Is(err, errLost) {
		s.log.Warn(errLost.Error())
		return s.leaseTime(), nil // then as the claim says
	}
	return max(next-s.now().Sub(start), time.Second), err
}

func (s *Service) leaseTime() time.Duration {
	return min(lease, s.opts.Interval)
}

// heartbeat renews the claim while a measurement runs, however slow a listing is, and ends the
// measurement when another replica has taken it.
func (s *Service) heartbeat(ctx context.Context, lost context.CancelFunc) {
	ticker := time.NewTicker(s.leaseTime() / renewals)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		err := s.renew(ctx)
		if errors.Is(err, errLost) {
			lost()
			return
		}
		if err != nil && ctx.Err() == nil {
			s.log.WithError(err).Warn("Claim not renewed")
		}
	}
}

func (s *Service) readClaim(ctx context.Context) (claim, kv.Predicate, error) {
	var cur claim
	res, err := s.kv.Get(ctx, []byte(partition), []byte(claimKey))
	if errors.Is(err, kv.ErrNotFound) {
		return cur, nil, nil
	}
	if err != nil {
		return cur, nil, err
	}
	if json.Unmarshal(res.Value, &cur) != nil { // an unreadable claim is taken over
		cur = claim{}
	}
	return cur, res.Predicate, nil
}

// writeClaim sets this replica's claim if the stored one is still the one predicate was read with.
func (s *Service) writeClaim(ctx context.Context, until time.Time, predicate kv.Predicate) error {
	data, err := json.Marshal(claim{Holder: s.id, Until: until, Interval: s.opts.Interval})
	if err != nil {
		return err
	}
	return s.kv.SetIf(ctx, []byte(partition), []byte(claimKey), data, predicate)
}

// claim takes the measurement for this replica. A non-zero time: another one has it until then.
func (s *Service) claim(ctx context.Context, now time.Time) (time.Time, error) {
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	cur, predicate, err := s.readClaim(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if cur.Holder != s.id && now.Before(cur.Until) && s.opts.Interval >= cur.Interval {
		return cur.Until, nil
	}
	err = s.writeClaim(ctx, now.Add(s.leaseTime()), predicate)
	if errors.Is(err, kv.ErrPredicateFailed) { // another replica was faster
		return now.Add(s.leaseTime()), nil
	}
	return time.Time{}, err
}

// hold moves the end of this replica's claim. errLost: the claim is no longer this replica's.
func (s *Service) hold(ctx context.Context, until time.Time) error {
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	cur, predicate, err := s.readClaim(ctx)
	if err != nil {
		return err
	}
	if cur.Holder != s.id {
		return errLost
	}
	err = s.writeClaim(ctx, until, predicate)
	if errors.Is(err, kv.ErrPredicateFailed) {
		return errLost
	}
	return err
}

func (s *Service) renew(ctx context.Context) error {
	return s.hold(ctx, s.now().Add(s.leaseTime()))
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

func (s *Service) load(ctx context.Context) ([]entry, kv.Predicate, error) {
	res, err := s.kv.Get(ctx, []byte(partition), []byte(sizesKey))
	if errors.Is(err, kv.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read stored sizes: %w", err)
	}
	var entries []entry
	if err := json.Unmarshal(res.Value, &entries); err != nil {
		return nil, res.Predicate, fmt.Errorf("stored sizes: %w", err)
	}
	return entries, res.Predicate, nil
}

// current returns, by name, the stored entries that are of a repository in repos: one deleted, or
// deleted and created again, has none.
func current(stored []entry, repos []*catalog.Repository) map[string]entry {
	byName := map[string]entry{}
	for _, e := range stored {
		byName[e.Repo.Repo] = e
	}
	out := map[string]entry{}
	for _, r := range repos {
		if e, ok := byName[r.Name]; ok && e.Namespace == r.StorageNamespace && e.Created.Equal(r.CreationDate) {
			out[r.Name] = e
		}
	}
	return out
}

// save stores entries while this replica holds the claim. The stored value is read before the claim
// is checked and written only if unchanged since, so a replica that stalled past its lease cannot
// replace what the next holder stored.
func (s *Service) save(ctx context.Context, entries []entry) error {
	_, predicate, err := s.load(ctx)
	if err != nil && predicate == nil { // an unreadable value is replaced
		return err
	}
	if err := s.renew(ctx); err != nil {
		return err
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	err = s.kv.SetIf(ctx, []byte(partition), []byte(sizesKey), data, predicate)
	if errors.Is(err, kv.ErrPredicateFailed) {
		return errLost
	}
	if err != nil {
		return fmt.Errorf("store sizes: %w", err)
	}
	return nil
}

// measureAll measures each repository and stores the result as it goes. A repository that fails
// keeps its previous figure; one that is gone leaves. It reports whether every one failed.
func (s *Service) measureAll(ctx context.Context) (bool, error) {
	repos, err := s.repositories(ctx)
	if err != nil {
		return false, err
	}
	stored, predicate, err := s.load(ctx)
	if err != nil && predicate == nil {
		return false, err
	}
	known := current(stored, repos)
	save := func() error {
		entries := []entry{}
		for _, r := range repos { // sorted by name, as listed
			if e, ok := known[r.Name]; ok {
				entries = append(entries, e)
			}
		}
		return s.save(ctx, entries)
	}

	failed := 0
	for _, r := range repos {
		measured, err := s.measure(ctx, r, nestedIn(r, repos))
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			failed++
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
			return false, err
		}
	}
	// also when there is no repository left
	return len(repos) > 0 && failed == len(repos), save()
}

func directory(namespace string) string {
	return strings.TrimSuffix(namespace, "/") + "/"
}

// nestedIn returns the paths, relative to r's namespace, whose objects belong to another repository:
// one whose namespace lies inside r's. Of repositories sharing one namespace the first by name
// counts it ("" leaves r nothing).
func nestedIn(r *catalog.Repository, repos []*catalog.Repository) []string {
	mine := directory(r.StorageNamespace)
	var out []string
	for _, o := range repos {
		theirs := directory(o.StorageNamespace)
		if o.Name == r.Name || o.StorageID != r.StorageID || !strings.HasPrefix(theirs, mine) ||
			(theirs == mine && o.Name > r.Name) {
			continue
		}
		rel := strings.TrimPrefix(theirs, mine)
		if decoded, err := url.PathUnescape(rel); err == nil { // as the walker's URI is read
			rel = decoded
		}
		out = append(out, rel)
	}
	return out
}

// measure lists r's storage namespace, leaving out what lies under the paths in others.
func (s *Service) measure(ctx context.Context, r *catalog.Repository, others []string) (Repo, error) {
	out := Repo{Repo: r.Name, Complete: true}
	// In a URI these end the path: the listing would cover more than the namespace.
	if strings.ContainsAny(r.StorageNamespace, "?#") {
		return out, fmt.Errorf("%w: %s has a '?' or '#' and cannot be listed", errNamespace, r.StorageNamespace)
	}
	// The trailing slash keeps "…/dataset-a" from listing "…/dataset-a-2" as well.
	uri, err := url.Parse(directory(r.StorageNamespace))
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
		if slices.ContainsFunc(others, func(p string) bool { return strings.HasPrefix(e.RelativeKey, p) }) {
			return ctx.Err()
		}
		if strings.HasPrefix(e.RelativeKey, metaPrefix) {
			out.MetaBytes += e.Size
		} else {
			out.Bytes += e.Size
			out.Objects++
		}
		return ctx.Err()
	})
	if err != nil && out.Complete {
		return out, fmt.Errorf("list %s: %w", r.StorageNamespace, err)
	}
	out.MeasuredAt = s.now()
	return out, nil
}

// Sizes returns what was last measured of the repositories there are now, sorted by name. A
// repository never measured is not in it.
func (s *Service) Sizes(ctx context.Context) ([]Repo, error) {
	entries, _, err := s.load(ctx)
	if err != nil {
		return nil, err
	}
	repos, err := s.repositories(ctx)
	if err != nil {
		return nil, err
	}
	known := current(entries, repos)
	out := make([]Repo, 0, len(known))
	for _, r := range repos {
		if e, ok := known[r.Name]; ok {
			out = append(out, e.Repo)
		}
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
