// KAOS (kaos-lake, PRD novelcore/kaos#2777 F-23): new file, Apache-2.0.

package api_test

import (
	"context"
	"maps"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/contrib/auth/acl"
	"github.com/treeverse/lakefs/pkg/api/apigen"
	"github.com/treeverse/lakefs/pkg/api/apiutil"
	"github.com/treeverse/lakefs/pkg/auth"
	"github.com/treeverse/lakefs/pkg/auth/crypt"
	"github.com/treeverse/lakefs/pkg/auth/declared"
	"github.com/treeverse/lakefs/pkg/auth/model"
	"github.com/treeverse/lakefs/pkg/auth/multiuser"
	authparams "github.com/treeverse/lakefs/pkg/auth/params"
	"github.com/treeverse/lakefs/pkg/auth/setup"
	"github.com/treeverse/lakefs/pkg/auth/tokenid"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/kaos/repos"
	"github.com/treeverse/lakefs/pkg/kv"
	"github.com/treeverse/lakefs/pkg/logging"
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

// AC-51 with the server's own multi-user service and policies: a Developer of the project changes
// a dataset's owner, a Viewer does not. A Developer whose token has no email of theirs creates a
// dataset without an owner, and the log says so.
func TestController_DatasetOwnerRights(t *testing.T) {
	ctx := t.Context()
	var svc auth.Service
	log := &infoLog{lines: &infoLines{}}
	handler, deps := setupHandlerWith(t, func(store kv.Store) auth.Service {
		svc = &multiuser.Service{AuthService: acl.NewAuthService(store, crypt.NewSecretStore([]byte("k")), authparams.ServiceCache{})}
		return svc
	}, log)
	require.NoError(t, setup.CreateRBACBaseGroups(ctx, svc, time.Now()))
	_, err := declared.Reconcile(ctx, svc, nil, 0) // the policy that lets Developers create and label datasets
	require.NoError(t, err)
	as := func(email, group string) apigen.ClientWithResponsesInterface {
		_, err := svc.CreateUser(ctx, &model.User{Username: email, Email: &email, Source: tokenid.UserSource, CreatedAt: time.Now()})
		require.NoError(t, err)
		require.NoError(t, svc.AddUserToGroup(ctx, email, group))
		user, err := svc.GetUser(ctx, email)
		require.NoError(t, err)
		server := setupServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), user)))
		}))
		return setupClientByEndpoint(t, server.URL, "", "")
	}
	create := func(clt apigen.ClientWithResponsesInterface, name string, bare bool) {
		resp, err := clt.CreateRepositoryWithResponse(ctx, &apigen.CreateRepositoryParams{Bare: &bare}, apigen.CreateRepositoryJSONRequestBody{
			DefaultBranch: apiutil.Ptr("main"), Name: name, StorageNamespace: onBlock(deps, name),
		})
		verifyResponseOK(t, resp, err)
	}
	setOwner := func(clt apigen.ClientWithResponsesInterface, owner string) int {
		resp, err := clt.SetRepositoryMetadataWithResponse(ctx, "dataset-rights", apigen.SetRepositoryMetadataJSONRequestBody{
			Metadata: apigen.RepositoryMetadataSet_Metadata{AdditionalProperties: map[string]string{repos.KeyOwner: owner}},
		})
		require.NoError(t, err)
		return resp.StatusCode()
	}
	owner := func() string {
		md, err := deps.catalog.GetRepositoryMetadata(ctx, "dataset-rights")
		require.NoError(t, err)
		return md[repos.KeyOwner]
	}

	create(as("alice@acme.com", setup.DevelopersGroup), "dataset-rights", false)
	require.Equal(t, "alice@acme.com", owner())
	require.Empty(t, log.lines.about("dataset-rights"))

	const noEmail = "acme-bob@svc.kubecore"
	developer := as(noEmail, setup.DevelopersGroup)
	require.Equal(t, http.StatusNoContent, setOwner(developer, "bob@acme.com"))
	require.Equal(t, "bob@acme.com", owner())
	viewer := as("carol@acme.com", setup.ViewersGroup)
	require.Equal(t, http.StatusUnauthorized, setOwner(viewer, "carol@acme.com"))
	require.Equal(t, "bob@acme.com", owner(), "a Viewer changes nothing")

	for name, bare := range map[string]bool{"dataset-ownerless": false, "dataset-ownerless-bare": true} {
		create(developer, name, bare)
		md, err := deps.catalog.GetRepositoryMetadata(ctx, name)
		require.NoError(t, err)
		require.Empty(t, md)
		lines := log.lines.about(name)
		require.Len(t, lines, 1, name)
		require.Equal(t, noEmail, lines[0]["user"])
		require.Contains(t, lines[0]["msg"], "No owner recorded")
	}
}

// infoLog is a logger that keeps its info lines with their fields.
type infoLog struct {
	logging.DummyLogger
	fields logging.Fields
	lines  *infoLines
}

type infoLines struct {
	mu  sync.Mutex
	all []logging.Fields
}

// about returns the info lines whose repository field is repository.
func (l *infoLines) about(repository string) []logging.Fields {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []logging.Fields
	for _, f := range l.all {
		if f["repository"] == repository {
			out = append(out, f)
		}
	}
	return out
}

func (l *infoLog) WithContext(context.Context) logging.Logger { return l }

func (l *infoLog) WithError(error) logging.Logger { return l }

func (l *infoLog) WithField(key string, value any) logging.Logger {
	return l.WithFields(logging.Fields{key: value})
}

func (l *infoLog) WithFields(fields logging.Fields) logging.Logger {
	all := logging.Fields{}
	maps.Copy(all, l.fields)
	maps.Copy(all, fields)
	return &infoLog{fields: all, lines: l.lines}
}

func (l *infoLog) Info(args ...any) {
	line := logging.Fields{"msg": args[0]}
	maps.Copy(line, l.fields)
	l.lines.mu.Lock()
	defer l.lines.mu.Unlock()
	l.lines.all = append(l.lines.all, line)
}
