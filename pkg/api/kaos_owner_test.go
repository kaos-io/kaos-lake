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

// ownerLake is a server with the multi-user auth service and policies the platform runs with. as
// returns a client that acts as a new user of a group; create makes a repository and returns its labels.
func ownerLake(t *testing.T) (as func(username, source, group string) apigen.ClientWithResponsesInterface,
	create func(clt apigen.ClientWithResponsesInterface, name string, bare bool) graveler.RepositoryMetadata,
	deps *dependencies, lines *infoLines) {
	t.Helper()
	ctx := t.Context()
	var svc auth.Service
	lines = &infoLines{}
	handler, deps := setupHandlerWith(t, func(store kv.Store) auth.Service {
		svc = &multiuser.Service{AuthService: acl.NewAuthService(store, crypt.NewSecretStore([]byte("k")), authparams.ServiceCache{})}
		return svc
	}, &infoLog{lines: lines})
	require.NoError(t, setup.CreateRBACBaseGroups(ctx, svc, time.Now()))
	_, err := declared.Reconcile(ctx, svc, nil, 0) // the policy that lets Developers create and label datasets
	require.NoError(t, err)
	as = func(username, source, group string) apigen.ClientWithResponsesInterface {
		_, err := svc.CreateUser(ctx, &model.User{Username: username, Email: &username, Source: source, CreatedAt: time.Now()})
		require.NoError(t, err)
		require.NoError(t, svc.AddUserToGroup(ctx, username, group))
		user, err := svc.GetUser(ctx, username)
		require.NoError(t, err)
		server := setupServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), user)))
		}))
		return setupClientByEndpoint(t, server.URL, "", "")
	}
	create = func(clt apigen.ClientWithResponsesInterface, name string, bare bool) graveler.RepositoryMetadata {
		resp, err := clt.CreateRepositoryWithResponse(ctx, &apigen.CreateRepositoryParams{Bare: &bare}, apigen.CreateRepositoryJSONRequestBody{
			DefaultBranch: apiutil.Ptr("main"), Name: name, StorageNamespace: onBlock(deps, name),
		})
		verifyResponseOK(t, resp, err)
		md, err := deps.catalog.GetRepositoryMetadata(ctx, name)
		require.NoError(t, err)
		return md
	}
	return as, create, deps, lines
}

// AC-50 to AC-52: the lake records the platform username of the account that creates a dataset, and
// nothing for an app or the admin.
func TestController_DatasetOwner(t *testing.T) {
	ctx := t.Context()
	as, create, deps, lines := ownerLake(t)
	const alice = "alice@acme.com"
	person := as(alice, tokenid.UserSource, setup.DevelopersGroup)
	both := func(name string) graveler.RepositoryMetadata {
		return graveler.RepositoryMetadata{repos.KeyOwner: name, repos.KeyCreatedBy: name}
	}

	require.Equal(t, both(alice), create(person, "dataset-owned", false))
	require.Equal(t, both(alice), create(person, "dataset-owned-bare", true))
	require.Empty(t, create(person, "owned-scratch", false), "not a dataset")
	require.Equal(t, both("acme-bob"),
		create(as("acme-bob@svc.kubecore", tokenid.UserSource, setup.DevelopersGroup), "dataset-by-login", false), "a login that is not an email")
	require.Equal(t, both("vision-mlflow-svc-12"),
		create(as("vision-mlflow-svc-12@svc.kubecore", tokenid.UserSource, setup.AdminsGroup), "dataset-by-machine", false), "a machine account")
	require.Empty(t, create(as("kaos-app-yolo", "", setup.DevelopersGroup), "dataset-by-app", false), "an app")
	require.Empty(t, create(as("admin", "internal", setup.AdminsGroup), "dataset-by-admin", false), "the admin")
	require.Empty(t, lines.about("dataset-by-app"))

	// A username that cannot be an owner: no labels, and the log says so.
	nameless := as("@svc.kubecore", tokenid.UserSource, setup.DevelopersGroup)
	for name, bare := range map[string]bool{"dataset-ownerless": false, "dataset-ownerless-bare": true} {
		require.Empty(t, create(nameless, name, bare))
		logged := lines.about(name)
		require.Len(t, logged, 1, name)
		require.Equal(t, "@svc.kubecore", logged[0]["user"])
		require.Contains(t, logged[0]["msg"], "No owner recorded")
	}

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

// AC-51: a Developer of the project changes a dataset's owner, a Viewer does not.
func TestController_DatasetOwnerRights(t *testing.T) {
	ctx := t.Context()
	as, create, deps, _ := ownerLake(t)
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

	create(as("alice@acme.com", tokenid.UserSource, setup.DevelopersGroup), "dataset-rights", false)
	require.Equal(t, "alice@acme.com", owner())
	require.Equal(t, http.StatusNoContent, setOwner(as("acme-bob@svc.kubecore", tokenid.UserSource, setup.DevelopersGroup), "acme-bob"))
	require.Equal(t, "acme-bob", owner())
	require.Equal(t, http.StatusUnauthorized, setOwner(as("carol@acme.com", tokenid.UserSource, setup.ViewersGroup), "carol@acme.com"))
	require.Equal(t, "acme-bob", owner(), "a Viewer changes nothing")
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
