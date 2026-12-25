package api

import (
	"errors"
	"io"
	"net/http"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
	"github.com/go-chi/chi/v5"
	"github.com/gorilla/sessions"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/treeverse/lakefs/pkg/api/apigen"
	"github.com/treeverse/lakefs/pkg/api/apiutil"
	"github.com/treeverse/lakefs/pkg/api/params"
	"github.com/treeverse/lakefs/pkg/auth"
	"github.com/treeverse/lakefs/pkg/auth/tokenid"
	"github.com/treeverse/lakefs/pkg/authentication"
	"github.com/treeverse/lakefs/pkg/block"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/config"
	"github.com/treeverse/lakefs/pkg/httputil"
	"github.com/treeverse/lakefs/pkg/kaos/cors"
	"github.com/treeverse/lakefs/pkg/kaos/datacatalog"
	"github.com/treeverse/lakefs/pkg/kaos/meluxina"
	"github.com/treeverse/lakefs/pkg/kaos/sharing"
	"github.com/treeverse/lakefs/pkg/kaos/storagesize"
	"github.com/treeverse/lakefs/pkg/kaos/templates"
	"github.com/treeverse/lakefs/pkg/kaos/uiconfig"
	"github.com/treeverse/lakefs/pkg/logging"
	"github.com/treeverse/lakefs/pkg/stats"
	"github.com/treeverse/lakefs/pkg/upload"
)

const (
	LoggerServiceName = "rest_api"

	extensionValidationExcludeBody = "x-validation-exclude-body"
	sessionMaxAge                  = 30 * 24 * 60 * 60 // 30 days in seconds, the gorilla/sessions v1.4.0 default (for backward compatibility)
)

func Serve(
	cfg config.Config,
	catalog *catalog.Catalog,
	authenticator auth.Authenticator,
	authService auth.Service,
	authenticationService authentication.Service,
	blockAdapter block.Adapter,
	metadataManager auth.MetadataManager,
	migrator Migrator,
	collector stats.Collector,
	actions actionsHandler,
	auditChecker AuditChecker,
	logger logging.Logger,
	gatewayDomains []string,
	snippets []params.CodeSnippet,
	pathProvider upload.PathProvider,
	usageReporter stats.UsageReporterOperations,
) *chi.Mux {
	logger.Info("initialize OpenAPI server")
	swagger, err := apigen.GetSwagger()
	if err != nil {
		panic(err)
	}
	sessionStore := sessions.NewCookieStore(authService.SecretStore().SharedSecret())
	// Configure cookie options to allow HTTP (for testing).
	// gorilla/sessions v1.4.0 changed defaults to "Secure:true" and "SameSite:None" -which breaks OAuth callbacks over HTTP
	sessionStore.Options = &sessions.Options{
		Path:     "/",
		MaxAge:   sessionMaxAge,
		HttpOnly: true,
		Secure:   cfg.GetBaseConfig().TLS.Enabled, // Only set Secure flag when TLS is enabled
		SameSite: http.SameSiteLaxMode,            // Lax allows OAuth callback redirects
	}
	oidcConfig := auth.OIDCConfig(cfg.AuthConfig().GetBaseAuthConfig().OIDC)
	cookieAuthConfig := auth.CookieAuthConfig(cfg.AuthConfig().GetBaseAuthConfig().CookieAuthVerification)
	r := chi.NewRouter()
	// Modified by KAOS: the KAOS console reads this API from the browser with a bearer token, GET
	// only, from the origins in kaos.ui.cors_origins (pkg/kaos/cors, PRD novelcore/kaos#1283), and
	// so are the KAOS routes it shows (PRD novelcore/kaos#2777 F-25).
	r.Use(cors.Middleware(cfg.GetBaseConfig().KAOS.UI.CORSOrigins, apiutil.BaseURL+"/",
		meluxina.Path, uiconfig.Path, storagesize.Path))
	apiRouter := r.With(
		OapiRequestValidatorWithOptions(swagger, &openapi3filter.Options{
			AuthenticationFunc: openapi3filter.NoopAuthenticationFunc,
		}),
		httputil.LoggingMiddleware(
			httputil.RequestIDHeaderName,
			logging.Fields{logging.ServiceNameFieldKey: LoggerServiceName},
			cfg.GetBaseConfig().Logging.AuditLogLevel,
			cfg.GetBaseConfig().Logging.TraceRequestHeaders,
			authService.IsAdvancedAuth()),
		AuthMiddleware(logger, swagger, authenticator, authService, sessionStore, &oidcConfig, &cookieAuthConfig),
		MetricsMiddleware(swagger, requestHistograms, requestCounter),
	)
	controller := NewController(
		cfg,
		catalog,
		authenticator,
		authService,
		authenticationService,
		blockAdapter,
		metadataManager,
		migrator,
		collector,
		actions,
		auditChecker,
		logger,
		sessionStore,
		pathProvider,
		usageReporter,
	)
	apigen.HandlerFromMuxWithBaseURL(controller, apiRouter, apiutil.BaseURL)

	r.Mount("/_health", httputil.ServeHealth())
	r.Mount("/metrics", promhttp.Handler())
	r.Mount("/_pprof/", httputil.ServePPROF("/_pprof/"))
	r.Mount("/openapi.json", http.HandlerFunc(swaggerSpecHandler))
	r.Mount(apiutil.BaseURL, http.HandlerFunc(InvalidAPIEndpointHandler))
	r.Mount("/logout", NewLogoutHandler(sessionStore, logger, cfg.AuthConfig().GetBaseAuthConfig().LogoutRedirectURL))
	// Modified by KAOS: browser sign-in with the identity provider (pkg/auth/tokenid, PRD
	// novelcore/kaos#1217 F-04).
	if bl := tokenid.NewBrowserLogin(cfg.GetBaseConfig().KAOS.BrowserLogin, sessionStore, authService.SecretStore().SharedSecret(),
		cfg.AuthConfig().GetBaseAuthConfig().LoginDuration, logger); bl != nil {
		r.Get("/oidc/login", bl.Login)
		r.Get("/oidc/callback", bl.Callback)
	}
	// Modified by KAOS: ML workflow pods exchange their token for an access key (F-05); the
	// project's own pods read the dataset catalog (PRD novelcore/kaos#1283 D-05).
	meluxinaServed := false
	if wl := tokenid.ActiveWorkload(); wl != nil {
		r.Post("/kaos/v1/credentials", wl.Exchange)
		cat := cfg.GetBaseConfig().KAOS.Catalog
		if ns := cat.Namespaces; datacatalog.Served(ns, cat.Workloads) {
			// Modified by KAOS: sizes no commit records are computed once and kept (PRD
			// novelcore/kaos#3183 F-16); nothing changes when none is configured.
			h := datacatalog.Handler{Catalog: datacatalog.WithSizes(catalog, datacatalog.ActiveSizes()), Verify: wl.Namespace, Namespaces: ns,
				Cache: datacatalog.NewCache(datacatalog.CacheTTL)}
			// Modified by KAOS: the pool's read API, one service account bound to this project's
			// audience, reads the catalog and nothing else (PRD novelcore/kaos#1533).
			if len(cat.Workloads) > 0 {
				h.VerifyWorkload, h.Workloads = wl.CatalogWorkload, cat.Workloads
				h.Project = config.CatalogProject(cat.Project, cfg.GetBaseConfig().KAOS.TokenIdentity.Project)
			}
			// Modified by KAOS: with kaos.sharing, the datasets sibling projects share with this
			// one follow its own (pkg/kaos/sharing, PRD novelcore/kaos#1283 F-12).
			if sh := sharing.Active(); sh != nil {
				h.Shared = sh.Aggregator.Shared
			}
			r.Method(http.MethodGet, "/kaos/v1/catalog", h)
			// Modified by KAOS: the same callers ask the size of given commits, for the run form's
			// disk estimate; nothing is listed or computed for it (PRD novelcore/kaos#3183 AC-49).
			r.Post("/kaos/v1/catalog/sizes", h.ServeSizes)
		}
		// What is staged on MeluXina: the stager's pods post a snapshot, signed-in people read it
		// (pkg/kaos/meluxina, PRD novelcore/kaos#1283 F-10).
		if ns, svc := cfg.GetBaseConfig().KAOS.Meluxina.Namespaces, meluxina.Active(); len(ns) > 0 && svc != nil {
			meluxinaServed = true
			h := meluxina.Handler{Service: svc, Verify: wl.Namespace, Namespaces: ns}
			authMW, err := GenericAuthMiddleware(logger, authenticator, authService, &oidcConfig, &cookieAuthConfig)
			if err != nil {
				panic(err)
			}
			r.Post("/kaos/v1/meluxina/snapshot", h.Post)
			r.With(authMW).Get(meluxina.Path, h.Get)
		}
	}
	// Modified by KAOS: cross-project dataset sharing (pkg/kaos/sharing, PRD novelcore/kaos#1283
	// F-12). /kaos/v1/peers answers the peers file (empty without kaos.sharing) to any signed-in
	// caller; /kaos/v1/shared answers the datasets shared with the caller's consumer groups,
	// which exist only with token identity.
	sharingMW, err := GenericAuthMiddleware(logger, authenticator, authService, &oidcConfig, &cookieAuthConfig)
	if err != nil {
		panic(err)
	}
	var peersFile *sharing.PeersFile
	var aggregator *sharing.Aggregator
	if sh := sharing.Active(); sh != nil {
		peersFile, aggregator = sh.Peers, sh.Aggregator
	}
	r.With(sharingMW).Method(http.MethodGet, "/kaos/v1/peers", sharing.PeersHandler{File: peersFile})
	// Modified by KAOS: what sibling projects share with this one, for the Datasets page (PRD
	// novelcore/kaos#1283 F-12): any signed-in caller, from the catalog's aggregation and cache;
	// nothing without kaos.sharing.
	r.With(sharingMW).Method(http.MethodGet, sharing.SharedWithUsPath, sharing.SharedWithUsHandler{
		Project: cfg.GetBaseConfig().KAOS.TokenIdentity.Project, Aggregator: aggregator,
	})
	if tokenid.Active() != nil {
		r.With(sharingMW).Method(http.MethodGet, sharing.SharedPath, sharing.SharedHandler{
			Catalog: datacatalog.WithSizes(catalog, datacatalog.ActiveSizes()), Groups: authService, Owner: cfg.GetBaseConfig().KAOS.TokenIdentity.Project,
		})
	}
	// Modified by KAOS: an app reads a dataset another project shares with its own project as
	// itself, not with the project's key (pkg/kaos/sharing, PRD novelcore/kaos#1911 D-44, kaos#2089).
	// Owner side: a reading project's machine user asks for a key of one of its apps. Reading
	// side: a declared app asks this data store, which asks the owner's. Both need workload
	// identity, which gives exchanged keys their lifetime.
	if wl := tokenid.ActiveWorkload(); wl != nil && tokenid.Active() != nil {
		kaosCfg := cfg.GetBaseConfig().KAOS
		r.With(sharingMW).Method(http.MethodPost, sharing.PeerCredentialsPath, sharing.PeerCredentialsHandler{
			Users: authService, TTL: kaosCfg.WorkloadIdentity.KeyTTL, MaxUsers: kaosCfg.Sharing.PeerUsersMax,
		})
		if sh := sharing.Active(); sh != nil {
			r.With(sharingMW).Method(http.MethodPost, sharing.SharedCredentialsPath, sharing.PeerExchangeHandler{
				Project: kaosCfg.TokenIdentity.Project,
				Peers:   func() []sharing.Peer { return sh.Peers.Get().Peers },
				Token:   sh.Aggregator.Token,
				IsApp:   wl.IsApp,
				Client:  &http.Client{},
			})
		}
	}
	// Modified by KAOS: dataset layouts for the UI and the CLI (pkg/kaos/templates, PRD
	// novelcore/kaos#1283 F-04/F-05): the built-in ones and the project's own (main of its
	// "layouts" repository), to signed-in callers. They render files, which the caller commits as
	// itself, and check a dataset against a layout's declarative rules (never its hook).
	th := templates.Handler{
		StorageNamespacePrefix: cfg.GetBaseConfig().KAOS.Repositories.StorageNamespacePrefix,
		Store:                  &templates.CatalogStore{Catalog: catalog, Blocks: catalog.BlockAdapter},
		Auth:                   authService,
	}
	// Modified by KAOS: what the bucket holds for each repository, to signed-in people for the
	// repositories they may read (pkg/kaos/storagesize, PRD novelcore/kaos#2777 F-26).
	if svc := storagesize.Active(); svc != nil {
		r.With(sharingMW).Method(http.MethodGet, storagesize.Path, storagesize.Handler{Service: svc, Auth: authService})
	}
	// The header's link back to the KAOS console (kaos.ui.console_url) and the Model panel's links
	// to MLflow (kaos.ui.mlflow_url).
	r.Method(http.MethodGet, uiconfig.Path, uiconfig.Handler{
		ConsoleURL:       cfg.GetBaseConfig().KAOS.UI.ConsoleURL,
		MLflowURL:        cfg.GetBaseConfig().KAOS.UI.MLflowURL,
		LegacyRepository: cfg.GetBaseConfig().KAOS.Repositories.LegacyRepository,
		Meluxina:         meluxinaServed,
		Storage:          storagesize.Active() != nil,
		Project:          cfg.GetBaseConfig().KAOS.TokenIdentity.Project,
		KaosLibSupport:   cfg.GetBaseConfig().KAOS.KaosLib.Support,
	})
	r.With(sharingMW).Get("/kaos/v1/dataset-templates", th.List)
	r.With(sharingMW).Post("/kaos/v1/dataset-templates/{name}/render", th.Render)
	r.With(sharingMW).Post("/kaos/v1/dataset-templates/{name}/parse", th.Parse)
	r.With(sharingMW).Post("/kaos/v1/dataset-templates/{name}/validate", th.Validate)

	// Configuration flag to control if the embedded UI is served
	// or not and assign the correct handler for each case.
	var rootHandler http.Handler
	if cfg.UIConfig().IsUIEnabled() {
		// Handler which serves the embedded UI
		// as well as handles erroneous S3 gateway requests
		// and returns a compatible response
		rootHandler = NewUIHandler(gatewayDomains, snippets)
	} else {
		// Handler which only handles erroneous S3 gateway requests
		// and returns a compatible response
		rootHandler = NewS3GatewayEndpointErrorHandler(gatewayDomains)
	}
	r.Mount("/", rootHandler)

	authenticationService.RegisterAdditionalRoutes(r, sessionStore)

	return r
}

func swaggerSpecHandler(w http.ResponseWriter, _ *http.Request) {
	reader, err := apigen.GetSwaggerSpecReader()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.Copy(w, reader)
}

// OapiRequestValidatorWithOptions Creates middleware to validate request by swagger spec.
// This middleware is good for net/http either since go-chi is 100% compatible with net/http.
// The original implementation can be found at https://github.com/deepmap/oapi-codegen/blob/master/pkg/chi-middleware/oapi_validate.go
// Use our own implementation in order to:
//  1. Use the latest version kin-openapi (can switch back when oapi-codegen will be updated)
//  2. For file upload wanted to skip body validation for two reasons:
//     a. didn't find a way for the validator to accept any file content type
//     b. didn't want the validator to read the complete request body for the specific request
func OapiRequestValidatorWithOptions(swagger *openapi3.T, options *openapi3filter.Options) func(http.Handler) http.Handler {
	router, err := legacy.NewRouter(swagger)
	if err != nil {
		panic(err)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// find route
			route, m, err := router.FindRoute(r)
			if err != nil {
				// We failed to find a matching route for the request.
				writeError(w, r, http.StatusBadRequest, err.Error())
				return
			}

			// include operation id from route in the context for logging
			r = r.WithContext(logging.AddFields(r.Context(), logging.Fields{"operation_id": route.Operation.OperationID}))

			// validate request
			statusCode, err := validateRequest(r, route, m, options)
			if err != nil {
				writeError(w, r, statusCode, err.Error())
				return
			}
			// serve
			next.ServeHTTP(w, r)
		})
	}
}

func validateRequest(r *http.Request, route *routers.Route, pathParams map[string]string, options *openapi3filter.Options) (int, error) {
	// Extension - validation exclude body
	validated := r
	if _, ok := route.Operation.Extensions[extensionValidationExcludeBody]; ok {
		o := *options
		o.ExcludeRequestBody = true
		options = &o
		// Modified by KAOS: kin-openapi after v0.131 reads the whole body even when
		// ExcludeRequestBody is set, buffering every upload in memory (a 1 GiB object took the
		// server to 2.8 GB). The validator sees a body-less copy; the handler streams the real
		// one (PRD novelcore/kaos#1217 F-09).
		validated = r.Clone(r.Context())
		validated.Body = http.NoBody
	}

	// Validate request
	requestValidationInput := &openapi3filter.RequestValidationInput{
		Request:    validated,
		PathParams: pathParams,
		Route:      route,
		Options:    options,
	}
	if err := openapi3filter.ValidateRequest(r.Context(), requestValidationInput); err != nil {
		var reqErr *openapi3filter.RequestError
		if errors.As(err, &reqErr) {
			return http.StatusBadRequest, err
		}
		var seqErr *openapi3filter.SecurityRequirementsError
		if errors.As(err, &seqErr) {
			return http.StatusUnauthorized, err
		}
		return http.StatusInternalServerError, err
	}
	return http.StatusOK, nil
}

// InvalidAPIEndpointHandler returns ErrInvalidAPIEndpoint, and is currently being used to ensure
// that routes under the pattern it is used with in chi.Router.Mount (i.e. /api/v1) are
// not accessible.
func InvalidAPIEndpointHandler(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusNotFound, ErrInvalidAPIEndpoint)
}
