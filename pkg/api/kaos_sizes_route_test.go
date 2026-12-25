// KAOS (kaos-lake, PRD novelcore/kaos#3183 F-16): new file, Apache-2.0.

package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/pkg/auth/tokenid"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/config"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/kaos/datacatalog"
	"github.com/treeverse/lakefs/pkg/kaos/repos"
	"github.com/treeverse/lakefs/pkg/kv/kvtest"
)

// laterEntries lists with a catalog that exists only once the server is set up, as lakefs run
// configures the sizes before it serves.
type laterEntries struct {
	c atomic.Pointer[catalog.Catalog]
}

func (l *laterEntries) ListEntries(ctx context.Context, repo, ref, prefix, after, delimiter string, limit int) ([]*catalog.DBEntry, bool, error) {
	return l.c.Load().ListEntries(ctx, repo, ref, prefix, after, delimiter, limit)
}

// PRD novelcore/kaos#3183 AC-39, through the server's own wiring: GET /kaos/v1/catalog, as a pod of
// the project calls it, states each size's state and computes the one no commit records. Without
// the catalog wrapped in pkg/api/serve.go the answer has no sizeState and this fails.
func TestKaosCatalogRoute_SizeState(t *testing.T) {
	const audience, namespace = "kaos-lake-test", "vision-ml"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	var issuer *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer.URL, "jwks_uri": issuer.URL + "/keys"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "use": "sig", "kid": "k1", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	issuer = httptest.NewServer(mux)
	t.Cleanup(issuer.Close)
	signed := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": issuer.URL, "aud": []string{audience}, "sub": "system:serviceaccount:" + namespace + ":yolo-workflow",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
	})
	signed.Header["kid"] = "k1"
	token, err := signed.SignedString(key)
	require.NoError(t, err)

	// What lakefs run does before it serves; all of it is undone after the test.
	require.NoError(t, tokenid.ConfigureWorkload(config.KAOSWorkloadIdentity{Audience: audience, Issuer: issuer.URL, KeyTTL: time.Hour}, nil, nil))
	viper.Set("kaos.catalog.namespaces", []string{namespace})
	entries := &laterEntries{}
	datacatalog.ConfigureSizes(kvtest.GetStore(t.Context(), t), entries)
	t.Cleanup(func() {
		_ = tokenid.ConfigureWorkload(config.KAOSWorkloadIdentity{}, nil, nil)
		viper.Set("kaos.catalog.namespaces", nil)
		datacatalog.ConfigureSizes(nil, nil)
	})

	handler, deps := setupHandler(t)
	entries.c.Store(deps.catalog)
	ctx := t.Context()
	const repo = "dataset-sized"
	_, err = deps.catalog.CreateRepository(ctx, repo, config.SingleBlockstoreID, onBlock(deps, repo), "main", false)
	require.NoError(t, err)
	require.NoError(t, deps.catalog.UpdateRepositoryMetadata(ctx, repo, graveler.RepositoryMetadata{repos.KeyKind: repos.KindDataset}))
	for path, size := range map[string]int64{"images/a.jpg": 1000, "labels/a.txt": 24} {
		require.NoError(t, deps.catalog.CreateEntry(ctx, repo, "main", catalog.DBEntry{
			Path: path, PhysicalAddress: path + "-addr", CreationDate: time.Now(), Size: size, Checksum: path,
		}))
	}
	// A commit as the lake's own screen makes it: no kaos.bytes, no kaos.files.
	commit, err := deps.catalog.Commit(ctx, repo, "main", "upload", DefaultUserID, nil, nil, nil, false)
	require.NoError(t, err)
	_, err = deps.catalog.CreateTag(ctx, repo, "v1", commit.Reference)
	require.NoError(t, err)

	type answer struct {
		Datasets []datacatalog.Dataset `json:"datasets"`
	}
	get := func() datacatalog.Dataset {
		r := httptest.NewRequest(http.MethodGet, "/kaos/v1/catalog", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var a answer
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &a))
		require.Len(t, a.Datasets, 1)
		require.Equal(t, repo, a.Datasets[0].Name)
		require.Len(t, a.Datasets[0].Versions, 1)
		return a.Datasets[0]
	}
	d := get()
	require.Equal(t, datacatalog.SizeCalculating, d.Versions[0].SizeState)
	require.Nil(t, d.Versions[0].Bytes)
	// Main's head is the same commit, asked for after the version: by then it may be computed.
	require.Contains(t, []string{datacatalog.SizeCalculating, datacatalog.SizeKnown}, d.LatestSizeState)

	// The catalog's answer is reused for datacatalog.CacheTTL, so the size shows on a later pass.
	require.Eventually(t, func() bool {
		d = get()
		return d.Versions[0].SizeState == datacatalog.SizeKnown
	}, 4*datacatalog.CacheTTL, 250*time.Millisecond)
	require.Equal(t, []int64{1024, 2}, []int64{*d.Versions[0].Bytes, *d.Versions[0].Files})
	require.Equal(t, datacatalog.SizeKnown, d.LatestSizeState)
	require.Equal(t, []int64{1024, 2}, []int64{*d.LatestBytes, *d.LatestFiles})

	// PRD novelcore/kaos#3183 AC-49, through the same wiring: the size of a commit, asked by its id.
	post := func(auth string) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]any{"commits": []datacatalog.CommitRef{{Repository: repo, Commit: commit.Reference}}})
		require.NoError(t, err)
		r := httptest.NewRequest(http.MethodPost, "/kaos/v1/catalog/sizes", bytes.NewReader(body))
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}
	require.Equal(t, http.StatusUnauthorized, post("").Code)
	rec := post("Bearer " + token)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"sizes":[{"repository":"dataset-sized","commit":"`+commit.Reference+`","state":"known","bytes":1024,"files":2}]}`, rec.Body.String())
}
