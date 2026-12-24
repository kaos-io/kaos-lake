// KAOS (kaos-lake, PRD novelcore/kaos#2777 F-26): new file, Apache-2.0.

package storagesize_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/pkg/auth"
	"github.com/treeverse/lakefs/pkg/auth/model"
	"github.com/treeverse/lakefs/pkg/block"
	"github.com/treeverse/lakefs/pkg/block/mem"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/kaos/storagesize"
	"github.com/treeverse/lakefs/pkg/kv/kvtest"
	"github.com/treeverse/lakefs/pkg/logging"
)

var t0 = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

type fakeCatalog struct{ repos []*catalog.Repository }

func (f *fakeCatalog) ListRepositories(_ context.Context, limit int, _, _, after string, _ ...catalog.ListRepositoriesOptionsFunc) ([]*catalog.Repository, bool, error) {
	var out []*catalog.Repository
	for _, r := range f.repos {
		if r.Name > after {
			out = append(out, r)
		}
	}
	if len(out) > 1 { // one per page: the paging is used
		return out[:1], true, nil
	}
	return out, false, nil
}

// broken fails the walk of the namespaces holding one of its names.
type broken struct {
	*mem.Adapter
	fail map[string]bool
	// onWalk runs once, when the next listing starts.
	onWalk *func()
}

func (b broken) GetWalker(id string, opts block.WalkerOptions) (block.Walker, error) {
	if hook := *b.onWalk; hook != nil {
		*b.onWalk = nil
		hook()
	}
	if b.fail[opts.StorageURI.Host+strings.TrimSuffix(opts.StorageURI.Path, "/")] {
		return nil, errors.New("listing refused")
	}
	return b.Adapter.GetWalker(id, opts)
}

func repo(name, namespace string) *catalog.Repository {
	return &catalog.Repository{Name: name, StorageNamespace: namespace, CreationDate: t0}
}

func put(t *testing.T, a *mem.Adapter, namespace, key string, size int) {
	t.Helper()
	_, err := a.Put(t.Context(), block.ObjectPointer{StorageNamespace: namespace, Identifier: key, IdentifierType: block.IdentifierTypeRelative},
		int64(size), strings.NewReader(strings.Repeat("x", size)), block.PutOpts{})
	require.NoError(t, err)
}

type fixture struct {
	cat    *fakeCatalog
	blocks broken
	svc    *storagesize.Service
	now    time.Time
	new    func() *storagesize.Service
	// interval is that of the next Service new makes.
	interval time.Duration
}

func setup(t *testing.T, maxObjects int64) *fixture {
	t.Helper()
	ctx := t.Context()
	a := mem.New(ctx)
	f := &fixture{
		cat: &fakeCatalog{repos: []*catalog.Repository{
			repo("dataset-a", "mem://bucket/lakefs/dataset-a"),
			repo("dataset-a-2", "mem://bucket/lakefs/dataset-a-2/"),
		}},
		blocks:   broken{Adapter: a, fail: map[string]bool{}, onWalk: new(func())},
		now:      t0,
		interval: time.Hour,
	}
	store := kvtest.GetStore(ctx, t)
	f.new = func() *storagesize.Service {
		s := storagesize.New(store, f.cat, f.blocks, storagesize.Options{Interval: f.interval, MaxObjects: maxObjects}, logging.ContextUnavailable())
		s.Now = func() time.Time { return f.now }
		return s
	}
	f.svc = f.new()
	put(t, a, "mem://bucket/lakefs/dataset-a", "data/one", 10)
	put(t, a, "mem://bucket/lakefs/dataset-a", "data/two", 20)
	put(t, a, "mem://bucket/lakefs/dataset-a", "_lakefs/range", 7)
	put(t, a, "mem://bucket/lakefs/dataset-a-2", "data/one", 100)
	return f
}

func (f *fixture) pass(t *testing.T, s *storagesize.Service) time.Duration {
	t.Helper()
	wait, err := s.Pass(t.Context())
	require.NoError(t, err)
	return wait
}

func (f *fixture) sizes(t *testing.T) map[string]storagesize.Repo {
	t.Helper()
	repos, err := f.svc.Sizes(t.Context())
	require.NoError(t, err)
	out := map[string]storagesize.Repo{}
	for _, r := range repos {
		out[r.Repo] = r
	}
	return out
}

func TestMeasuresEachRepositorysOwnNamespace(t *testing.T) {
	f := setup(t, 1000)
	require.Empty(t, f.sizes(t), "never measured: absent")
	require.Equal(t, time.Hour, f.pass(t, f.svc))
	got := f.sizes(t)
	require.Equal(t, storagesize.Repo{Repo: "dataset-a", Bytes: 30, Objects: 2, MetaBytes: 7, MeasuredAt: t0, Complete: true}, got["dataset-a"],
		"dataset-a-2 shares the name's prefix and is not counted")
	require.Equal(t, int64(100), got["dataset-a-2"].Bytes)
}

func TestFailureKeepsThePreviousFigure(t *testing.T) {
	f := setup(t, 1000)
	f.pass(t, f.svc)
	f.blocks.fail["bucket/lakefs/dataset-a"] = true
	f.cat.repos = append(f.cat.repos, repo("dataset-b", "mem://bucket/lakefs/dataset-b"))
	f.blocks.fail["bucket/lakefs/dataset-b"] = true
	put(t, f.blocks.Adapter, "mem://bucket/lakefs/dataset-a-2", "data/two", 1)
	f.now = t0.Add(time.Hour)
	f.pass(t, f.svc)
	got := f.sizes(t)
	a := got["dataset-a"]
	require.Equal(t, int64(30), a.Bytes)
	require.Equal(t, t0, a.MeasuredAt, "the old figure keeps its old time")
	require.NotNil(t, a.Error)
	require.Contains(t, *a.Error, "listing refused")
	require.Equal(t, int64(101), got["dataset-a-2"].Bytes, "the others are measured")
	require.Equal(t, f.now, got["dataset-a-2"].MeasuredAt)
	require.NotContains(t, got, "dataset-b", "never measured: absent")

	f.blocks.fail = map[string]bool{}
	f.svc = f.new()
	f.now = t0.Add(3 * time.Hour)
	f.pass(t, f.svc)
	require.Nil(t, f.sizes(t)["dataset-a"].Error)
}

func TestCapReportsIncomplete(t *testing.T) {
	f := setup(t, 2)
	f.pass(t, f.svc)
	got := f.sizes(t)
	require.False(t, got["dataset-a"].Complete, "3 objects, at most 2 listed")
	require.Equal(t, int64(2), got["dataset-a"].Objects+1, "_lakefs/range sorts first and takes one of the two")
	require.Nil(t, got["dataset-a"].Error)
	require.True(t, got["dataset-a-2"].Complete)
}

func TestGoneRepositoryLeaves(t *testing.T) {
	f := setup(t, 1000)
	f.pass(t, f.svc)
	f.cat.repos = f.cat.repos[1:]
	f.now = t0.Add(time.Hour)
	f.pass(t, f.svc)
	require.NotContains(t, f.sizes(t), "dataset-a")
}

func TestOneReplicaPerInterval(t *testing.T) {
	f := setup(t, 1000)
	f.pass(t, f.svc)
	other := f.new()
	put(t, f.blocks.Adapter, "mem://bucket/lakefs/dataset-a", "data/three", 5)
	f.now = t0.Add(20 * time.Minute)
	require.Equal(t, 40*time.Minute, f.pass(t, other), "it waits for the claim to end")
	require.Equal(t, int64(30), f.sizes(t)["dataset-a"].Bytes)
	f.now = t0.Add(time.Hour)
	f.pass(t, other)
	require.Equal(t, int64(35), f.sizes(t)["dataset-a"].Bytes)
}

type authorizer struct{ allowed string }

func (a authorizer) Authorize(_ context.Context, r *auth.AuthorizationRequest) (*auth.AuthorizationResponse, error) {
	ok := strings.HasSuffix(r.RequiredPermissions.Permission.Resource, ":repository/"+a.allowed)
	return &auth.AuthorizationResponse{Allowed: ok}, nil
}

func TestHandler(t *testing.T) {
	f := setup(t, 1000)
	h := storagesize.Handler{Service: f.svc, Auth: authorizer{allowed: "dataset-a"}}
	get := func(ctx context.Context) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, storagesize.Path, nil).WithContext(ctx))
		return rec
	}
	require.Equal(t, http.StatusUnauthorized, get(t.Context()).Code)
	user := auth.WithUser(t.Context(), &model.User{Username: "p"})

	var body map[string]any
	require.NoError(t, json.Unmarshal(get(user).Body.Bytes(), &body))
	require.Equal(t, []any{}, body["repos"], "an empty list, not null")

	f.pass(t, f.svc)
	rec := get(user)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "2026-12-24T10:00:00Z", body["server_time"])
	require.InDelta(t, 3600, body["interval_seconds"], 0)
	require.Equal(t, []any{map[string]any{
		"repo": "dataset-a", "bytes": 30.0, "objects": 2.0, "meta_bytes": 7.0,
		"measured_at": "2026-12-24T10:00:00Z", "complete": true, "error": nil,
	}}, body["repos"], "only what the caller may read")
}

func TestNestedNamespacesAreCountedOnce(t *testing.T) {
	f := setup(t, 1000)
	f.cat.repos = []*catalog.Repository{
		f.cat.repos[0], f.cat.repos[1], // dataset-a and its sibling dataset-a-2
		repo("root", "mem://bucket/lakefs/"),
		repo("root-twin", "mem://bucket/lakefs"),
	}
	put(t, f.blocks.Adapter, "mem://bucket/lakefs", "data/own", 1000)
	put(t, f.blocks.Adapter, "mem://bucket/lakefs", "_lakefs/own", 3)
	f.pass(t, f.svc)
	got := f.sizes(t)
	require.Equal(t, int64(30), got["dataset-a"].Bytes)
	require.Equal(t, int64(100), got["dataset-a-2"].Bytes)
	require.Equal(t, int64(1000), got["root"].Bytes, "what no nested repository holds")
	require.Equal(t, int64(3), got["root"].MetaBytes)
	require.Zero(t, got["root-twin"].Bytes, "the same namespace is counted for one of the two")
}

func TestNamespaceThatCannotBeListed(t *testing.T) {
	f := setup(t, 1000)
	for _, ns := range []string{"mem://bucket/lakefs#x", "mem://bucket/lakefs?x"} {
		f.cat.repos = []*catalog.Repository{repo("odd", "mem://bucket/lakefs/dataset-a")}
		f.pass(t, f.svc)
		f.now = f.now.Add(time.Hour)
		f.cat.repos = []*catalog.Repository{repo("odd", ns)}
		require.Equal(t, 5*time.Minute, f.pass(t, f.svc), ns)
		require.Empty(t, f.sizes(t), "%s: the figure of another namespace is not shown", ns)
		f.now = f.now.Add(time.Hour)
	}
}

func TestShorterIntervalDoesNotWait(t *testing.T) {
	f := setup(t, 1000)
	f.pass(t, f.svc)
	put(t, f.blocks.Adapter, "mem://bucket/lakefs/dataset-a", "data/three", 5)
	f.now = t0.Add(time.Minute)
	f.interval = 2 * time.Hour
	f.pass(t, f.new())
	require.Equal(t, int64(30), f.sizes(t)["dataset-a"].Bytes, "a longer one waits")
	f.interval = 10 * time.Minute
	f.pass(t, f.new())
	require.Equal(t, int64(35), f.sizes(t)["dataset-a"].Bytes)
}

func TestEveryRepositoryFailingIsRetriedSoon(t *testing.T) {
	f := setup(t, 1000)
	f.blocks.fail["bucket/lakefs/dataset-a"] = true
	f.blocks.fail["bucket/lakefs/dataset-a-2"] = true
	require.Equal(t, 5*time.Minute, f.pass(t, f.svc))
	f.now = t0.Add(time.Minute)
	require.Equal(t, 4*time.Minute, f.pass(t, f.new()), "another replica waits no longer")
	delete(f.blocks.fail, "bucket/lakefs/dataset-a")
	f.now = t0.Add(5 * time.Minute)
	require.Equal(t, time.Hour, f.pass(t, f.svc), "one measured: the normal interval")
}

func TestStalledReplicaDoesNotOverwrite(t *testing.T) {
	f := setup(t, 1000)
	other := f.new()
	*f.blocks.onWalk = func() {
		// The first replica stalls past its lease; the second measures, then more is written.
		f.now = t0.Add(6 * time.Minute)
		f.pass(t, other)
		put(t, f.blocks.Adapter, "mem://bucket/lakefs/dataset-a", "data/late", 5)
	}
	require.Equal(t, 5*time.Minute, f.pass(t, f.svc))
	got := f.sizes(t)["dataset-a"]
	require.Equal(t, int64(30), got.Bytes)
	require.Equal(t, t0.Add(6*time.Minute), got.MeasuredAt, "the new holder's figure stays")
	f.now = t0.Add(10 * time.Minute)
	require.Equal(t, 56*time.Minute, f.pass(t, f.svc), "and so does its claim")
}

func TestRecreatedRepositoryShowsNoOldFigure(t *testing.T) {
	f := setup(t, 1000)
	f.pass(t, f.svc)
	again := *f.cat.repos[0]
	again.CreationDate = t0.Add(time.Minute)
	f.cat.repos[0] = &again
	require.NotContains(t, f.sizes(t), "dataset-a", "before the next measurement too")
	f.cat.repos = f.cat.repos[:1]
	require.Empty(t, f.sizes(t), "nor a deleted one")
}
