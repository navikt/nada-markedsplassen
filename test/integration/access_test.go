package integration

import (
	"context"
	"fmt"
	gohttp "net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/navikt/nada-backend/pkg/kms"
	"github.com/navikt/nada-backend/pkg/kms/emulator"
	river2 "github.com/navikt/nada-backend/pkg/service/core/queue/river"
	"github.com/navikt/nada-backend/pkg/worker"
	"github.com/riverqueue/river"

	crm "github.com/navikt/nada-backend/pkg/cloudresourcemanager"
	crmEmulator "github.com/navikt/nada-backend/pkg/cloudresourcemanager/emulator"
	"google.golang.org/api/cloudresourcemanager/v1"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/navikt/nada-backend/pkg/config/v2"
	"github.com/navikt/nada-backend/pkg/sa"
	serviceAccountEmulator "github.com/navikt/nada-backend/pkg/sa/emulator"
	"github.com/navikt/nada-backend/pkg/service"
	"github.com/navikt/nada-backend/pkg/service/core/api/static"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/navikt/nada-backend/pkg/bq"
	bigQueryEmulator "github.com/navikt/nada-backend/pkg/bq/emulator"
	"github.com/navikt/nada-backend/pkg/database"
	"github.com/navikt/nada-backend/pkg/service/core"
	"github.com/navikt/nada-backend/pkg/service/core/api/gcp"
	"github.com/navikt/nada-backend/pkg/service/core/api/http"
	"github.com/navikt/nada-backend/pkg/service/core/handlers"
	"github.com/navikt/nada-backend/pkg/service/core/routes"
	"github.com/navikt/nada-backend/pkg/service/core/storage"
	"github.com/rs/zerolog"
)

// nolint: tparallel,maintidx,goconst
func TestAccess(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	const serviceaccountName = "my-sa@project-id.iam.gserviceaccount.com"

	ctx, cancel := context.WithDeadline(ctx, time.Now().Add(20*time.Minute))
	defer cancel()

	log := zerolog.New(zerolog.NewConsoleWriter())
	log.Level(zerolog.DebugLevel)

	c := NewContainers(t, log)
	defer c.Cleanup()

	pgCfg := c.RunPostgres(NewPostgresConfig())

	repo, err := database.New(
		pgCfg.ConnectionURL(),
		10,
		10,
	)
	assert.NoError(t, err)

	mbCfg := c.RunMetabase(NewMetabaseConfig(), "../../.metabase_version")

	fuelBqSchema := NewDatasetBiofuelConsumptionRatesSchema()

	bqe := bigQueryEmulator.New(log)
	bqe.WithProject(Project, fuelBqSchema...)
	bqe.EnableMock(false, log, bigQueryEmulator.NewPolicyMock(log).Mocks()...)

	bqHTTPPort := strconv.Itoa(GetFreePort(t))
	bqHTTPAddr := fmt.Sprintf("127.0.0.1:%s", bqHTTPPort)
	if len(os.Getenv("CI")) > 0 {
		bqHTTPAddr = fmt.Sprintf("0.0.0.0:%s", bqHTTPPort)
	}
	bqGRPCAddr := fmt.Sprintf("127.0.0.1:%s", strconv.Itoa(GetFreePort(t)))

	go func() {
		_ = bqe.Serve(ctx, bqHTTPAddr, bqGRPCAddr)
	}()
	bqClient := bq.NewClient("http://"+bqHTTPAddr, false, log)

	saEmulator := serviceAccountEmulator.New(log)
	saURL := saEmulator.Run()
	saClient := sa.NewClient(saURL, true)

	crmEmulator := crmEmulator.New(log)
	crmEmulator.SetPolicy(Project, &cloudresourcemanager.Policy{
		Bindings: []*cloudresourcemanager.Binding{
			{
				Role:    "roles/owner",
				Members: []string{fmt.Sprintf("user:%s", UserOne.Email)},
			},
		},
	})
	crmURL := crmEmulator.Run()
	crmClient := crm.NewClient(crmURL, true, nil)
	config.AllUsersGroup = "group:" + GroupEmailAllUsers

	stores := storage.NewStores(
		nil,
		repo,
		config.Config{},
		log,
	)

	zlog := zerolog.New(os.Stdout)
	datasetOwnerRouter := TestRouter(zlog)
	accessRequesterRouter := TestRouter(zlog)

	bigQueryContainerHostPort := "http://host.docker.internal:" + bqHTTPPort
	if len(os.Getenv("CI")) > 0 {
		bigQueryContainerHostPort = "http://172.17.0.1:" + bqHTTPPort
	}

	kmsEmulator := emulator.New(log)
	kmsEmulator.AddSymmetricKey(MetabaseProject, Location, Keyring, MetabaseKeyName, []byte("7b483b28d6e67cfd3b9b5813a286c763"))
	kmsURL := kmsEmulator.Run()

	kmsClient := kms.NewClient(kmsURL, true)

	crmapi := gcp.NewCloudResourceManagerAPI(crmClient)
	saapi := gcp.NewServiceAccountAPI(saClient)
	bqapi := gcp.NewBigQueryAPI(Project, Location, PseudoDataSet, bqClient)
	kmsapi := gcp.NewKMSAPI(kmsClient)

	// FIXME: should we just add /api to the connectionurl returned
	mbapi := http.NewMetabaseHTTP(
		mbCfg.ConnectionURL()+"/api",
		mbCfg.Email,
		mbCfg.Password,
		// We want metabase to connect with the big query emulator
		// running on the host
		bigQueryContainerHostPort,
		true,
		false,
		log,
	)

	workers := river.NewWorkers()
	riverConfig := worker.RiverConfig(&zlog, workers)
	riverConfig.PeriodicJobs = []*river.PeriodicJob{}
	mbqueue := river2.NewMetabaseQueue(repo, riverConfig)

	const testFrontendURL = "https://marketplace.example.com"
	mbService := core.NewMetabaseService(
		testFrontendURL,
		Project,
		Location,
		Keyring,
		MetabaseKeyName,
		fakeMetabaseSA,
		"nada-metabase@test.iam.gserviceaccount.com",
		"group:"+GroupEmailAllUsers,
		GroupEmailAllUsers,
		mbqueue,
		kmsapi,
		mbapi,
		bqapi,
		saapi,
		crmapi,
		stores.OpenMetabaseStorage,
		stores.RestrictedMetaBaseStorage,
		stores.BigQueryStorage,
		stores.DataProductsStorage,
		stores.AccessStorage,
		zlog,
	)

	err = worker.MetabaseAddWorkers(riverConfig, mbService, repo)
	assert.NoError(t, err)

	err = stores.NaisConsoleStorage.UpdateAllTeamProjects(ctx, []*service.NaisTeamMapping{
		{
			Slug:       NaisTeamNada,
			GroupEmail: GroupEmailNada,
			ProjectID:  Project,
		},
	})
	assert.NoError(t, err)

	dataproductService := core.NewDataProductsService(
		stores.DataProductsStorage,
		stores.BigQueryStorage,
		bqapi,
		stores.NaisConsoleStorage,
		mbService,
		GroupEmailAllUsers,
		Project,
	)

	userService := core.NewUserService(
		stores.AccessStorage,
		stores.PollyStorage,
		stores.TokenStorage,
		stores.StoryStorage,
		stores.DataProductsStorage,
		stores.InsightProductStorage,
		stores.NaisConsoleStorage,
		stores.MetabaseDashboardStorage,
		stores.MetabaseDocumentStorage,
		zlog,
		mbCfg.PublicHost,
	)

	StorageCreateProductAreasAndTeams(t, stores.ProductAreaStorage)
	fuel, err := dataproductService.CreateDataproduct(ctx, UserOne, NewDataProductBiofuelProduction(GroupEmailNada, TeamSeagrassID))
	assert.NoError(t, err)

	fuelData, err := dataproductService.CreateDataset(ctx, UserOne, NewDatasetBiofuelConsumptionRates(fuel.ID))
	assert.NoError(t, err)

	{
		h := handlers.NewUserHandler(userService)
		e := routes.NewUserEndpoints(zlog, h)
		fAccessRequesterRoutes := routes.NewUserRoutes(e, InjectUser(UserTwo))
		fAccessRequesterRoutes(accessRequesterRouter)
	}

	{
		h := handlers.NewDataProductsHandler(dataproductService)
		e := routes.NewDataProductsEndpoints(zlog, h)
		fDatasetOwnerRoutes := routes.NewDataProductsRoutes(e, InjectUser(UserOne))
		fAccessRequesterRoutes := routes.NewDataProductsRoutes(e, InjectUser(UserTwo))

		fDatasetOwnerRoutes(datasetOwnerRouter)
		fAccessRequesterRoutes(accessRequesterRouter)
	}

	{
		h := handlers.NewMetabaseHandler(mbService)
		e := routes.NewMetabaseEndpoints(zlog, h)
		fDatasetOwnerRoutes := routes.NewMetabaseRoutes(e, InjectUser(UserOne))

		fDatasetOwnerRoutes(datasetOwnerRouter)
	}

	{
		slack := static.NewSlackAPI(log)
		s := core.NewAccessService(
			"https://data.nav.no",
			GroupEmailAllUsers,
			slack,
			stores.PollyStorage,
			stores.AccessStorage,
			stores.DataProductsStorage,
			stores.BigQueryStorage,
			stores.JoinableViewsStorage,
			bqapi,
			dataproductService,
			mbService,
		)
		h := handlers.NewAccessHandler(s, Project)
		e := routes.NewAccessEndpoints(zlog, h)
		fDatasetOwnerRoutes := routes.NewAccessRoutes(e, InjectUser(UserOne))
		fAccessRequesterRoutes := routes.NewAccessRoutes(e, InjectUser(UserTwo))

		fDatasetOwnerRoutes(datasetOwnerRouter)
		fAccessRequesterRoutes(accessRequesterRouter)
	}

	datasetOwnerServer := httptest.NewServer(datasetOwnerRouter)
	defer datasetOwnerServer.Close()

	accessRequesterServer := httptest.NewServer(accessRequesterRouter)
	defer accessRequesterServer.Close()

	t.Run("Create dataset access request", func(t *testing.T) {
		NewTester(t, accessRequesterServer).
			Post(ctx, service.NewAccessRequestDTO{
				DatasetID:   fuelData.ID,
				Expires:     nil,
				Subject:     UserTwo.Email,
				Owner:       UserTwo.Email,
				SubjectType: service.SubjectTypeUser,
				Platform:    service.AccessPlatformBigQuery,
			}, "/api/accessRequests/new").
			HasStatusCode(gohttp.StatusNoContent)

		expect := &service.AccessRequestsWrapper{
			AccessRequests: []service.AccessRequest{
				{
					DatasetID:   fuelData.ID,
					Subject:     UserTwoEmail,
					SubjectType: service.SubjectTypeUser,
					Owner:       UserTwoEmail,
					Status:      service.AccessRequestStatusPending,
					Polly:       &service.Polly{},
					Platform:    service.AccessPlatformBigQuery,
				},
			},
		}
		got := &service.AccessRequestsWrapper{}

		NewTester(t, datasetOwnerServer).Get(ctx, "/api/accessRequests", "datasetId", fuelData.ID.String()).
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		require.Len(t, got.AccessRequests, 1)
		diff := cmp.Diff(expect.AccessRequests[0], got.AccessRequests[0], cmpopts.IgnoreFields(service.AccessRequest{}, "ID", "Created"))
		assert.Empty(t, diff)
	})

	existingAR := &service.AccessRequest{}

	t.Run("Approve dataset access request", func(t *testing.T) {
		existingARs := &service.AccessRequestsWrapper{}
		NewTester(t, datasetOwnerServer).Get(ctx, "/api/accessRequests", "datasetId", fuelData.ID.String()).
			HasStatusCode(gohttp.StatusOK).
			Value(existingARs)

		existingAR = &existingARs.AccessRequests[0]

		NewTester(t, datasetOwnerServer).Post(ctx, nil, fmt.Sprintf("/api/accessRequests/process/%v", existingAR.ID), "action", "approve").
			HasStatusCode(gohttp.StatusNoContent)

		subject := "user:" + UserTwo.Email
		access := service.DatasetAccess{
			Subject: subject,
			Active: []*service.Access{
				{
					DatasetID:     existingAR.DatasetID,
					Subject:       subject,
					Owner:         UserTwo.Email,
					Granter:       UserOne.Email,
					AccessRequest: existingAR,
					Platform:      service.AccessPlatformBigQuery,
				},
			},
			Revoked: []*service.Access{},
		}
		expect := &service.DatasetWithAccess{
			Access: []*service.DatasetAccess{
				&access,
			},
		}

		got := &service.DatasetWithAccess{}
		NewTester(t, datasetOwnerServer).Get(ctx, fmt.Sprintf("/api/datasets/%v", existingAR.DatasetID)).
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		require.Len(t, got.Access, 1)
		diff := cmp.Diff(expect.Access[0], got.Access[0], cmpopts.IgnoreFields(service.Access{}, "ID", "Created", "AccessRequest"))
		assert.Empty(t, diff)
	})

	t.Run("Delete dataset access request", func(t *testing.T) {
		got := &service.UserInfo{}
		NewTester(t, accessRequesterServer).Get(ctx, "/api/userData").
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		require.Len(t, got.AccessRequests, 1)

		NewTester(t, accessRequesterServer).Delete(ctx, fmt.Sprintf("/api/accessRequests/%v", existingAR.ID)).
			HasStatusCode(gohttp.StatusNoContent)

		NewTester(t, accessRequesterServer).Get(ctx, "/api/userData").
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		require.Empty(t, got.AccessRequests)
	})

	t.Run("Deny dataset access request", func(t *testing.T) {
		denyReason := "you must provide a purpose for access to this dataset"
		NewTester(t, accessRequesterServer).
			Post(ctx, service.NewAccessRequestDTO{
				DatasetID:   fuelData.ID,
				Expires:     nil,
				Subject:     UserTwo.Email,
				Owner:       UserTwo.Email,
				SubjectType: service.SubjectTypeUser,
				Platform:    service.AccessPlatformBigQuery,
			}, "/api/accessRequests/new").
			HasStatusCode(gohttp.StatusNoContent)

		existingARs := &service.AccessRequestsWrapper{}
		NewTester(t, datasetOwnerServer).Get(ctx, "/api/accessRequests", "datasetId", fuelData.ID.String()).
			HasStatusCode(gohttp.StatusOK).
			Value(existingARs)

		ar := existingARs.AccessRequests[0]

		NewTester(t, datasetOwnerServer).Post(ctx, nil, fmt.Sprintf("/api/accessRequests/process/%v", ar.ID), "action", "deny", "reason", url.QueryEscape(denyReason)).
			HasStatusCode(gohttp.StatusNoContent)

		expect := &service.UserInfo{
			AccessRequests: []service.AccessRequest{
				{
					ID:          ar.ID,
					DatasetID:   ar.DatasetID,
					Granter:     strToStrPtr(UserOne.Email),
					Owner:       UserTwo.Email,
					Subject:     UserTwo.Email,
					SubjectType: service.SubjectTypeUser,
					Status:      service.AccessRequestStatusDenied,
					Reason:      &denyReason,
					Polly:       nil,
					Platform:    service.AccessPlatformBigQuery,
				},
			},
		}

		got := &service.UserInfo{}
		NewTester(t, accessRequesterServer).Get(ctx, "/api/userData").
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		require.Len(t, got.AccessRequests, 1)
		diff := cmp.Diff(expect.AccessRequests[0], got.AccessRequests[0], cmpopts.IgnoreFields(service.AccessRequest{}, "Created", "Closed"))
		assert.Empty(t, diff)

		NewTester(t, accessRequesterServer).Delete(ctx, fmt.Sprintf("/api/accessRequests/%v", ar.ID)).
			HasStatusCode(gohttp.StatusNoContent)

		NewTester(t, accessRequesterServer).Get(ctx, "/api/userData").
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		require.Empty(t, got.AccessRequests)
	})

	t.Run("Grant dataset access request for service account", func(t *testing.T) {
		NewTester(t, accessRequesterServer).
			Post(ctx, service.NewAccessRequestDTO{
				DatasetID:   fuelData.ID,
				Expires:     nil,
				Subject:     serviceaccountName,
				SubjectType: service.SubjectTypeServiceAccount,
				Owner:       UserTwoEmail,
				Platform:    service.AccessPlatformBigQuery,
			}, "/api/accessRequests/new").
			HasStatusCode(gohttp.StatusNoContent)

		existingARs := &service.AccessRequestsWrapper{}
		NewTester(t, datasetOwnerServer).Get(ctx, "/api/accessRequests", "datasetId", fuelData.ID.String()).
			HasStatusCode(gohttp.StatusOK).
			Value(existingARs)

		ar := existingARs.AccessRequests[0]

		NewTester(t, datasetOwnerServer).Post(ctx, nil, fmt.Sprintf("/api/accessRequests/process/%v", ar.ID), "action", "approve").
			HasStatusCode(gohttp.StatusNoContent)

		expect := &service.UserInfo{
			AccessRequests: []service.AccessRequest{
				{
					ID:          ar.ID,
					DatasetID:   ar.DatasetID,
					Granter:     strToStrPtr(UserOne.Email),
					Owner:       UserTwoEmail,
					Subject:     serviceaccountName,
					SubjectType: service.SubjectTypeServiceAccount,
					Status:      service.AccessRequestStatusApproved,
					Polly:       nil,
					Platform:    service.AccessPlatformBigQuery,
				},
			},
		}

		got := &service.UserInfo{}
		NewTester(t, accessRequesterServer).Get(ctx, "/api/userData").
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		require.Len(t, got.AccessRequests, 1)
		diff := cmp.Diff(expect.AccessRequests[0], got.AccessRequests[0], cmpopts.IgnoreFields(service.AccessRequest{}, "Created", "Closed"))
		assert.Empty(t, diff)

		accesses := &service.UserAccesses{}
		NewTester(t, accessRequesterServer).Get(ctx, "/api/accesses/user").
			HasStatusCode(gohttp.StatusOK).
			Value(accesses)

		require.Len(t, accesses.ServiceAccounts, 1)
		saAccess := accesses.ServiceAccounts[subjectTypeSA(serviceaccountName)][0]
		require.Equal(t, saAccess.DataproductID, fuelData.DataproductID)
		require.Equal(t, saAccess.Datasets[0].DatasetID, fuelData.ID)
		require.Equal(t, saAccess.Datasets[0].Accesses[0].Subject, subjectTypeSA(serviceaccountName))
	})

	t.Run("Verify only relevant accesses are returned from dataset api", func(t *testing.T) {
		NewTester(t, datasetOwnerServer).
			Post(ctx, service.GrantAccessData{
				DatasetID:   fuelData.ID,
				Expires:     nil,
				Subject:     UserOneEmail,
				Owner:       UserOneEmail,
				SubjectType: "user",
			}, "/api/accesses/bigquery/grant").
			HasStatusCode(gohttp.StatusNoContent)

		expected := []*service.DatasetAccess{
			{
				Subject: "serviceAccount:" + serviceaccountName,
				Active: []*service.Access{
					{
						Subject:   "serviceAccount:" + serviceaccountName,
						Owner:     UserTwoEmail,
						Granter:   UserOneEmail,
						DatasetID: fuelData.ID,
						Platform:  service.AccessPlatformBigQuery,
					},
				},
				Revoked: []*service.Access{},
			}, {
				Subject: "user:" + UserTwoEmail,
				Active: []*service.Access{
					{
						Subject:   "user:" + UserTwoEmail,
						Owner:     UserTwoEmail,
						Granter:   UserOneEmail,
						DatasetID: fuelData.ID,
						Platform:  service.AccessPlatformBigQuery,
					},
				},
				Revoked: []*service.Access{},
			},
		}
		got := &service.DatasetWithAccess{}
		NewTester(t, accessRequesterServer).Get(ctx, fmt.Sprintf("/api/datasets/%v", fuelData.ID)).
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		require.Len(t, got.Access, 2)
		diff := cmp.Diff(expected, got.Access, cmpopts.IgnoreFields(service.Access{}, "ID", "Created", "Expires", "Revoked", "AccessRequest"))
		assert.Empty(t, diff)

		expected = []*service.DatasetAccess{
			{
				Subject: "serviceAccount:" + serviceaccountName,
				Active: []*service.Access{
					{
						Subject:   "serviceAccount:" + serviceaccountName,
						Owner:     UserTwoEmail,
						Granter:   UserOneEmail,
						DatasetID: fuelData.ID,
						Platform:  service.AccessPlatformBigQuery,
					},
				},
				Revoked: []*service.Access{},
			}, {
				Subject: "user:" + UserOneEmail,
				Active: []*service.Access{
					{
						Subject:   "user:" + UserOneEmail,
						Owner:     UserOneEmail,
						Granter:   UserOneEmail,
						DatasetID: fuelData.ID,
						Platform:  service.AccessPlatformBigQuery,
					},
				},
				Revoked: []*service.Access{},
			}, {
				Subject: "user:" + UserTwoEmail,
				Active: []*service.Access{
					{
						Subject:   "user:" + UserTwoEmail,
						Owner:     UserTwoEmail,
						Granter:   UserOneEmail,
						DatasetID: fuelData.ID,
						Platform:  service.AccessPlatformBigQuery,
					},
				},
				Revoked: []*service.Access{},
			},
		}

		NewTester(t, datasetOwnerServer).Get(ctx, fmt.Sprintf("/api/datasets/%v", fuelData.ID)).
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		require.Len(t, got.Access, 3)
		diff = cmp.Diff(expected, got.Access, cmpopts.IgnoreFields(service.Access{}, "ID", "Created", "Expires", "Revoked", "AccessRequest"))
		assert.Empty(t, diff)
	})
	t.Run("Revoke access grants as dataproduct owner", func(t *testing.T) {
		got := &service.UserAccesses{}
		NewTester(t, accessRequesterServer).Get(ctx, "/api/accesses/user").
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		saAccesses := got.ServiceAccounts["serviceAccount:"+serviceaccountName]
		require.Len(t, saAccesses, 1)
		require.NotNil(t, saAccesses[0].DataproductID)
		accessID := saAccesses[0].Datasets[0].Accesses[0].ID

		NewTester(t, datasetOwnerServer).
			Post(ctx, nil, fmt.Sprintf("/api/accesses/bigquery/revoke?accessId=%s", accessID)).
			HasStatusCode(gohttp.StatusNoContent)

		personalAccesses := got.Personal
		require.Len(t, personalAccesses, 1)
		require.NotNil(t, personalAccesses[0].DataproductID)
		accessID = personalAccesses[0].Datasets[0].Accesses[0].ID

		NewTester(t, datasetOwnerServer).
			Post(ctx, nil, fmt.Sprintf("/api/accesses/bigquery/revoke?accessId=%s", accessID)).
			HasStatusCode(gohttp.StatusNoContent)

		got = &service.UserAccesses{}
		NewTester(t, accessRequesterServer).Get(ctx, "/api/accesses/user").
			HasStatusCode(gohttp.StatusOK).
			Value(got)

		require.Len(t, got.ServiceAccounts, 0)
		require.Len(t, got.Personal, 0)
	})

	t.Run("Verify users can only revoke grants where they are access owners", func(t *testing.T) {
		userAccesses := &service.UserAccesses{}
		NewTester(t, accessRequesterServer).Get(ctx, "/api/accesses/user").
			HasStatusCode(gohttp.StatusOK).
			Value(userAccesses)

		require.Len(t, userAccesses.ServiceAccounts, 0)
		require.Len(t, userAccesses.Personal, 0)

		NewTester(t, datasetOwnerServer).
			Post(ctx, service.GrantAccessData{
				DatasetID:   fuelData.ID,
				Subject:     GroupEmailAllUsers,
				SubjectType: service.SubjectTypeGroup,
				Owner:       UserOneEmail,
			}, "/api/accesses/bigquery/grant").
			HasStatusCode(gohttp.StatusNoContent)

		NewTester(t, datasetOwnerServer).
			Post(ctx, service.GrantAccessData{
				DatasetID:   fuelData.ID,
				Subject:     serviceaccountName,
				SubjectType: service.SubjectTypeServiceAccount,
				Owner:       UserTwoEmail,
			}, "/api/accesses/bigquery/grant").
			HasStatusCode(gohttp.StatusNoContent)

		var allUsersAccess []service.UserAccessDataproduct
		NewTester(t, accessRequesterServer).Get(ctx, "/api/accesses/allUsers").
			HasStatusCode(gohttp.StatusOK).
			Value(&allUsersAccess)

		NewTester(t, accessRequesterServer).Get(ctx, "/api/accesses/user").
			HasStatusCode(gohttp.StatusOK).
			Value(userAccesses)

		require.Len(t, allUsersAccess, 1)
		assert.Equal(t, subjectTypeGroup(GroupEmailAllUsers), allUsersAccess[0].Datasets[0].Accesses[0].Subject)
		allUsersAccessID := allUsersAccess[0].Datasets[0].Accesses[0].ID

		saAccess := userAccesses.ServiceAccounts[subjectTypeSA(serviceaccountName)]
		require.Len(t, saAccess, 1)
		assert.Equal(t, subjectTypeSA(serviceaccountName), saAccess[0].Datasets[0].Accesses[0].Subject)
		serviceAccountGrantedAccessID := saAccess[0].Datasets[0].Accesses[0].ID

		NewTester(t, accessRequesterServer).
			Post(ctx, nil, fmt.Sprintf("/api/accesses/bigquery/revoke?accessId=%s", allUsersAccessID)).
			HasStatusCode(gohttp.StatusForbidden)

		NewTester(t, accessRequesterServer).Get(ctx, "/api/accesses/allUsers").
			HasStatusCode(gohttp.StatusOK).
			Value(&allUsersAccess)

		require.Len(t, allUsersAccess, 1)

		NewTester(t, accessRequesterServer).
			Post(ctx, nil, fmt.Sprintf("/api/accesses/bigquery/revoke?accessId=%s", serviceAccountGrantedAccessID)).
			HasStatusCode(gohttp.StatusNoContent)

		newUserAccesses := &service.UserAccesses{}
		NewTester(t, accessRequesterServer).Get(ctx, "/api/accesses/user").
			HasStatusCode(gohttp.StatusOK).
			Value(newUserAccesses)

		require.Len(t, newUserAccesses.ServiceAccounts, 0)
		require.Len(t, newUserAccesses.Personal, 0)
	})
}

func subjectTypeSA(email string) string {
	return fmt.Sprintf("%s:%s", service.SubjectTypeServiceAccount, email)
}

func subjectTypeGroup(email string) string {
	return fmt.Sprintf("%s:%s", service.SubjectTypeGroup, email)
}
