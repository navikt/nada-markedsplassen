package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/navikt/nada-backend/pkg/kms"
	"riverqueue.com/riverui/riverproui"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/metric"

	promexp "go.opentelemetry.io/otel/exporters/prometheus"

	"github.com/navikt/nada-backend/pkg/pubsub"
	"github.com/navikt/nada-backend/pkg/syncers/workstation_signals"
	"github.com/riverqueue/river"

	"riverqueue.com/riverui"

	"github.com/navikt/nada-backend/pkg/syncers/bigquery_datasource_missing"

	"github.com/navikt/nada-backend/pkg/syncers/metabase_users"

	"github.com/navikt/nada-backend/pkg/cloudbilling"
	"github.com/navikt/nada-backend/pkg/iamcredentials"

	"github.com/navikt/nada-backend/pkg/artifactkeeper"
	"github.com/navikt/nada-backend/pkg/artifactregistry"
	"github.com/navikt/nada-backend/pkg/datavarehus"

	"github.com/navikt/nada-backend/pkg/cloudlogging"
	"github.com/navikt/nada-backend/pkg/worker"

	"github.com/navikt/nada-backend/pkg/cloudresourcemanager"
	"github.com/navikt/nada-backend/pkg/computeengine"

	"github.com/navikt/nada-backend/pkg/securewebproxy"
	"github.com/navikt/nada-backend/pkg/syncers/bigquery_sync_tables"
	"github.com/navikt/nada-backend/pkg/syncers/gar_cacher"
	"github.com/navikt/nada-backend/pkg/workstations"

	"github.com/navikt/nada-backend/pkg/syncers/bigquery_datasource_policy"

	"github.com/navikt/nada-backend/pkg/syncers/teamkatalogen"
	"github.com/navikt/nada-backend/pkg/syncers/teamprojectsupdater"

	"github.com/navikt/nada-backend/pkg/syncers"

	"github.com/navikt/nada-backend/pkg/service"
	"github.com/navikt/nada-backend/pkg/syncers/project_policy"

	"github.com/navikt/nada-backend/pkg/syncers/empty_stories"

	"github.com/navikt/nada-backend/pkg/syncers/metabase_access_remover"
	"github.com/navikt/nada-backend/pkg/syncers/metabase_collections"

	"github.com/navikt/nada-backend/pkg/sa"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/navikt/nada-backend/pkg/requestlogger"

	"github.com/go-chi/chi/v5"
	"github.com/navikt/nada-backend/pkg/bq"
	"github.com/navikt/nada-backend/pkg/cache"
	"github.com/navikt/nada-backend/pkg/cloudstorage"
	"github.com/navikt/nada-backend/pkg/nc"
	"github.com/navikt/nada-backend/pkg/service/core"
	apiclients "github.com/navikt/nada-backend/pkg/service/core/api"
	"github.com/navikt/nada-backend/pkg/service/core/handlers"
	"github.com/navikt/nada-backend/pkg/service/core/queue"
	"github.com/navikt/nada-backend/pkg/service/core/routes"
	"github.com/navikt/nada-backend/pkg/service/core/storage"
	"github.com/navikt/nada-backend/pkg/syncers/access_ensurer"
	"github.com/navikt/nada-backend/pkg/tk"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/rs/zerolog"

	"github.com/navikt/nada-backend/pkg/auth"
	"github.com/navikt/nada-backend/pkg/config/v2"
	"github.com/navikt/nada-backend/pkg/database"
	"github.com/prometheus/client_golang/prometheus"
	flag "github.com/spf13/pflag"
)

// nolint: gochecknoglobals
var configFilePath = flag.String("config", "config.yaml", "path to config file")

const (
	AccessEnsurerFrequency = 5 * time.Minute
	RunIntervalOneDay      = 86400
	RunIntervalOneHour     = 3600
	RunIntervalTenMinutes  = 600
	RunIntervalFiveMinutes = 300
	QueueBufferSize        = 100
	ClientTimeout          = 10 * time.Second
	ShutdownTimeout        = 5 * time.Second
	ReadHeaderTimeout      = 5 * time.Second
)

// nolint: cyclop,maintidx
func main() {
	flag.Parse()

	promErrs := prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "nada_backend",
		Name:      "errors_total",
		Help:      "Total number of errors",
	}, []string{"location"})

	collectors := append(datavarehus.Collectors(), artifactkeeper.Collectors()...)
	collectors = append(collectors, core.ArtifactRegistryCredentialCollectors()...)
	promregister := prom(promErrs, collectors...)

	loc, _ := time.LoadLocation("Europe/Oslo")

	zerolog.TimestampFunc = func() time.Time {
		return time.Now().UTC().In(loc)
	}

	zlog := zerolog.New(os.Stdout).With().Timestamp().Logger()

	exporter, err := promexp.New(promexp.WithRegisterer(promregister))
	if err != nil {
		zlog.Fatal().Err(err).Msg("creating prometheus exporter")
	}

	meterProvider := metric.NewMeterProvider(metric.WithReader(exporter))
	otel.SetMeterProvider(meterProvider)

	fileParts, err := config.ProcessConfigPath(*configFilePath)
	if err != nil {
		zlog.Fatal().Err(err).Msg("processing config path")
	}

	cfg, err := config.NewFileSystemLoader().Load(fileParts.FileName, fileParts.Path, "NADA", config.NewDefaultEnvBinder())
	if err != nil {
		zlog.Fatal().Err(err).Msg("loading config")
	}

	err = cfg.Validate()
	if err != nil {
		zlog.Fatal().Err(err).Msg("validating config")
	}

	level, err := zerolog.ParseLevel(cfg.LogLevel)
	if err != nil {
		level = zerolog.InfoLevel
	}

	zerolog.SetGlobalLevel(level)
	zlog = zlog.Level(level)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	defer cancel()

	repo, err := database.New(
		cfg.Postgres.ConnectionString(),
		cfg.Postgres.Configuration.MaxIdleConnections,
		cfg.Postgres.Configuration.MaxOpenConnections,
	)
	if err != nil {
		zlog.Fatal().Err(err).Msg("setting up database")
	}

	httpClient := &http.Client{
		Timeout: ClientTimeout,
	}

	tkFetcher := tk.New(cfg.TeamsCatalogue.APIURL, httpClient)
	ncFetcher := nc.New(cfg.NaisConsole.APIURL, cfg.NaisConsole.TokenPath, cfg.NaisClusterName, httpClient)

	billingClient := cloudbilling.NewClient()

	tkCacher := cache.New(time.Duration(cfg.TeamsCatalogue.CacheDurationSeconds)*time.Second, repo.GetDB(), zlog.With().Str("subsystem", "teamkatalog_cache").Logger())
	garCacher := cache.New(time.Duration(cfg.ArtifactRegistry.CacheDurationSeconds)*time.Second, repo.GetDB(), zlog.With().Str("subsystem", "gar_cache").Logger())
	machineCostCacher := cache.New(time.Duration(cfg.Workstation.MachineCostCacheDurationSeconds)*time.Second, repo.GetDB(), zlog.With().Str("subsystem", "machine_cost_cache").Logger())

	bqClient := bq.NewClient(cfg.BigQuery.Endpoint, cfg.BigQuery.EnableAuth, zlog.With().Str("subsystem", "bq_client").Logger())

	cloudStorageClient, err := cloudstorage.New(ctx, cfg.GCS.Endpoint, cfg.GCS.DisableAuth)
	if err != nil {
		zlog.Fatal().Err(err).Msg("setting up cloud storage")
	}

	saClient := sa.NewClient(cfg.ServiceAccount.EndpointOverride, cfg.ServiceAccount.DisableAuth)

	crmClient := cloudresourcemanager.NewClient(cfg.CloudResourceManager.EndpointOverride, cfg.CloudResourceManager.DisableAuth, &http.Client{Timeout: ClientTimeout})

	wsClient := workstations.New(
		cfg.Workstation.WorkstationsProject,
		cfg.Workstation.Location,
		cfg.Workstation.ClusterID,
		cfg.Workstation.EndpointOverride,
		cfg.Workstation.DisableAuth,
		&http.Client{Timeout: ClientTimeout},
	)

	swpClient := securewebproxy.New(cfg.SecureWebProxy.EndpointOverride, cfg.SecureWebProxy.DisableAuth)

	computeClient := computeengine.NewClient(cfg.SecureWebProxy.EndpointOverride, cfg.SecureWebProxy.DisableAuth)

	clClient := cloudlogging.NewClient(cfg.CloudLogging.EndpointOverride, cfg.CloudLogging.DisableAuth)

	arClient := artifactregistry.New(cfg.ArtifactRegistry.EndpointOverride, cfg.ArtifactRegistry.DisableAuth)
	var artifactKeeperClient artifactkeeper.Operations
	if cfg.ArtifactKeeper.Enabled {
		artifactKeeperClient, err = artifactkeeper.New(
			cfg.ArtifactKeeper.APIURL,
			cfg.ArtifactKeeper.ServiceAccountID,
			cfg.ArtifactKeeper.ServiceToken,
			&http.Client{Timeout: time.Duration(cfg.ArtifactKeeper.TimeoutSeconds) * time.Second},
		)
		if err != nil {
			zlog.Fatal().Err(err).Msg("setting up Artifact Keeper client")
		}
	}

	dvhClient := datavarehus.New(cfg.DVH.Host, cfg.DVH.ClientID, cfg.DVH.ClientSecret)
	go dvhClient.RunHealthChecker(ctx, zlog.With().Str("subsystem", "datavarehus_health").Logger())

	iamCredentialsClient := iamcredentials.New(cfg.IAMCredentials.EndpointOverride, cfg.IAMCredentials.DisableAuth)

	kmsClient := kms.NewClient("", false)

	workers := river.NewWorkers()
	riverConfig := worker.RiverConfig(&zlog, workers)

	stores := storage.NewStores(riverConfig, repo, cfg, zlog.With().Str("subsystem", "stores").Logger())
	apiClients := apiclients.NewClients(
		tkCacher,
		tkFetcher,
		ncFetcher,
		bqClient,
		cloudStorageClient,
		dvhClient,
		saClient,
		crmClient,
		wsClient,
		billingClient,
		machineCostCacher,
		swpClient,
		computeClient,
		clClient,
		garCacher,
		arClient,
		artifactKeeperClient,
		iamCredentialsClient,
		kmsClient,
		cfg,
		zlog.With().Str("subsystem", "api_clients").Logger(),
	)
	queues := queue.NewQueues(riverConfig, repo)

	services, err := core.NewServices(cfg, stores, apiClients, queues, zlog.With().Str("subsystem", "services").Logger())
	if err != nil {
		zlog.Fatal().Err(err).Msg("setting up services")
	}

	err = worker.WorkstationAddWorkers(riverConfig, services.WorkstationService, repo)
	if err != nil {
		zlog.Fatal().Err(err).Msg("adding workstation workers")
	}

	err = worker.MetabaseAddWorkers(riverConfig, services.MetaBaseService, repo)
	if err != nil {
		zlog.Fatal().Err(err).Msg("adding metabase workers")
	}

	riverWorker, err := worker.RiverClient(riverConfig, repo)
	if err != nil {
		zlog.Fatal().Err(err).Msg("creating river worker")
	}

	err = riverWorker.Start(ctx)
	if err != nil {
		zlog.Fatal().Err(err).Msg("starting river worker")
	}
	defer riverWorker.Stop(ctx)

	googleGroups, err := auth.NewGoogleGroups(
		ctx,
		cfg.GoogleGroups.CredentialsFile,
		cfg.GoogleGroups.ImpersonationSubject,
	)
	if err != nil {
		zlog.Fatal().Err(err).Msg("setting up google groups")
	}

	texas := auth.NewTexasClient(
		httpClient,
		cfg.Texas.Endpoints,
		zlog.With().Str("subsystem", "texas").Logger(),
	)

	azureGroups := auth.NewAzureGroups(
		http.DefaultClient,
		texas,
		zlog.With().Str("subsystem", "azure_groups").Logger(),
	)

	authenticatorMiddleware := auth.NewMiddleware(
		azureGroups,
		googleGroups,
		texas,
		cfg.Workstation.KnastADGroups,
		zlog.With().Str("subsystem", "auth").Logger(),
	).Handler

	endpoints := riverproui.NewEndpoints(riverWorker, nil)

	opts := &riverui.HandlerOpts{
		DevMode:                  false,
		Endpoints:                endpoints,
		JobListHideArgsByDefault: false,
		LiveFS:                   false,
		Logger:                   riverConfig.Logger,
		Prefix:                   "/river/",
	}

	riverHandler, err := riverui.NewHandler(opts)
	if err != nil {
		zlog.Fatal().Err(err).Msg("riverui.NewServer")
	}

	err = riverHandler.Start(ctx)
	if err != nil {
		zlog.Fatal().Err(err).Msg("riveruiServer.Start")
	}

	h := handlers.NewHandlers(
		services,
		cfg,
		riverHandler,
		zlog.With().Str("subsystem", "handlers").Logger(),
	)

	zlog.Info().Msgf("listening on %s:%s", cfg.Server.Address, cfg.Server.Port)

	router := chi.NewRouter()
	router.NotFound(func(w http.ResponseWriter, r *http.Request) {
		zlog.Warn().Str("method", r.Method).Str("path", r.URL.Path).Msg("not found")
		w.WriteHeader(http.StatusNotFound)
	})

	router.Use(middleware.RequestID)
	router.Use(requestlogger.Middleware(
		zlog.With().Str("subsystem", "requestlogger").Logger(),
		"/internal/metrics",
	))

	routes.Add(router,
		routes.NewInsightProductRoutes(routes.NewInsightProductEndpoints(zlog, h.InsightProductHandler), authenticatorMiddleware),
		routes.NewAccessRoutes(routes.NewAccessEndpoints(zlog, h.AccessHandler), authenticatorMiddleware),
		routes.NewBigQueryRoutes(routes.NewBigQueryEndpoints(zlog, h.BigQueryHandler)),
		routes.NewDataProductsRoutes(routes.NewDataProductsEndpoints(zlog, h.DataProductsHandler), authenticatorMiddleware),
		routes.NewJoinableViewsRoutes(routes.NewJoinableViewsEndpoints(zlog, h.JoinableViewsHandler), authenticatorMiddleware),
		routes.NewKeywordRoutes(routes.NewKeywordEndpoints(zlog, h.KeywordsHandler), authenticatorMiddleware),
		routes.NewMetabaseRoutes(routes.NewMetabaseEndpoints(zlog, h.MetabaseHandler), authenticatorMiddleware),
		routes.NewPollyRoutes(routes.NewPollyEndpoints(zlog, h.PollyHandler)),
		routes.NewProductAreaRoutes(routes.NewProductAreaEndpoints(zlog, h.ProductAreasHandler)),
		routes.NewSearchRoutes(routes.NewSearchEndpoints(zlog, h.SearchHandler)),
		routes.NewSlackRoutes(routes.NewSlackEndpoints(zlog, h.SlackHandler)),
		routes.NewStoryRoutes(routes.NewStoryEndpoints(zlog, h.StoryHandler), authenticatorMiddleware, h.StoryHandler.NadaTokenMiddleware),
		routes.NewTeamkatalogenRoutes(routes.NewTeamkatalogenEndpoints(zlog, h.TeamKatalogenHandler)),
		routes.NewTokensRoutes(routes.NewTokensEndpoints(zlog, h.TokenHandler), authenticatorMiddleware),
		routes.NewMetricsRoutes(routes.NewMetricsEndpoints(promregister)),
		routes.NewUserRoutes(routes.NewUserEndpoints(zlog, h.UserHandler), authenticatorMiddleware),
		routes.NewWorkstationsRoutes(routes.NewWorkstationsEndpoints(zlog, h.WorkstationsHandler), authenticatorMiddleware),
		routes.NewOnpremMappingRoutes(routes.NewOnpremMappingEndpoints(zlog, h.OnpremMappingHandler)),
		routes.NewGoogleLoginRoutes(cfg),
		routes.NewRiverRoutes(routes.NewRiverEndpoints(zlog, h.RiverHandler), authenticatorMiddleware),
		routes.NewMetabaseDashboardRouter(routes.NewMetabaseDashboardEndpoints(zlog, h.MetabaseDashboardsHandler), authenticatorMiddleware),
		routes.NewMetabaseDocumentRouter(routes.NewMetabaseDocumentEndpoints(zlog, h.MetabaseDocumentsHandler), authenticatorMiddleware),
	)

	err = routes.Print(router, os.Stdout)
	if err != nil {
		zlog.Fatal().Err(err).Msg("printing routes")
	}

	server := http.Server{
		Addr:              net.JoinHostPort(cfg.Server.Address, cfg.Server.Port),
		Handler:           router,
		ReadHeaderTimeout: ReadHeaderTimeout,
	}

	go workstation_signals.New(
		cfg.Workstation.WorkstationsProject,
		cfg.Workstation.StopSignalTopic,
		cfg.Workstation.StopSignalSubscription,
		cfg.Workstation.SignerServiceAccount,
		cfg.PodName,
		pubsub.New(cfg.PubSub.Location, cfg.PubSub.ApiEndpoint, cfg.PubSub.DisableAuth),
		apiClients.IAMCredentialsAPI,
		apiClients.DatavarehusAPI,
		zlog.With().Str("subsystem", "workstation_signals").Logger(),
	).Start(ctx)

	go syncers.New(
		RunIntervalOneDay,
		metabase_users.New(apiClients.MetaBaseAPI),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go syncers.New(
		RunIntervalOneDay,
		bigquery_datasource_missing.New(bqClient, stores.BigQueryStorage, services.MetaBaseService, stores.RestrictedMetaBaseStorage, stores.DataProductsStorage),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go syncers.New(
		RunIntervalTenMinutes,
		bigquery_sync_tables.New(
			services.BigQueryService,
		),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go syncers.New(
		RunIntervalOneHour,
		bigquery_datasource_policy.New(
			[]string{
				bq.BigQueryMetadataViewerRole.String(),
				bq.BigQueryDataViewerRole.String(),
			},
			stores.BigQueryStorage,
			bqClient,
		),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go syncers.New(
		RunIntervalOneHour,
		teamprojectsupdater.New(
			services.NaisConsoleService,
		),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go syncers.New(
		RunIntervalOneHour,
		teamkatalogen.New(
			apiClients.TeamKatalogenAPI,
			stores.ProductAreaStorage,
		),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go syncers.New(
		RunIntervalOneHour,
		project_policy.New(
			cfg.Metabase.GCPProject,
			[]string{service.NadaMetabaseRole(cfg.Metabase.GCPProject)},
			crmClient,
		),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go syncers.New(
		RunIntervalOneHour,
		empty_stories.New(
			cfg.KeepEmptyStoriesForDays,
			stores.StoryStorage,
			apiClients.CloudStorageAPI,
			cfg.GCS.StoryBucketName,
		),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go syncers.New(
		RunIntervalOneHour,
		metabase_collections.New(
			cfg.Server.Hostname,
			apiClients.MetaBaseAPI,
			stores.RestrictedMetaBaseStorage,
			stores.DataProductsStorage,
		),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go syncers.New(
		RunIntervalOneHour,
		metabase_access_remover.New(
			apiClients.MetaBaseAPI,
			stores.RestrictedMetaBaseStorage,
			stores.AccessStorage,
		),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go syncers.New(
		RunIntervalFiveMinutes,
		gar_cacher.New(
			cfg.Workstation.ArtifactRepositoryProject,
			cfg.Workstation.Location,
			cfg.Workstation.ArtifactRepositoryName,
			apiClients.ArtifactRegistryAPI,
			garCacher,
		),
		zlog,
		syncers.DefaultOptions()...,
	).Run(ctx)

	go access_ensurer.NewEnsurer(
		googleGroups,
		cfg.BigQuery.CentralGCPProject,
		promErrs,
		stores.AccessStorage,
		services.MetaBaseService,
		stores.DataProductsStorage,
		stores.BigQueryStorage,
		apiClients.BigQueryAPI,
		services.BigQueryService,
		services.JoinableViewService,
		zlog.With().Str("subsystem", "accessensurer").Logger(),
	).Run(ctx, AccessEnsurerFrequency)

	go func() {
		if err := server.ListenAndServe(); err != nil {
			zlog.Fatal().Err(err).Msg("ListenAndServe")
		}
	}()
	<-ctx.Done()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		zlog.Warn().Err(err).Msg("Shutdown error")
	}
}

func prom(promErrs prometheus.Collector, cols ...prometheus.Collector) *prometheus.Registry {
	r := prometheus.NewRegistry()
	r.MustRegister(promErrs)
	r.MustRegister(collectors.NewGoCollector())
	r.MustRegister(cols...)

	return r
}
