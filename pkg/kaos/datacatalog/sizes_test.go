// KAOS (kaos-lake, PRD novelcore/kaos#3183 F-16): new file, Apache-2.0.

package datacatalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/kaos/datacatalog"
	"github.com/treeverse/lakefs/pkg/kv"
	"github.com/treeverse/lakefs/pkg/kv/kvtest"
)

// walked is a dataset (see sized) whose commits also hold objects, listed two per page whatever
// limit is asked, so every computation pages.
type walked struct {
	*sized
	objects map[string][]int64 // commit: its objects' sizes

	walks    atomic.Int32 // listings begun: first pages
	pages    atomic.Int32
	inflight atomic.Int32
	maxIn    atomic.Int32
	fail     atomic.Bool
	hang     atomic.Bool   // a page waits for its context to end
	gate     chan struct{} // when set, a first page waits for it
	delay    time.Duration // every page takes this long, whatever its context
}

func (w *walked) ListEntries(ctx context.Context, _, ref, prefix, after, delimiter string, _ int) ([]*catalog.DBEntry, bool, error) {
	if prefix != "" || delimiter != "" {
		return nil, false, fmt.Errorf("listing with prefix %q and delimiter %q: the whole version is wanted, flat", prefix, delimiter)
	}
	w.pages.Add(1)
	if after == "" {
		w.walks.Add(1)
		n := w.inflight.Add(1)
		for {
			m := w.maxIn.Load()
			if n <= m || w.maxIn.CompareAndSwap(m, n) {
				break
			}
		}
		if w.gate != nil {
			select {
			case <-w.gate:
			case <-ctx.Done():
				w.inflight.Add(-1)
				return nil, false, ctx.Err()
			}
		}
	}
	if w.delay > 0 {
		time.Sleep(w.delay)
	}
	if w.hang.Load() {
		<-ctx.Done()
		w.inflight.Add(-1)
		return nil, false, ctx.Err()
	}
	if w.fail.Load() {
		w.inflight.Add(-1)
		return nil, false, errors.New("range not read")
	}
	all := w.objects[ref]
	start := 0
	if after != "" {
		if _, err := fmt.Sscanf(after, "f%04d", &start); err != nil {
			return nil, false, err
		}
		start++
	}
	end := min(start+2, len(all))
	var page []*catalog.DBEntry
	for i := start; i < end; i++ {
		page = append(page, &catalog.DBEntry{Path: fmt.Sprintf("f%04d", i), Size: all[i]})
	}
	more := end < len(all)
	if !more {
		w.inflight.Add(-1)
	}
	return page, more, nil
}

// unsized is a dataset whose version v1 (commit c1) records no totals and holds five objects,
// 5 000 000 100 bytes; main's head records its own.
func unsized() *walked {
	return &walked{
		sized: &sized{tags: []*catalog.Tag{{ID: "v1", CommitID: "c1"}}, head: "h",
			commits: map[string]catalog.Metadata{"c1": {}, "h": totals("7", "2")}},
		objects: map[string][]int64{"c1": {10, 20, 30, 40, 5_000_000_000}},
	}
}

// v1 returns the one version of the one dataset listed over w with s.
func v1(t *testing.T, w datacatalog.Catalog, s *datacatalog.Sizes) datacatalog.Version {
	t.Helper()
	got, err := datacatalog.List(t.Context(), datacatalog.WithSizes(w, s))
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Len(t, got[0].Versions, 1)
	return got[0].Versions[0]
}

func requireKnown(t *testing.T, v datacatalog.Version, bytes, files int64) {
	t.Helper()
	require.Equal(t, datacatalog.SizeKnown, v.SizeState)
	require.NotNil(t, v.Bytes)
	require.NotNil(t, v.Files)
	require.Equal(t, []int64{bytes, files}, []int64{*v.Bytes, *v.Files})
}

func requireNoSize(t *testing.T, v datacatalog.Version, state string) {
	t.Helper()
	require.Equal(t, state, v.SizeState)
	require.Nil(t, v.Bytes)
	require.Nil(t, v.Files)
}

// PRD novelcore/kaos#3183 AC-39: a version with no recorded size answers "calculating" at once,
// is computed once from the listing, and every later answer is the kept size with no listing.
func TestSizes_ComputedOnceAndKept(t *testing.T) {
	w := unsized()
	s := datacatalog.NewSizes(kvtest.GetStore(t.Context(), t), w)

	requireNoSize(t, v1(t, w, s), datacatalog.SizeCalculating)
	s.Wait()
	requireKnown(t, v1(t, w, s), 5_000_000_100, 5)
	requireKnown(t, v1(t, w, s), 5_000_000_100, 5)
	require.EqualValues(t, 1, w.walks.Load(), "one computation, whatever the number of requests")
	require.EqualValues(t, 3, w.pages.Load(), "five objects, two per page")
}

// The answer names the state next to the size, for the version and for main's head.
func TestSizes_AnswerContract(t *testing.T) {
	w := unsized()
	s := datacatalog.NewSizes(kvtest.GetStore(t.Context(), t), w)
	answer := func() string {
		got, err := datacatalog.List(t.Context(), datacatalog.WithSizes(w, s))
		require.NoError(t, err)
		raw, err := json.Marshal(got)
		require.NoError(t, err)
		return string(raw)
	}
	require.JSONEq(t, `[{"name":"dataset-cars","latest":"h","latestBytes":7,"latestFiles":2,"latestSizeState":"known",
		"versions":[{"tag":"v1","commit":"c1","sizeState":"calculating"}]}]`, answer())
	s.Wait()
	require.JSONEq(t, `[{"name":"dataset-cars","latest":"h","latestBytes":7,"latestFiles":2,"latestSizeState":"known",
		"versions":[{"tag":"v1","commit":"c1","bytes":5000000100,"files":5,"sizeState":"known"}]}]`, answer())
}

// Main's head without recorded totals is computed like a version.
func TestSizes_LatestIsComputedToo(t *testing.T) {
	w := unsized()
	w.commits["h"] = catalog.Metadata{}
	w.objects["h"] = []int64{1, 2}
	s := datacatalog.NewSizes(kvtest.GetStore(t.Context(), t), w)
	list := func() datacatalog.Dataset {
		got, err := datacatalog.List(t.Context(), datacatalog.WithSizes(w, s))
		require.NoError(t, err)
		return got[0]
	}
	d := list()
	require.Equal(t, datacatalog.SizeCalculating, d.LatestSizeState)
	require.Nil(t, d.LatestBytes)
	s.Wait()
	d = list()
	require.Equal(t, datacatalog.SizeKnown, d.LatestSizeState)
	require.Equal(t, []int64{3, 2}, []int64{*d.LatestBytes, *d.LatestFiles})
}

// A version with a recorded size (its own, or its merge source's) is never computed nor stored.
func TestSizes_RecordedSizeIsNeverComputed(t *testing.T) {
	w := unsized()
	w.commits["c1"] = totals("1234", "5")
	store := &counted{Store: kvtest.GetStore(t.Context(), t)}
	s := datacatalog.NewSizes(store, w)
	requireKnown(t, v1(t, w, s), 1234, 5)

	w.commits["c1"], w.commits["src"] = catalog.Metadata{}, totals("99", "9")
	w.parents = map[string][]string{"c1": {"dest", "src"}}
	w.trees = map[string]string{"c1": "t", "src": "t"}
	requireKnown(t, v1(t, w, s), 99, 9)

	s.Wait()
	require.Zero(t, w.pages.Load(), "no object listing")
	require.Zero(t, store.gets.Load()+store.sets.Load(), "the side record is not touched")
}

// Without Sizes the answer is F-01's: no state, no computation.
func TestSizes_OffWithoutSizes(t *testing.T) {
	w := unsized()
	requireNoSize(t, v1(t, w, nil), "")
	require.Zero(t, w.pages.Load())
}

// A commit that cannot be read has no size to compute.
func TestSizes_UnreadableCommitIsUnknown(t *testing.T) {
	w := unsized()
	delete(w.commits, "c1")
	s := datacatalog.NewSizes(kvtest.GetStore(t.Context(), t), w)
	requireNoSize(t, v1(t, w, s), datacatalog.SizeUnknown)
	s.Wait()
	require.Zero(t, w.pages.Load())
}

// PRD novelcore/kaos#3183 AC-41: a failed computation answers "unknown" and is not started again
// until the failure is forgotten; then it runs again and can succeed.
func TestSizes_FailureIsRememberedForAWhile(t *testing.T) {
	w := unsized()
	w.fail.Store(true)
	s := datacatalog.NewSizes(kvtest.GetStore(t.Context(), t), w)
	now := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	s.SetClock(func() time.Time { mu.Lock(); defer mu.Unlock(); return now })
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	requireNoSize(t, v1(t, w, s), datacatalog.SizeCalculating)
	s.Wait()
	requireNoSize(t, v1(t, w, s), datacatalog.SizeUnknown)
	requireNoSize(t, v1(t, w, s), datacatalog.SizeUnknown)
	s.Wait()
	require.EqualValues(t, 1, w.walks.Load(), "not retried on every request")

	w.fail.Store(false)
	advance(datacatalog.SizeFailureMemory - time.Second)
	requireNoSize(t, v1(t, w, s), datacatalog.SizeUnknown)
	s.Wait()
	require.EqualValues(t, 1, w.walks.Load(), "still remembered")

	advance(2 * time.Second)
	requireNoSize(t, v1(t, w, s), datacatalog.SizeCalculating)
	s.Wait()
	requireKnown(t, v1(t, w, s), 5_000_000_100, 5)
	require.EqualValues(t, 2, w.walks.Load())
}

// A computation that runs out of time is a failure: "unknown", nothing stored.
func TestSizes_Timeout(t *testing.T) {
	w := unsized()
	w.hang.Store(true)
	store := &counted{Store: kvtest.GetStore(t.Context(), t)}
	s := datacatalog.NewSizes(store, w)
	s.SetTimeout(20 * time.Millisecond)

	requireNoSize(t, v1(t, w, s), datacatalog.SizeCalculating)
	s.Wait()
	requireNoSize(t, v1(t, w, s), datacatalog.SizeUnknown)
	require.EqualValues(t, 1, w.walks.Load())
	require.Zero(t, store.sets.Load(), "nothing is stored for a failure")
}

// The time limit stops a listing between two pages, also when the catalog itself does not: no
// further page is asked for and nothing is stored.
func TestSizes_TimeLimitStopsTheListing(t *testing.T) {
	w := unsized()
	w.delay = 100 * time.Millisecond
	store := &counted{Store: kvtest.GetStore(t.Context(), t)}
	s := datacatalog.NewSizes(store, w)
	s.SetTimeout(10 * time.Millisecond)

	requireNoSize(t, v1(t, w, s), datacatalog.SizeCalculating)
	s.Wait()
	requireNoSize(t, v1(t, w, s), datacatalog.SizeUnknown)
	require.EqualValues(t, 1, w.pages.Load(), "the second of three pages is not asked for")
	require.Zero(t, store.sets.Load(), "nothing is stored")
}

// A version that keeps failing waits twice as long after each failure, up to a day, so it does
// not hold a slot every half hour for ever.
func TestSizes_RepeatedFailureWaitsLonger(t *testing.T) {
	require.Equal(t, datacatalog.SizeFailureMemory, datacatalog.SizeFailureWait(1))
	require.Equal(t, 2*datacatalog.SizeFailureMemory, datacatalog.SizeFailureWait(2))
	require.Equal(t, 4*datacatalog.SizeFailureMemory, datacatalog.SizeFailureWait(3))
	require.Equal(t, 16*time.Hour, datacatalog.SizeFailureWait(6))
	require.Equal(t, datacatalog.SizeFailureMax, datacatalog.SizeFailureWait(7))
	require.Equal(t, datacatalog.SizeFailureMax, datacatalog.SizeFailureWait(500))
	require.Equal(t, 24*time.Hour, datacatalog.SizeFailureMax)

	w := unsized()
	w.fail.Store(true)
	s := datacatalog.NewSizes(kvtest.GetStore(t.Context(), t), w)
	now := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	s.SetClock(func() time.Time { mu.Lock(); defer mu.Unlock(); return now })
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	// ask answers one request and lets what it started finish.
	ask := func() string { st := v1(t, w, s).SizeState; s.Wait(); return st }

	require.Equal(t, datacatalog.SizeCalculating, ask()) // failure 1
	for n := 1; n <= 8; n++ {
		wait := datacatalog.SizeFailureWait(n)
		advance(wait - time.Second)
		require.Equal(t, datacatalog.SizeUnknown, ask(), "failure %d is remembered for %s", n, wait)
		require.EqualValues(t, n, w.walks.Load(), "no listing while failure %d is remembered", n)
		advance(2 * time.Second)
		require.Equal(t, datacatalog.SizeCalculating, ask(), "started again after failure %d", n)
		require.EqualValues(t, n+1, w.walks.Load())
	}

	// A success ends it: the size is kept and the failures are forgotten.
	w.fail.Store(false)
	advance(datacatalog.SizeFailureMax + time.Second)
	require.Equal(t, datacatalog.SizeCalculating, ask())
	requireKnown(t, v1(t, w, s), 5_000_000_100, 5)
	require.Zero(t, s.Failures("dataset-cars", "c1"))
}

// A result that cannot be stored is a failure too: it would be computed again on every request.
func TestSizes_StoreFailureIsAFailure(t *testing.T) {
	w := unsized()
	s := datacatalog.NewSizes(readOnly{kvtest.GetStore(t.Context(), t)}, w)
	requireNoSize(t, v1(t, w, s), datacatalog.SizeCalculating)
	s.Wait()
	requireNoSize(t, v1(t, w, s), datacatalog.SizeUnknown)
	s.Wait()
	require.EqualValues(t, 1, w.walks.Load())
}

// counted counts the reads and writes of a store.
type counted struct {
	kv.Store
	gets, sets atomic.Int32
}

func (c *counted) Get(ctx context.Context, partition, key []byte) (*kv.ValueWithPredicate, error) {
	c.gets.Add(1)
	return c.Store.Get(ctx, partition, key)
}

func (c *counted) Set(ctx context.Context, partition, key, value []byte) error {
	c.sets.Add(1)
	return c.Store.Set(ctx, partition, key, value)
}

func (c *counted) SetIf(ctx context.Context, partition, key, value []byte, p kv.Predicate) error {
	c.sets.Add(1)
	return c.Store.SetIf(ctx, partition, key, value, p)
}

type readOnly struct{ kv.Store }

func (readOnly) Set(context.Context, []byte, []byte, []byte) error { return errors.New("store down") }

// A side record that cannot be read answers "unknown" and starts nothing.
func TestSizes_UnreadableStoreStartsNothing(t *testing.T) {
	w := unsized()
	s := datacatalog.NewSizes(noReads{kvtest.GetStore(t.Context(), t)}, w)
	requireNoSize(t, v1(t, w, s), datacatalog.SizeUnknown)
	s.Wait()
	require.Zero(t, w.pages.Load())
}

type noReads struct{ kv.Store }

func (noReads) Get(context.Context, []byte, []byte) (*kv.ValueWithPredicate, error) {
	return nil, errors.New("store down")
}

// Requests that arrive while a version is being computed all answer "calculating" and share the
// one computation.
func TestSizes_ConcurrentRequestsStartOneComputation(t *testing.T) {
	w := unsized()
	w.gate = make(chan struct{})
	s := datacatalog.NewSizes(kvtest.GetStore(t.Context(), t), w)

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			got, err := datacatalog.List(context.Background(), datacatalog.WithSizes(w, s))
			if err == nil && len(got) == 1 && len(got[0].Versions) == 1 && got[0].Versions[0].SizeState == datacatalog.SizeCalculating {
				return
			}
			t.Errorf("want one calculating version, got %+v, %v", got, err)
		})
	}
	wg.Wait()
	requireNoSize(t, v1(t, w, s), datacatalog.SizeCalculating)
	close(w.gate)
	s.Wait()
	requireKnown(t, v1(t, w, s), 5_000_000_100, 5)
	require.EqualValues(t, 1, w.walks.Load())
}

// No more than SizeParallel versions are listed at once; the others wait their turn and all
// finish.
func TestSizes_BoundedConcurrency(t *testing.T) {
	w := unsized()
	w.gate = make(chan struct{})
	w.tags = nil
	const versions = 3 * datacatalog.SizeParallel
	for i := range versions {
		c := fmt.Sprintf("c%d", i)
		w.tags = append(w.tags, &catalog.Tag{ID: fmt.Sprintf("v%d", i+1), CommitID: c})
		w.commits[c] = catalog.Metadata{}
		w.objects[c] = []int64{int64(i)}
	}
	s := datacatalog.NewSizes(kvtest.GetStore(t.Context(), t), w)
	list := func() []datacatalog.Version {
		got, err := datacatalog.List(t.Context(), datacatalog.WithSizes(w, s))
		require.NoError(t, err)
		return got[0].Versions
	}
	for _, v := range list() {
		require.Equal(t, datacatalog.SizeCalculating, v.SizeState, v.Tag)
	}
	require.Eventually(t, func() bool { return w.walks.Load() == datacatalog.SizeParallel }, 5*time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond) // nothing more starts while the slots are held
	require.EqualValues(t, datacatalog.SizeParallel, w.walks.Load())
	close(w.gate)
	s.Wait()
	require.LessOrEqual(t, w.maxIn.Load(), int32(datacatalog.SizeParallel))
	require.EqualValues(t, versions, w.walks.Load())
	for _, v := range list() {
		require.Equal(t, datacatalog.SizeKnown, v.SizeState, v.Tag)
	}
}

// A finished result outlives the process: another instance over the same store answers it at
// once, with no listing.
func TestSizes_ResultSurvivesRestart(t *testing.T) {
	store := kvtest.GetStore(t.Context(), t)
	w := unsized()
	s := datacatalog.NewSizes(store, w)
	requireNoSize(t, v1(t, w, s), datacatalog.SizeCalculating)
	s.Wait()

	again := unsized()
	restarted := datacatalog.NewSizes(store, again)
	requireKnown(t, v1(t, again, restarted), 5_000_000_100, 5)
	restarted.Wait()
	require.Zero(t, again.pages.Load(), "no listing after a restart")
}

// A computation the process did not finish left nothing: the next request starts it again.
func TestSizes_InterruptedComputationStartsAgain(t *testing.T) {
	store := kvtest.GetStore(t.Context(), t)
	w := unsized()
	w.gate = make(chan struct{})
	s := datacatalog.NewSizes(store, w)
	requireNoSize(t, v1(t, w, s), datacatalog.SizeCalculating) // does not finish in this "process"
	t.Cleanup(func() { close(w.gate); s.Wait() })

	again := unsized()
	restarted := datacatalog.NewSizes(store, again)
	requireNoSize(t, v1(t, again, restarted), datacatalog.SizeCalculating)
	restarted.Wait()
	requireKnown(t, v1(t, again, restarted), 5_000_000_100, 5)
}

// The record is keyed by repository and commit: the same commit id in another repository is
// another record.
func TestSizes_KeyedByRepositoryAndCommit(t *testing.T) {
	store := kvtest.GetStore(t.Context(), t)
	w := unsized()
	s := datacatalog.NewSizes(store, w)
	_, _, state := s.Get(t.Context(), "dataset-cars", "c1")
	require.Equal(t, datacatalog.SizeCalculating, state)
	s.Wait()
	b, f, state := s.Get(t.Context(), "dataset-cars", "c1")
	require.Equal(t, datacatalog.SizeKnown, state)
	require.Equal(t, []int64{5_000_000_100, 5}, []int64{*b, *f})
	_, _, state = s.Get(t.Context(), "dataset-roads", "c1")
	require.Equal(t, datacatalog.SizeCalculating, state)
	s.Wait()
}
