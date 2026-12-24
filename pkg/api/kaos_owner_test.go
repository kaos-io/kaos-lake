// KAOS (kaos-lake, PRD novelcore/kaos#2777 F-23): new file, Apache-2.0.

package api_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/pkg/api/apigen"
	"github.com/treeverse/lakefs/pkg/api/apiutil"
	"github.com/treeverse/lakefs/pkg/auth"
	"github.com/treeverse/lakefs/pkg/auth/model"
	"github.com/treeverse/lakefs/pkg/auth/tokenid"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/kaos/repos"
)

// AC-50 to AC-52: the lake records who creates a dataset, and only when that is a person whose
// email it knows. The test's auth service knows one user, admin, so every caller has that name.
func TestController_DatasetOwner(t *testing.T) {
	handler, deps := setupHandler(t)
	createDefaultAdminUser(t, setupClientByEndpoint(t, setupServer(t, handler).URL, "", ""))
	ctx := t.Context()
	as := func(source, email string) apigen.ClientWithResponsesInterface {
		user := &model.User{Username: "admin", Source: source, Email: &email}
		server := setupServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), user)))
		}))
		return setupClientByEndpoint(t, server.URL, "", "")
	}
	create := func(clt apigen.ClientWithResponsesInterface, name string, bare bool) graveler.RepositoryMetadata {
		resp, err := clt.CreateRepositoryWithResponse(ctx, &apigen.CreateRepositoryParams{Bare: &bare}, apigen.CreateRepositoryJSONRequestBody{
			DefaultBranch: apiutil.Ptr("main"), Name: name, StorageNamespace: onBlock(deps, name),
		})
		verifyResponseOK(t, resp, err)
		md, err := deps.catalog.GetRepositoryMetadata(ctx, name)
		require.NoError(t, err)
		return md
	}
	const alice = "alice@acme.com"
	person := as(tokenid.UserSource, alice)
	both := graveler.RepositoryMetadata{repos.KeyOwner: alice, repos.KeyCreatedBy: alice}

	require.Equal(t, both, create(person, "dataset-owned", false))
	require.Equal(t, both, create(person, "dataset-owned-bare", true))
	require.Empty(t, create(person, "owned-scratch", false), "not a dataset")
	require.Empty(t, create(as("", "kaos-app-yolo@acme.com"), "dataset-by-app", false), "an app")
	require.Empty(t, create(as(tokenid.UserSource, "vision-mlflow-svc-1@svc.kubecore"), "dataset-by-machine", false), "a machine user")

	set := func(md map[string]string) *apigen.SetRepositoryMetadataResponse {
		resp, err := person.SetRepositoryMetadataWithResponse(ctx, "dataset-owned", apigen.SetRepositoryMetadataJSONRequestBody{
			Metadata: apigen.RepositoryMetadataSet_Metadata{AdditionalProperties: md},
		})
		require.NoError(t, err)
		return resp
	}
	del := func(key string) int {
		resp, err := person.DeleteRepositoryMetadataWithResponse(ctx, "dataset-owned", apigen.DeleteRepositoryMetadataJSONRequestBody{Keys: []string{key}})
		require.NoError(t, err)
		return resp.StatusCode()
	}

	// kaos-lib labels the dataset after it created it: both labels stay.
	require.Equal(t, http.StatusNoContent, set(map[string]string{
		repos.KeyKind: repos.KindDataset, repos.KeyTemplate: "yolo", repos.KeyDescription: "cars"}).StatusCode())
	md, err := deps.catalog.GetRepositoryMetadata(ctx, "dataset-owned")
	require.NoError(t, err)
	require.Equal(t, alice, md[repos.KeyOwner])
	require.Equal(t, alice, md[repos.KeyCreatedBy])

	refused := set(map[string]string{repos.KeyCreatedBy: "bob@acme.com"})
	require.Equal(t, http.StatusBadRequest, refused.StatusCode())
	require.Contains(t, string(refused.Body), "kaos.created_by is set by the platform only")
	require.Equal(t, http.StatusBadRequest, del(repos.KeyCreatedBy))
	require.Equal(t, http.StatusBadRequest, set(map[string]string{repos.KeyOwner: "a@acme.com,b@acme.com"}).StatusCode())
	require.Equal(t, http.StatusBadRequest, set(map[string]string{repos.KeyTags: "Night Shots"}).StatusCode())

	require.Equal(t, http.StatusNoContent, set(map[string]string{repos.KeyOwner: "bob@acme.com", repos.KeyTags: "cars,night"}).StatusCode())
	md, err = deps.catalog.GetRepositoryMetadata(ctx, "dataset-owned")
	require.NoError(t, err)
	require.Equal(t, "bob@acme.com", md[repos.KeyOwner])
	require.Equal(t, alice, md[repos.KeyCreatedBy], "a new owner does not change the creator")
	require.Equal(t, "cars,night", md[repos.KeyTags])
	require.Equal(t, http.StatusNoContent, del(repos.KeyOwner))
}
