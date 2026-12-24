package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"text/template"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/go-co-op/gocron"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/treeverse/lakefs/pkg/actions"
	"github.com/treeverse/lakefs/pkg/api"
	"github.com/treeverse/lakefs/pkg/auth"
	"github.com/treeverse/lakefs/pkg/auth/declared"
	"github.com/treeverse/lakefs/pkg/auth/multiuser"
	"github.com/treeverse/lakefs/pkg/auth/rekey"
	"github.com/treeverse/lakefs/pkg/auth/tokenid"
	"github.com/treeverse/lakefs/pkg/authentication"
	"github.com/treeverse/lakefs/pkg/block"
	blockfactory "github.com/treeverse/lakefs/pkg/block/factory"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/config"
	"github.com/treeverse/lakefs/pkg/gateway"
	"github.com/treeverse/lakefs/pkg/gateway/multipart"
	"github.com/treeverse/lakefs/pkg/gateway/sig"
	"github.com/treeverse/lakefs/pkg/graveler/ref"
	"github.com/treeverse/lakefs/pkg/httputil"
	"github.com/treeverse/lakefs/pkg/kaos/datacatalog"
	"github.com/treeverse/lakefs/pkg/kaos/datasetevents"
	"github.com/treeverse/lakefs/pkg/kaos/meluxina"
	"github.com/treeverse/lakefs/pkg/kaos/repos"
	"github.com/treeverse/lakefs/pkg/kaos/sharing"
	"github.com/treeverse/lakefs/pkg/kaos/storagesize"
	"github.com/treeverse/lakefs/pkg/kv"
	_ "github.com/treeverse/lakefs/pkg/kv/cosmosdb"
	_ "github.com/treeverse/lakefs/pkg/kv/dynamodb"
	"github.com/treeverse/lakefs/pkg/kv/kvparams"
	"github.com/treeverse/lakefs/pkg/kv/local"
	"github.com/treeverse/lakefs/pkg/kv/mem"
	_ "github.com/treeverse/lakefs/pkg/kv/postgres"
	"github.com/treeverse/lakefs/pkg/logging"
	"github.com/treeverse/lakefs/pkg/stats"
	"github.com/treeverse/lakefs/pkg/upload"
	"github.com/treeverse/lakefs/pkg/version"
)

const (
	gracefulShutdownTimeout = 30 * time.Second

	mismatchedReposFlagName = "allow-mismatched-repos"
)

type Shutter interface {
	Shutdown(context.Context) error
}

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "Run lakeFS",
	Run: func(cmd *cobra.Command, args []string) {
		logger := logging.ContextUnavailable()
		cfg := LoadConfig()
		baseCfg := cfg.GetBaseConfig()
		viper.WatchConfig()
		viper.OnConfigChange(func(in fsnotify.Event) {
			// get current level before calling BuildConfig
			currentLevel := logging.Level()
			c, err := config.BuildConfig("")
			if err != nil {
				logger.WithError(err).Error("Failed to reload configuration")
				return
			}
			baseCfg := c.GetBaseConfig()
			if baseCfg.Logging.Level != currentLevel {
				logger.WithField("level", baseCfg.Logging.Level).Info("Update logging level")
				logging.SetLevel(baseCfg.Logging.Level)
			}
		})

		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		logger.WithField("version", version.Version).Info("lakeFS run")

		kvParams, err := kvparams.NewConfig(&baseCfg.Database)
		if err != nil {
			logger.WithError(err).Fatal("Get KV params")
		}
		kvStore, err := kv.Open(ctx, enableKVParamsMetrics(kvParams))
		if err != nil {
			logger.WithError(err).Fatal("Failed to open KV store")
		}
		defer kvStore.Close()

		_, err = kv.ValidateSchemaVersion(ctx, kvStore)
		if err != nil && !errors.Is(err, kv.ErrNotFound) {
			logger.WithError(err).Fatal("Failure on schema validation")
		}

		migrator := kv.NewDatabaseMigrator(kvParams)
		multipartTracker := multipart.NewTracker(kvStore)
		actionsStore := actions.NewActionsKVStore(kvStore)
		installationID := baseCfg.Installation.FixedID
		authMetadataManager := auth.NewKVMetadataManager(version.Version, installationID, baseCfg.Database.Type, kvStore)
		idGen := &actions.DecreasingIDGenerator{}

		// Modified by KAOS: move stored secrets off auth.encrypt.previous_secret_key before any
		// auth service reads them (PRD novelcore/kaos#1217 T-07).
		if n, err := rekey.FromConfig(ctx, cfg, kvStore); err != nil {
			logger.WithError(err).Fatal("Failed to re-encrypt stored secrets with auth.encrypt.secret_key")
		} else if n > 0 {
			logger.WithField("count", n).Info("Re-encrypted stored secrets with auth.encrypt.secret_key")
		}

		// Modified by KAOS: multiuser.NewAuthService adds the in-process multi-user auth mode
		// (auth.ui_config.rbac "internal", PRD novelcore/kaos#1217 F-02) and otherwise calls auth.NewAuthService.
		authService := multiuser.NewAuthService(ctx, cfg, logger, kvStore, authMetadataManager)

		// Modified by KAOS: workload tokens of ML pods act as their app user, and are exchanged
		// for access keys that expire (F-05). The app users, and the namespace each app's pods
		// run in, are the declared ones.
		var exchangeTTL time.Duration
		declaredApps := &declared.Loaded{}
		// Modified by KAOS: nobody but the reconcile creates a repository an app declares (PRD
		// novelcore/kaos#1911 CON-02).
		repos.Declare(declaredApps.Datasets)
		var producedCatalog atomic.Pointer[catalog.Catalog]
		if workload := baseCfg.KAOS.WorkloadIdentity; workload.Audience != "" {
			if baseCfg.KAOS.AppUsers.Path == "" {
				logger.Fatal("kaos.workload_identity needs kaos.app_users.path")
			}
			exchangeTTL = workload.KeyTTL
			authService = declared.ExpiringKeys(authService, exchangeTTL)
			if err := tokenid.ConfigureWorkload(workload, authService, declaredApps); err != nil {
				logger.WithError(err).Fatal("kaos.workload_identity")
			}
		}
		// Modified by KAOS: keep declared ML app users and their keys applied (PRD
		// novelcore/kaos#1217 F-06). Only the multi-user store has users to declare.
		if appUsers := baseCfg.KAOS.AppUsers; appUsers.Path != "" {
			if !multiuser.Enabled(cfg) {
				logger.Fatal(`kaos.app_users.path needs auth.ui_config.rbac "internal"`)
			}
			go declared.Run(ctx, authService, appUsers.Path, appUsers.Interval, exchangeTTL, declaredApps, logger,
				declared.WithLegacyRepository(baseCfg.KAOS.Repositories.LegacyRepository),
				// An app writes a dataset it declares only once it exists as its own with main
				// protected (PRD novelcore/kaos#1911 CON-02, CON-03). The catalog starts below.
				declared.WithProducedDatasets(func(ctx context.Context, dataset, app string) bool {
					c := producedCatalog.Load()
					if c == nil {
						return false
					}
					ready, err := repos.ProducedBy(ctx, c, dataset, app)
					if err != nil {
						logger.WithError(err).WithField("dataset", dataset).Warn("Produced dataset not readable: its app only reads it")
					}
					return ready
				}),
				// The repositories reconcile wakes this one as soon as it has made a dataset, and
				// the dataset says it is ready for its app only after the grant is in place and old
				// enough (repos.KeyGrant). PRD novelcore/kaos#1911 CON-02.
				declared.WithWake(repos.Changed()),
				declared.WithAfterRound(func(ctx context.Context) bool {
					c := producedCatalog.Load()
					if c == nil || baseCfg.KAOS.Repositories.StorageNamespacePrefix == "" {
						return false
					}
					authCache := cfg.AuthConfig().GetBaseAuthConfig().Cache
					changes, waiting, err := repos.ReconcileGrants(ctx, c, func(ctx context.Context, dataset, app string) (time.Time, bool, error) {
						return declared.GrantedSince(ctx, authService, dataset, app)
					}, authCache.TTL+authCache.Jitter+repos.SettleMargin, time.Now())
					for _, ch := range changes {
						logger.Info(ch)
					}
					if err != nil {
						logger.WithError(err).Error("Produced dataset grants not recorded")
					}
					return waiting || err != nil
				}))
		}
		// Modified by KAOS: identity-provider tokens as bearer tokens (F-03).
		if tokenIdentity := baseCfg.KAOS.TokenIdentity; tokenIdentity.Issuer != "" {
			if !multiuser.Enabled(cfg) {
				logger.Fatal(`kaos.token_identity needs auth.ui_config.rbac "internal"`)
			}
			if err := tokenid.Configure(tokenIdentity, authService); err != nil {
				logger.WithError(err).Fatal("kaos.token_identity")
			}
		}

		authenticationService, err := authentication.NewAuthenticationService(ctx, cfg, logger)
		if err != nil {
			logger.WithError(err).Fatal("failed to create authentication service")
		}

		metadata := initStatsMetadata(ctx, logger, authMetadataManager, cfg)
		bufferedCollector := stats.NewBufferedCollector(metadata.InstallationID, stats.Config(baseCfg.Stats),
			stats.WithLogger(logger.WithField("service", "stats_collector")))

		// init block store
		blockStore, err := blockfactory.BuildBlockAdapterWithMetrics(ctx, bufferedCollector, cfg)
		if err != nil {
			logger.WithError(err).Fatal("Failed to create block adapter")
		}

		blockstoreMetadata, err := blockStore.BlockstoreMetadata(ctx)
		if err != nil {
			logger.WithError(err).Fatal("Failed to get block adapter metadata")
		}
		if !blockstoreMetadata.IsProductionSafe {
			blockstoreType := blockStore.BlockstoreType()
			printLocalWarning(os.Stderr, fmt.Sprintf("blockstore type %s", blockstoreType))
			logger.WithField("adapter_type", blockstoreType).Warn("Block adapter NOT SUPPORTED for production use")
		}

		bufferedCollector.SetRuntimeCollector(blockStore.RuntimeStats)
		// send metadata
		bufferedCollector.CollectMetadata(metadata)

		catalogConfig := catalog.Config{
			Config:                  cfg,
			KVStore:                 kvStore,
			PathProvider:            upload.DefaultPathProvider,
			ErrorToStatusCodeAndMsg: api.ErrorToStatusAndMsg,
		}

		c, err := catalog.New(ctx, catalogConfig)
		if err != nil {
			logger.WithError(err).Fatal("failed to create catalog")
		}
		defer func() { _ = c.Close() }()
		producedCatalog.Store(c)

		// Modified by KAOS: keep the latest MeluXina staging snapshot across restarts (PRD
		// novelcore/kaos#1283 F-10).
		meluxina.Configure(kvStore)

		// Modified by KAOS: a dataset version whose commit records no size gets one, computed once
		// in the background and kept in the key-value store (PRD novelcore/kaos#3183 F-16).
		datacatalog.ConfigureSizes(kvStore, c)

		// Modified by KAOS: measure what the bucket holds per repository (PRD
		// novelcore/kaos#2777 F-26).
		if s := baseCfg.KAOS.Storage; s.Interval > 0 {
			svc := storagesize.New(kvStore, c, c.BlockAdapter,
				storagesize.Options{Interval: s.Interval, MaxObjects: s.MaxObjects}, logger)
			storagesize.SetActive(svc)
			go svc.Run(ctx)
		}

		// Modified by KAOS: read the datasets sibling projects share with this one (PRD
		// novelcore/kaos#1283 F-12).
		if sh, err := sharing.Configure(baseCfg.KAOS.Sharing, baseCfg.KAOS.TokenIdentity, logger); err != nil {
			logger.WithError(err).Fatal("kaos.sharing")
		} else if sh != nil {
			go sh.Run(ctx)
		}

		// Modified by KAOS: a dataset change re-renders the project's pipelines (PRD
		// novelcore/kaos#1283 D-05).
		if _, err := datasetevents.Configure(baseCfg.KAOS.DatasetEvents.Namespace, logger); err != nil {
			logger.WithError(err).Fatal("kaos.dataset_events")
		}

		// Modified by KAOS: keep the project's default dataset, each declared app's outputs
		// repository (PRD novelcore/kaos#1283 F-01) and the datasets apps produce (PRD
		// novelcore/kaos#1911 F-10) in place.
		// Datasets shared with other projects get read-only grants in the multi-user store (F-12).
		if r := baseCfg.KAOS.Repositories; r.StorageNamespacePrefix != "" {
			authCache := cfg.AuthConfig().GetBaseAuthConfig().Cache
			var shares repos.AuthService
			if multiuser.Enabled(cfg) {
				shares = authService
			}
			go repos.Run(ctx, c, shares, r.StorageID, r.StorageNamespacePrefix, r.Location, r.DefaultDataset,
				declaredApps.Outputs, declaredApps.Datasets, r.Interval,
				// The longest a session keeps the policies it read, and a margin.
				authCache.TTL+authCache.Jitter+repos.SettleMargin,
				repos.Retention{RunBranchTTL: r.RunBranchTTL, KeepDays: r.KeepDays, Interval: r.RetentionInterval}, logger)
		}

		// Setup usage reporter - it is no longer possible to disable it
		usageReporter := stats.NewUsageReporter(metadata.InstallationID, kvStore)
		usageReporter.Start(ctx, baseCfg.UsageReport.FlushInterval, logger.WithField("service", "usage_report"))
		if viper.IsSet("usage_report.enabled") {
			logger.Warn("usage_report.enabled is deprecated. Value is ignored.")
		}

		deleteScheduler := gocron.NewScheduler(time.UTC)
		err = scheduleCleanupJobs(ctx, deleteScheduler, c)
		if err != nil {
			logger.WithError(err).Fatal("Failed to schedule cleanup jobs")
		}
		deleteScheduler.StartAsync()

		// initial setup - support only when a local database is configured.
		// local database lock will make sure that only one instance will run the setup.
		if (kvParams.Type == local.DriverName || kvParams.Type == mem.DriverName) &&
			baseCfg.Installation.UserName != "" && baseCfg.Installation.AccessKeyID.SecureValue() != "" && baseCfg.Installation.SecretAccessKey.SecureValue() != "" {
			setupCreds, err := setupLakeFS(ctx, cfg, authMetadataManager, authService, baseCfg.Installation.UserName,
				baseCfg.Installation.AccessKeyID.SecureValue(), baseCfg.Installation.SecretAccessKey.SecureValue(), false)
			if err != nil {
				logger.WithError(err).WithField("admin", baseCfg.Installation.UserName).Fatal("Failed to initial setup environment")
			}
			if setupCreds != nil {
				logger.WithField("admin", baseCfg.Installation.UserName).Info("Initial setup completed successfully")
			}
		}

		actionsService := actions.NewService(
			ctx,
			actionsStore,
			catalog.NewActionsSource(c),
			catalog.NewActionsOutputWriter(c.BlockAdapter),
			idGen,
			bufferedCollector,
			actions.Config(baseCfg.Actions),
			baseCfg.ListenAddress,
		)

		// wire actions into entry catalog
		defer actionsService.Stop()
		c.SetHooksHandler(actionsService)

		middlewareAuthenticator, err := authentication.BuildAuthenticatorChain(cfg, logger, authService)
		if err != nil {
			logger.WithError(err).Fatal("failed to create authentication chain")
		}

		auditChecker := version.NewDefaultAuditChecker(baseCfg.Security.AuditCheckURL, metadata.InstallationID, version.NewDefaultVersionSource(baseCfg.Security.CheckLatestVersionCache))
		defer auditChecker.Close()
		// Modified by KAOS: an empty security.audit_check_url (the kaos-lake default) turns the
		// periodic audit check off; upstream always ran it.
		if !version.IsVersionUnreleased() && baseCfg.Security.AuditCheckURL != "" {
			auditChecker.StartPeriodicCheck(ctx, baseCfg.Security.AuditCheckInterval, logger)
		}

		allowForeign, err := cmd.Flags().GetBool(mismatchedReposFlagName)
		if err != nil {
			logger.WithError(err).Fatal(mismatchedReposFlagName)
		}
		if !allowForeign {
			checkRepos(ctx, logger, cfg, authMetadataManager, blockStore, c)
		}

		// update health info with installation ID
		httputil.SetHealthHandlerInfo(metadata.InstallationID)

		// start API server
		apiHandler := api.Serve(
			cfg,
			c,
			middlewareAuthenticator,
			authService,
			authenticationService,
			blockStore,
			authMetadataManager,
			migrator,
			bufferedCollector,
			actionsService,
			auditChecker,
			logger.WithField("service", "api_gateway"),
			baseCfg.Gateways.S3.DomainNames,
			cfg.UIConfig().GetSnippets(),
			upload.DefaultPathProvider,
			usageReporter,
		)

		// init gateway server
		var s3FallbackURL *url.URL
		if baseCfg.Gateways.S3.FallbackURL != "" {
			s3FallbackURL, err = url.Parse(baseCfg.Gateways.S3.FallbackURL)
			if err != nil {
				logger.WithError(err).Fatal("Failed to parse s3 fallback URL")
			}
		}

		// setup authenticator for s3 gateway to also support swagger auth
		baseAuthCfg := cfg.AuthConfig().GetBaseAuthConfig()
		oidcConfig := auth.OIDCConfig(baseAuthCfg.OIDC)
		cookieAuthConfig := auth.CookieAuthConfig(baseAuthCfg.CookieAuthVerification)
		apiAuthenticator, err := api.GenericAuthMiddleware(
			logger.WithField("service", "s3_gateway"),
			middlewareAuthenticator,
			authService,
			&oidcConfig,
			&cookieAuthConfig,
		)
		if err != nil {
			logger.WithError(err).Fatal("could not initialize authenticator for S3 gateway")
		}

		s3gatewayHandler := gateway.NewHandler(
			baseCfg.Gateways.S3.Region,
			c,
			multipartTracker,
			blockStore,
			authService,
			baseCfg.Gateways.S3.DomainNames,
			bufferedCollector,
			upload.DefaultPathProvider,
			s3FallbackURL,
			baseCfg.Logging.AuditLogLevel,
			baseCfg.Logging.TraceRequestHeaders,
			baseCfg.Gateways.S3.VerifyUnsupported,
			authService.IsAdvancedAuth(),
		)
		s3gatewayHandler = apiAuthenticator(s3gatewayHandler)

		bufferedCollector.Start(ctx)
		defer bufferedCollector.Close()

		bufferedCollector.CollectEvent(stats.Event{Class: "global", Name: "run"})

		logger.WithField("listen_address", baseCfg.ListenAddress).Info("starting HTTP server")
		server := &http.Server{
			Addr:              baseCfg.ListenAddress,
			ReadHeaderTimeout: time.Minute,
			Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				// If the request has the S3 GW domain (exact or subdomain) - or carries an AWS sig, serve S3GW
				if httputil.HostMatches(request, baseCfg.Gateways.S3.DomainNames) ||
					httputil.HostSubdomainOf(request, baseCfg.Gateways.S3.DomainNames) ||
					sig.IsAWSSignedRequest(request) {
					s3gatewayHandler.ServeHTTP(writer, request)
					return
				}

				// Otherwise, serve the API handler
				apiHandler.ServeHTTP(writer, request)
			}),
		}

		actionsService.SetEndpoint(server)

		// register placeholder routes for services not available in OSS
		api.MountNotImplementedServices(apiHandler)

		go func() {
			var err error
			if baseCfg.TLS.Enabled {
				err = server.ListenAndServeTLS(baseCfg.TLS.CertFile, baseCfg.TLS.KeyFile)
			} else {
				err = server.ListenAndServe()
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				_, _ = fmt.Fprintf(os.Stderr, "Failed to listen on %s: %v\n", baseCfg.ListenAddress, err)
				os.Exit(1)
			}
		}()

		isQuickstart, err := cmd.Flags().GetBool(config.QuickstartConfiguration)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Failed to get command flag %s: %v\n", config.QuickstartConfiguration, err)
			os.Exit(1)
		}

		data := bannerData{
			SetupMessage: localBanner,
			Version:      version.Version,
		}
		if isQuickstart {
			data.SetupMessage = quickStartBanner
		}

		var buf bytes.Buffer
		err = bannerTemplate.Execute(&buf, data)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Failed formatting banner: %v\n", err)
			os.Exit(1)
		}
		printWelcome(os.Stderr, buf.String())
		gracefulShutdown(ctx, server)
	},
}

// checkRepos iterating on all repos and validates that their settings are correct.
func checkRepos(ctx context.Context, logger logging.Logger, config config.Config, authMetadataManager auth.MetadataManager, blockStore block.Adapter, c *catalog.Catalog) {
	initialized, err := authMetadataManager.IsInitialized(ctx)
	if err != nil {
		logger.WithError(err).Fatal("Failed to check if lakeFS is initialized")
	}
	if !initialized {
		logger.Debug("lakeFS isn't initialized, skipping mismatched adapter checks")
	} else {
		logger.
			WithField("adapter_type", blockStore.BlockstoreType()).
			Debug("lakeFS is initialized, checking repositories for mismatched adapter")
		hasMore := true
		next := ""

		for hasMore {
			var err error
			var repos []*catalog.Repository
			repos, hasMore, err = c.ListRepositories(ctx, -1, "", "", next)
			if err != nil {
				logger.WithError(err).Fatal("Checking existing repositories failed")
			}

			for _, repo := range repos {
				adapterConfig := config.StorageConfig().GetStorageByID(repo.StorageID)
				if adapterConfig == nil {
					logger.Fatalf("No storage configuration found for repository '%s', StorageID='%s'", repo.Name, repo.StorageID)
					continue
				}
				adapterStorageType := adapterConfig.BlockstoreType()
				nsURL, err := url.Parse(repo.StorageNamespace)
				if err != nil {
					logger.WithError(err).Fatalf("Failed to parse repository %s namespace '%s'", repo.Name, repo.StorageNamespace)
				}
				repoStorageType, err := block.GetStorageType(nsURL)
				if err != nil {
					logger.WithError(err).Fatalf("Failed to parse to parse storage type '%s'", nsURL)
				}

				checkForeignRepo(repoStorageType, logger, adapterStorageType, repo.Name)
				next = repo.Name
			}
		}
	}
}

func scheduleCleanupJobs(ctx context.Context, s *gocron.Scheduler, c *catalog.Catalog) error {
	const deleteExpiredTaskInterval = 24 * time.Hour

	jobData := []struct {
		name     string
		interval time.Duration
		fn       func(context.Context)
	}{
		{
			name:     "delete expired imports",
			interval: ref.ImportExpiryTime,
			fn:       c.DeleteExpiredImports,
		},
		{
			name:     "delete expired tasks",
			interval: deleteExpiredTaskInterval,
			fn:       c.DeleteExpiredTasks,
		},
	}

	for _, jd := range jobData {
		job, err := s.Every(jd.interval).Do(jd.fn, ctx)
		if err != nil {
			return fmt.Errorf("schedule %s failed: %w", jd.name, err)
		}
		job.SingletonMode()
	}
	return nil
}

// checkForeignRepo checks whether a repo storage namespace matches the block adapter.
// A foreign repo is a repository which namespace doesn't match the current block adapter.
// A foreign repo might exist if the lakeFS instance configuration changed after a repository was
// already created.
// The behavior of lakeFS for foreign repos is undefined and should be blocked.
func checkForeignRepo(repoStorageType block.StorageType, logger logging.Logger, adapterStorageType, repoName string) {
	if adapterStorageType != repoStorageType.BlockstoreType() {
		logger.Fatalf("Mismatched adapter detected. lakeFS started with adapter of type '%s', but repository '%s' is of type '%s'",
			adapterStorageType, repoName, repoStorageType.BlockstoreType())
	}
}

var bannerTemplate = template.Must(template.New("banner").Parse(runBannerTmpl))

const runBannerTmpl = `
lakeFS {{ .Version }} - Up and running (^C to shutdown)...


     ██╗      █████╗ ██╗  ██╗███████╗███████╗███████╗
     ██║     ██╔══██╗██║ ██╔╝██╔════╝██╔════╝██╔════╝
     ██║     ███████║█████╔╝ █████╗  █████╗  ███████╗
     ██║     ██╔══██║██╔═██╗ ██╔══╝  ██╔══╝  ╚════██║
     ███████╗██║  ██║██║  ██╗███████╗██║     ███████║
     ╚══════╝╚═╝  ╚═╝╚═╝  ╚═╝╚══════╝╚═╝     ╚══════╝
{{ .SetupMessage }}
│
│ For more information on how to use lakeFS,
│     check out the docs at https://docs.lakefs.io/quickstart/
│

│
│ For support or any other question,                         >(.＿.)<
│     join our Slack channel https://docs.lakefs.io/slack      (  )_
│

`

const localBanner = `
│
│ If you're running lakeFS locally for the first time,
│     complete the setup process at http://127.0.0.1:8000/setup
│`

var quickStartBanner = fmt.Sprintf(`
│
│ lakeFS running in quickstart mode.
│     Login at http://127.0.0.1:8000/
│
│     Access Key ID    : %s
│     Secret Access Key: %s
│
`, config.DefaultQuickstartKeyID, config.DefaultQuickstartSecretKey)

type bannerData struct {
	SetupMessage string
	Version      string
}

func printWelcome(w io.Writer, banner string) {
	_, _ = fmt.Fprint(w, banner)
	_, _ = fmt.Fprintf(w, "Version %s\n\n", version.Version)
}

const localWarningBanner = `
WARNING!

Using %s. This is suitable only for testing! It is NOT SUPPORTED for production.
`

func printLocalWarning(w io.Writer, msg string) {
	_, _ = fmt.Fprintf(w, localWarningBanner, msg)
}

func gracefulShutdown(ctx context.Context, services ...Shutter) {
	<-ctx.Done()

	_, _ = fmt.Fprintf(os.Stderr, "Shutting down...\n")
	ctx, cancel := context.WithTimeout(ctx, gracefulShutdownTimeout)
	defer cancel()
	for i, service := range services {
		if err := service.Shutdown(ctx); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Failed shutting down service [%d]: %s\n", i, err)
		}
	}
}

// enableKVParamsMetrics returns a copy of params.KV with postgres metrics enabled.
func enableKVParamsMetrics(p kvparams.Config) kvparams.Config {
	if p.Postgres == nil || p.Postgres.Metrics {
		return p
	}
	// make a copy of postgres settings and set metrics on
	pg := *p.Postgres
	pg.Metrics = true
	p.Postgres = &pg
	return p
}

//nolint:gochecknoinits
func init() {
	rootCmd.AddCommand(runCmd)

	runCmd.Flags().BoolP(mismatchedReposFlagName, "m", false, "Allow repositories from other object store types")
	if err := runCmd.Flags().MarkHidden(mismatchedReposFlagName); err != nil {
		// (internal error)
		_, _ = fmt.Fprint(os.Stderr, err)
		os.Exit(internalErrorCode)
	}
}
