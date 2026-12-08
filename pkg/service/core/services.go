package core

import (
	"time"

	"github.com/navikt/nada-backend/pkg/config/v2"
	"github.com/navikt/nada-backend/pkg/service"
	"github.com/navikt/nada-backend/pkg/service/core/api"
	"github.com/navikt/nada-backend/pkg/service/core/queue"
	"github.com/navikt/nada-backend/pkg/service/core/storage"
	"github.com/rs/zerolog"
)

type Services struct {
	AccessService             service.AccessService
	BigQueryService           service.BigQueryService
	DataProductService        service.DataProductsService
	InsightProductService     service.InsightProductService
	JoinableViewService       service.JoinableViewsService
	KeyWordService            service.KeywordsService
	MetaBaseService           service.MetabaseService
	PollyService              service.PollyService
	ProductAreaService        service.ProductAreaService
	SearchService             service.SearchService
	SlackService              service.SlackService
	StoryService              service.StoryService
	TeamKatalogenService      service.TeamKatalogenService
	TokenService              service.TokenService
	UserService               service.UserService
	NaisConsoleService        service.NaisConsoleService
	WorkstationService        service.WorkstationsService
	ComputeService            service.ComputeService
	OnpremMappingService      service.OnpremMappingService
	MetabaseDashboardsService service.MetabaseDashboardsService
	MetabaseDocumentsService  service.MetabaseDocumentsService
}

func NewServices(
	cfg config.Config,
	stores *storage.Stores,
	clients *api.Clients,
	queues *queue.Queues,
	log zerolog.Logger,
) (*Services, error) {
	// FIXME: not sure about this..
	mbSa, mbSaEmail, err := cfg.Metabase.LoadFromCredentialsPath()
	if err != nil {
		return nil, err
	}

	metabaseService := NewMetabaseService(
		cfg.Server.Hostname,
		cfg.Metabase.GCPProject,
		cfg.Metabase.KMS.Location,
		cfg.Metabase.KMS.Keyring,
		cfg.Metabase.KMS.KeyName,
		mbSa,
		mbSaEmail,
		cfg.AllUsersGroup,
		cfg.AllUsersEmail,
		queues.MetabaseQueue,
		clients.KMSAPI,
		clients.MetaBaseAPI,
		clients.BigQueryAPI,
		clients.ServiceAccountAPI,
		clients.CloudResourceManagerAPI,
		stores.OpenMetabaseStorage,
		stores.RestrictedMetaBaseStorage,
		stores.BigQueryStorage,
		stores.DataProductsStorage,
		stores.AccessStorage,
		log.With().Str("service", "metabase").Logger(),
	)
	var artifactCredentialService service.ArtifactRegistryCredentialService = service.DisabledArtifactRegistryCredentialService{}
	if cfg.ArtifactKeeper.Enabled {
		artifactCredentialService = NewArtifactRegistryCredentialService(
			true,
			cfg.ArtifactKeeper.RepositoryIDs,
			time.Duration(cfg.ArtifactKeeper.TotalTimeoutSeconds)*time.Second,
			clients.ArtifactKeeperAPI,
		)
	}

	dataproductService := NewDataProductsService(
		stores.DataProductsStorage,
		stores.BigQueryStorage,
		clients.BigQueryAPI,
		stores.NaisConsoleStorage,
		metabaseService,
		cfg.AllUsersGroup,
		cfg.Metabase.GCPProject,
	)

	accessService := NewAccessService(
		cfg.Server.Hostname,
		cfg.AllUsersEmail,
		clients.SlackAPI,
		stores.PollyStorage,
		stores.AccessStorage,
		stores.DataProductsStorage,
		stores.BigQueryStorage,
		stores.JoinableViewsStorage,
		clients.BigQueryAPI,
		dataproductService,
		metabaseService,
	)
	dataproductService.SetAccessService(accessService)

	return &Services{
		AccessService: accessService,
		BigQueryService: NewBigQueryService(
			stores.BigQueryStorage,
			clients.BigQueryAPI,
			stores.DataProductsStorage,
		),
		DataProductService: dataproductService,
		InsightProductService: NewInsightProductService(
			stores.InsightProductStorage,
		),
		JoinableViewService: NewJoinableViewsService(
			stores.JoinableViewsStorage,
			stores.AccessStorage,
			stores.DataProductsStorage,
			clients.BigQueryAPI,
			stores.BigQueryStorage,
		),
		KeyWordService: NewKeywordsService(
			stores.KeyWordStorage,
			cfg.KeywordsAdminGroup,
		),
		MetaBaseService: metabaseService,
		MetabaseDashboardsService: NewMetabaseDashboardsService(
			stores.MetabaseDashboardStorage,
			clients.MetaBaseAPI,
			cfg.Metabase.Host,
		),
		MetabaseDocumentsService: NewMetabaseDocumentsService(
			stores.MetabaseDocumentStorage,
			clients.MetaBaseAPI,
			cfg.Metabase.Host,
		),
		PollyService: NewPollyService(
			stores.PollyStorage,
			clients.PollyAPI,
		),
		ProductAreaService: NewProductAreaService(
			stores.ProductAreaStorage,
			stores.DataProductsStorage,
			stores.InsightProductStorage,
			stores.StoryStorage,
		),
		SearchService: NewSearchService(
			stores.SearchStorage,
			stores.StoryStorage,
			stores.DataProductsStorage,
		),
		SlackService: NewSlackService(
			clients.SlackAPI,
		),
		StoryService: NewStoryService(
			stores.StoryStorage,
			clients.TeamKatalogenAPI,
			clients.CloudStorageAPI,
			cfg.StoryCreateIgnoreMissingTeam,
			cfg.GCS.StoryBucketName,
			log,
		),
		TeamKatalogenService: NewTeamKatalogenService(
			clients.TeamKatalogenAPI,
		),
		TokenService: NewTokenService(
			stores.TokenStorage,
		),
		UserService: NewUserService(
			stores.AccessStorage,
			stores.PollyStorage,
			stores.TokenStorage,
			stores.StoryStorage,
			stores.DataProductsStorage,
			stores.InsightProductStorage,
			stores.NaisConsoleStorage,
			stores.MetabaseDashboardStorage,
			stores.MetabaseDocumentStorage,
			log,
			cfg.Metabase.Host,
		),
		NaisConsoleService: NewNaisConsoleService(
			stores.NaisConsoleStorage,
			clients.NaisConsoleAPI,
		),
		WorkstationService: NewWorkstationService(
			cfg.Workstation.WorkstationsProject,
			cfg.Workstation.ServiceAccountsProject,
			cfg.Workstation.Location,
			cfg.Workstation.TLSSecureWebProxyPolicy,
			cfg.Workstation.FirewallPolicyName,
			cfg.Workstation.LoggingBucket,
			cfg.Workstation.LoggingView,
			cfg.Workstation.AdministratorServiceAccount,
			cfg.Workstation.ArtifactRepositoryName,
			cfg.Workstation.ArtifactRepositoryProject,
			cfg.Workstation.SignerServiceAccount,
			cfg.PodName,
			clients.ServiceAccountAPI,
			clients.CloudResourceManagerAPI,
			clients.SecureWebProxyAPI,
			clients.WorkstationsAPI,
			stores.WorkstationsStorage,
			clients.ComputeAPI,
			clients.CloudLoggingAPI,
			stores.WorkstationsQueue,
			clients.ArtifactRegistryAPIWithCache,
			clients.DatavarehusAPI,
			clients.IAMCredentialsAPI,
			clients.CloudBillingAPI,
			clients.DatavarehusAPI,
			artifactCredentialService,
			log,
		),
		ComputeService: NewComputeService(
			cfg.Workstation.WorkstationsProject,
			cfg.Workstation.Location,
			cfg.Workstation.FirewallPolicyName,
			clients.ComputeAPI,
		),
		OnpremMappingService: NewOnpremMappingService(
			cfg.OnpremMapping.Bucket,
			cfg.OnpremMapping.MappingFile,
			clients.CloudStorageAPI,
			clients.DatavarehusAPI,
			log.With().Str("service", "onprem-mapping").Logger(),
		),
		// MetabaseDashboardsService: NewMetabaseDashboardsService(stores, metabaseAPI service.MetabaseAPI, host string),
	}, nil
}
