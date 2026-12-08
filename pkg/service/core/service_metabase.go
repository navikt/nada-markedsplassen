package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog"

	"github.com/btcsuite/btcutil/base58"

	"github.com/gosimple/slug"

	"github.com/google/uuid"
	"github.com/navikt/nada-backend/pkg/errs"
	"github.com/navikt/nada-backend/pkg/service"
)

var _ service.MetabaseService = &metabaseService{}

// Only the validated numeric ID is used upstream, never the supplied URL.
// resourcePath and invalidLinkCode are fixed by the document/dashboard wrappers.
func parseMetabaseResourceID(link, host, resourcePath string, invalidLinkCode errs.Code, op errs.Op) (int32, error) {
	base, err := url.Parse(host)
	if err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") || base.User != nil {
		return 0, errs.E(op, errs.Internal, service.CodeMetabase, "invalid configured Metabase URL")
	}
	invalid := func() (int32, error) {
		return 0, errs.E(op, errs.InvalidRequest, invalidLinkCode, "invalid Metabase "+resourcePath+" URL")
	}
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil || parsed.User != nil || parsed.Opaque != "" || parsed.Scheme != base.Scheme || !strings.EqualFold(parsed.Host, base.Host) {
		return invalid()
	}
	prefix := strings.TrimRight(base.Path, "/") + "/" + resourcePath + "/"
	if !strings.HasPrefix(parsed.Path, prefix) {
		return invalid()
	}
	segment := strings.TrimPrefix(parsed.Path, prefix)
	if segment == "" || strings.ContainsAny(segment, "/\\") {
		return invalid()
	}
	number, slug, hasSlug := strings.Cut(segment, "-")
	if number == "" || (hasSlug && slug == "") {
		return invalid()
	}
	for _, c := range number {
		if c < '0' || c > '9' {
			return invalid()
		}
	}
	id, err := strconv.ParseInt(number, 10, 32)
	if err != nil || id <= 0 {
		return invalid()
	}
	return int32(id), nil
}

type metabaseService struct {
	frontendURL         string
	gcpProject          string
	location            string
	keyring             string
	keyName             string
	serviceAccount      string
	serviceAccountEmail string
	groupAllUsers       string
	allUsersEmail       string

	metabaseQueue service.MetabaseQueue

	kmsAPI                  service.KMSAPI
	metabaseAPI             service.MetabaseAPI
	bigqueryAPI             service.BigQueryAPI
	serviceAccountAPI       service.ServiceAccountAPI
	cloudResourceManagerAPI service.CloudResourceManagerAPI

	openMetabaseStorage       service.OpenMetabaseStorage
	restrictedMetabaseStorage service.RestrictedMetabaseStorage
	bigqueryStorage           service.BigQueryStorage
	dataproductStorage        service.DataProductsStorage
	accessStorage             service.AccessStorage

	log zerolog.Logger
}

func (s *metabaseService) ClearMetabaseBigqueryWorkflowJobs(ctx context.Context, user *service.User, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.ClearMetabaseBigqueryWorkflowJobs"

	ds, err := s.dataproductStorage.GetDataset(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	dp, err := s.dataproductStorage.GetDataproduct(ctx, ds.DataproductID)
	if err != nil {
		return errs.E(op, err)
	}

	if err := ensureUserInGroup(user, dp.Owner.Group); err != nil {
		return errs.E(op, err)
	}

	err = s.metabaseQueue.DeleteMetabaseJobsForDataset(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	return nil
}

func (s *metabaseService) CreateMetabaseServiceAccountKey(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.CreateMetabaseServiceAccountKey"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	if len(meta.SAPrivateKey) == 0 {
		key, err := s.serviceAccountAPI.EnsureServiceAccountKey(ctx, service.ServiceAccountNameFromEmail(s.gcpProject, meta.SAEmail))
		if err != nil {
			return errs.E(op, err)
		}

		ciphertext, err := s.kmsAPI.Encrypt(ctx,
			&service.KeyIdentifier{
				Project:  s.gcpProject,
				Location: s.location,
				Keyring:  s.keyring,
				KeyName:  s.keyName,
			},
			key.PrivateKeyData,
		)
		if err != nil {
			return errs.E(op, err)
		}

		_, err = s.restrictedMetabaseStorage.SetServiceAccountPrivateKeyMetabaseMetadata(ctx, datasetID, ciphertext)
		if err != nil {
			return errs.E(op, err)
		}
	}

	return nil
}

func (s *metabaseService) OpenPreviouslyRestrictedMetabaseBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.OpenPreviouslyRestrictedMetabaseBigqueryDatabase"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.SyncCompleted == nil {
		return errs.E(errs.InvalidRequest, service.CodeMetabase, op, fmt.Errorf("sync not completed for dataset: %v", datasetID))
	}

	err = s.metabaseAPI.OpenAccessToDatabase(ctx, *meta.DatabaseID)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.PermissionGroupID != nil {
		err = s.metabaseAPI.DeletePermissionGroup(ctx, *meta.PermissionGroupID)
		if err != nil {
			return errs.E(op, err)
		}
	}

	datasource, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, datasetID, false)
	if err != nil {
		return errs.E(op, err)
	}

	err = s.bigqueryAPI.Grant(ctx, datasource.ProjectID, datasource.Dataset, datasource.Table, "serviceAccount:"+s.serviceAccountEmail)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.CollectionID != nil {
		err := s.metabaseAPI.SetCollectionAccess(ctx, service.MetabaseAllUsersGroupID, *meta.CollectionID, false)
		if err != nil {
			return errs.E(op, err)
		}

		collection, err := s.metabaseAPI.GetCollection(ctx, *meta.CollectionID)
		if err != nil {
			return errs.E(op, err)
		}

		err = s.metabaseAPI.UpdateCollection(ctx, &service.MetabaseCollection{
			Name:     strings.TrimSuffix(collection.Name, " "+service.MetabaseRestrictedCollectionTag),
			ID:       collection.ID,
			ParentID: collection.ParentID,
		})
		if err != nil {
			return errs.E(op, err)
		}
	}

	// When opening a previously restricted metabase database to all users, we need to
	// 1. grant access to the all-users service account for the datasource in BigQuery
	// 2. switch the database service account key in metabase to the all-users service account
	// 3. remove the old restricted service account
	if meta.SAEmail == s.ConstantServiceAccountEmailFromDatasetID(datasetID) {
		err = s.metabaseAPI.UpdateDatabase(ctx, *meta.DatabaseID, s.serviceAccount, s.serviceAccountEmail)
		if err != nil {
			return errs.E(op, err)
		}

		err := s.cleanupRestrictedDatabaseServiceAccount(ctx, datasetID, meta.SAEmail)
		if err != nil {
			return errs.E(op, err)
		}
	}

	err = s.restrictedMetabaseStorage.OpenPreviouslyRestrictedMetabaseBigqueryDatabase(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	dataproductOwner, err := s.dataproductStorage.GetDataproductOwner(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	err = s.accessStorage.GrantAccessToDatasetAndRenew(
		ctx,
		datasetID,
		nil,
		s.groupAllUsers,
		dataproductOwner,
		dataproductOwner,
		service.AccessPlatformMetabase,
	)
	if err != nil {
		return errs.E(op, err)
	}

	return nil
}

func (s *metabaseService) DeleteOpenMetabaseBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.DeleteOpenMetabaseBigqueryDatabase"

	meta, err := s.openMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	ds, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, meta.DatasetID, false)
	if err != nil {
		return errs.E(op, err)
	}

	err = s.bigqueryAPI.Revoke(ctx, ds.ProjectID, ds.Dataset, ds.Table, "serviceAccount:"+s.serviceAccountEmail)
	if err != nil && !errs.KindIs(errs.NotExist, err) {
		return errs.E(op, err)
	}

	// The shared metabase SA also holds a dataset-level metadataViewer access
	// entry on the BQ dataset (granted by bigqueryAPI.Grant). The shared SA is
	// reused across every open metabase database, so we may only remove that
	// entry when no other open metabase DB still binds to the same BQ dataset.
	// At this point the current dmp dataset is still present in
	// open_metabase_metadata (we delete it below), so a single row means
	// "only us".
	otherOpenTables, err := s.openMetabaseStorage.GetOpenTablesInSameBigQueryDataset(ctx, ds.ProjectID, ds.Dataset)
	if err != nil {
		return errs.E(op, err)
	}
	if len(otherOpenTables) <= 1 {
		if err := s.bigqueryAPI.RevokeDatasetMetadataViewer(ctx, ds.ProjectID, ds.Dataset, "serviceAccount:"+s.serviceAccountEmail); err != nil && !errs.KindIs(errs.NotExist, err) {
			return errs.E(op, err)
		}
	}

	if meta.DatabaseID != nil {
		err := s.metabaseAPI.DeleteDatabase(ctx, *meta.DatabaseID)
		if err != nil {
			return errs.E(op, err)
		}
	}

	err = s.openMetabaseStorage.DeleteMetadata(ctx, meta.DatasetID)
	if err != nil {
		return errs.E(op, err)
	}

	return nil
}

func (s *metabaseService) CreateRestrictedMetabaseBigqueryDatabaseWorkflow(ctx context.Context, user *service.User, datasetID uuid.UUID) (*service.MetabaseBigQueryDatasetStatus, error) {
	const op errs.Op = "metabaseService.CreateRestrictedMetabaseBigqueryDatabaseWorkflow"

	ds, err := s.dataproductStorage.GetDataset(ctx, datasetID)
	if err != nil {
		return nil, errs.E(op, err)
	}

	dp, err := s.dataproductStorage.GetDataproduct(ctx, ds.DataproductID)
	if err != nil {
		return nil, errs.E(op, err)
	}

	if err := ensureUserInGroup(user, dp.Owner.Group); err != nil {
		return nil, errs.E(op, err)
	}

	permissionGroupName := slug.Make(fmt.Sprintf("%s-%s", ds.Name, MarshalUUID(ds.ID)))
	collectionName := fmt.Sprintf("%s %s", ds.Name, service.MetabaseRestrictedCollectionTag)

	_, err = s.metabaseQueue.CreateRestrictedMetabaseBigqueryDatabaseWorkflow(ctx, &service.MetabaseRestrictedBigqueryDatabaseWorkflowOpts{
		DatasetID:           ds.ID,
		PermissionGroupName: permissionGroupName,
		CollectionName:      collectionName,
		AccountID:           AccountIDFromDatasetID(ds.ID),
		ProjectID:           s.gcpProject,
		DisplayName:         ds.Name,
		Description:         fmt.Sprintf("Metabase service account for dataset %s", ds.ID.String()),
		Role:                service.NadaMetabaseRole(s.gcpProject),
		Member:              fmt.Sprintf("serviceAccount:%s", s.ConstantServiceAccountEmailFromDatasetID(ds.ID)),
	})
	if err != nil {
		return nil, errs.E(op, err)
	}

	wf, err := s.GetRestrictedMetabaseBigQueryDatabaseWorkflow(ctx, datasetID)
	if err != nil {
		return nil, errs.E(op, err)
	}

	return wf, nil
}

func (s *metabaseService) CreateOpenMetabaseBigqueryDatabaseWorkflow(ctx context.Context, user *service.User, datasetID uuid.UUID) (*service.MetabaseBigQueryDatasetStatus, error) {
	const op errs.Op = "metabaseService.CreateOpenMetabaseBigqueryDatabaseWorkflow"

	ds, err := s.dataproductStorage.GetDataset(ctx, datasetID)
	if err != nil {
		return nil, errs.E(op, err)
	}

	dp, err := s.dataproductStorage.GetDataproduct(ctx, ds.DataproductID)
	if err != nil {
		return nil, errs.E(op, err)
	}

	if err := ensureUserInGroup(user, dp.Owner.Group); err != nil {
		return nil, errs.E(op, err)
	}

	_, err = s.metabaseQueue.CreateOpenMetabaseBigqueryDatabaseWorkflow(ctx, datasetID)
	if err != nil {
		return nil, err
	}

	wf, err := s.GetOpenMetabaseBigQueryDatabaseWorkflow(ctx, datasetID)
	if err != nil {
		return nil, errs.E(op, err)
	}

	return wf, nil
}

func (s *metabaseService) PreflightCheckOpenBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.PreflightCheckOpenBigqueryDatabase"

	meta, err := s.openMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil && !errs.KindIs(errs.NotExist, err) {
		return errs.E(op, err)
	}

	if meta == nil {
		err := s.openMetabaseStorage.CreateMetadata(ctx, datasetID)
		if err != nil {
			return errs.E(op, err)
		}
	}

	// TODO: Må ha en Access opprettet her?
	accesses, err := s.accessStorage.ListActiveAccessToDataset(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	if !s.containsAllUsers(accesses) {
		return errs.E(errs.InvalidRequest, service.CodeMetabase, op, fmt.Errorf("does not contain all users group: %s", s.groupAllUsers))
	}

	return nil
}

func (s *metabaseService) CreateOpenMetabaseBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.CreateOpenMetabaseBigqueryDatabase"

	meta, err := s.openMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	ds, err := s.dataproductStorage.GetDataset(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	datasource, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, ds.ID, false)
	if err != nil {
		return errs.E(op, err)
	}

	err = s.bigqueryAPI.Grant(ctx, datasource.ProjectID, datasource.Dataset, datasource.Table, "serviceAccount:"+s.serviceAccountEmail)
	if err != nil {
		return errs.E(op, err)
	}

	dp, err := s.dataproductStorage.GetDataproduct(ctx, ds.DataproductID)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.DatabaseID == nil {
		dbID, err := s.metabaseAPI.CreateDatabase(ctx, dp.Owner.Group, ds.Name, s.serviceAccount, s.serviceAccountEmail, datasource)
		if err != nil {
			return errs.E(op, err)
		}

		_, err = s.openMetabaseStorage.SetDatabaseMetabaseMetadata(ctx, ds.ID, dbID)
		if err != nil {
			return errs.E(op, err)
		}
	}

	return nil
}

func (s *metabaseService) VerifyOpenMetabaseBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.VerifyOpenMetabaseBigqueryDatabase"

	meta, err := s.openMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.DatabaseID == nil {
		return errs.E(errs.NotExist, service.CodeMetabase, op, fmt.Errorf("database not found for dataset: %v", datasetID))
	}

	datasource, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, datasetID, false)
	if err != nil {
		return errs.E(op, err)
	}

	tables, err := s.metabaseAPI.Tables(ctx, *meta.DatabaseID, true)
	if err != nil || len(tables) == 0 {
		return errs.E(errs.Internal, service.CodeWaitingForDatabase, op, fmt.Errorf("database not synced: %v, for database: %d, error: %w", datasource.Table, *meta.DatabaseID, err))
	}

	for _, tab := range tables {
		if tab.Name == datasource.Table && len(tab.Fields) > 0 {
			return nil
		}
	}

	return nil
}

func (s *metabaseService) FinalizeOpenMetabaseBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.FinalizeOpenMetabaseBigqueryDatabase"

	meta, err := s.openMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	datasource, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, datasetID, false)
	if err != nil {
		return errs.E(op, err)
	}

	if err := s.SyncTableVisibility(ctx, meta, *datasource); err != nil {
		return errs.E(op, err)
	}

	if err := s.metabaseAPI.AutoMapSemanticTypes(ctx, *meta.DatabaseID); err != nil {
		return errs.E(op, err)
	}

	err = s.metabaseAPI.OpenAccessToDatabase(ctx, *meta.DatabaseID)
	if err != nil {
		return errs.E(op, err)
	}

	dataproductOwner, err := s.dataproductStorage.GetDataproductOwner(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	err = s.accessStorage.GrantAccessToDatasetAndRenew(
		ctx,
		datasetID,
		nil,
		s.groupAllUsers,
		dataproductOwner,
		dataproductOwner,
		service.AccessPlatformMetabase,
	)
	if err != nil {
		return errs.E(op, err)
	}

	err = s.openMetabaseStorage.SetSyncCompletedMetabaseMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	return nil
}

func (s *metabaseService) GetOpenMetabaseBigQueryDatabaseWorkflow(ctx context.Context, datasetID uuid.UUID) (*service.MetabaseBigQueryDatasetStatus, error) {
	const op errs.Op = "metabaseService.GetOpenMetabaseBigQueryDatabaseWorkflow"

	wf, err := s.metabaseQueue.GetOpenMetabaseBigQueryDatabaseWorkflow(ctx, datasetID)
	if err != nil {
		if errs.KindIs(errs.NotExist, err) {
			return &service.MetabaseBigQueryDatasetStatus{IsRestricted: false}, nil
		}

		return nil, errs.E(op, err)
	}

	meta, err := s.openMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil && !errs.KindIs(errs.NotExist, err) {
		return nil, errs.E(op, err)
	}

	isCompleted := meta != nil && meta.SyncCompleted != nil

	return &service.MetabaseBigQueryDatasetStatus{
		IsRunning:    wf.IsRunning(),
		IsCompleted:  isCompleted,
		IsRestricted: false,
		HasFailed:    wf.HasFailed(),
		Jobs: []service.JobHeader{
			wf.PreflightCheckJob.JobHeader,
			wf.DatabaseJob.JobHeader,
			wf.VerifyJob.JobHeader,
			wf.FinalizeJob.JobHeader,
		},
	}, nil
}

func (s *metabaseService) PreflightCheckRestrictedBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.PreflightCheckRestrictedBigqueryDatabase"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil && !errs.KindIs(errs.NotExist, err) {
		return errs.E(op, err)
	}

	if meta != nil && meta.PermissionGroupID != nil && *meta.PermissionGroupID == 0 {
		return errs.E(errs.InvalidRequest, service.CodeOpeningClosedDatabase, op, fmt.Errorf("not allowed to expose a previously open database as a restricted"))
	}

	if meta == nil {
		err := s.restrictedMetabaseStorage.CreateMetadata(ctx, datasetID)
		if err != nil {
			return errs.E(op, err)
		}
	}

	accesses, err := s.accessStorage.ListActiveAccessToDataset(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	if s.containsAllUsers(accesses) {
		return errs.E(errs.InvalidRequest, service.CodeOpeningClosedDatabase, op, fmt.Errorf("not allowed to expose a previously open database as a restricted"))
	}

	// FIXME: check if there is an OWNER on the bigquery dataset

	return nil
}

func (s *metabaseService) GetRestrictedMetabaseBigQueryDatabaseWorkflow(ctx context.Context, datasetID uuid.UUID) (*service.MetabaseBigQueryDatasetStatus, error) {
	const op errs.Op = "metabaseService.GetRestrictedMetabaseBigQueryDatabaseWorkflow"

	wf, err := s.metabaseQueue.GetRestrictedMetabaseBigqueryDatabaseWorkflow(ctx, datasetID)
	if err != nil {
		if errs.KindIs(errs.NotExist, err) {
			return &service.MetabaseBigQueryDatasetStatus{IsRestricted: true}, nil
		}

		return nil, errs.E(op, err)
	}

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil && !errs.KindIs(errs.NotExist, err) {
		return nil, errs.E(op, err)
	}

	isCompleted := meta != nil && meta.SyncCompleted != nil

	return &service.MetabaseBigQueryDatasetStatus{
		IsRunning:    wf.IsRunning(),
		IsCompleted:  isCompleted,
		IsRestricted: true,
		HasFailed:    wf.HasFailed(),
		Jobs: []service.JobHeader{
			wf.PermissionGroupJob.JobHeader,
			wf.CollectionJob.JobHeader,
			wf.ServiceAccountJob.JobHeader,
			wf.ServiceAccountKeyJob.JobHeader,
			wf.ProjectIAMJob.JobHeader,
			wf.DatabaseJob.JobHeader,
			wf.VerifyJob.JobHeader,
			wf.FinalizeJob.JobHeader,
		},
	}, nil
}

func (s *metabaseService) EnsurePermissionGroup(ctx context.Context, datasetID uuid.UUID, name string) error {
	const op errs.Op = "metabaseService.EnsurePermissionGroup"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.PermissionGroupID == nil {
		groupID, err := s.metabaseAPI.GetOrCreatePermissionGroup(ctx, name)
		if err != nil {
			return errs.E(op, err)
		}

		_, err = s.restrictedMetabaseStorage.SetPermissionGroupMetabaseMetadata(ctx, datasetID, groupID)
		if err != nil {
			return errs.E(op, err)
		}
	}

	return nil
}

func (s *metabaseService) CreateRestrictedCollection(ctx context.Context, datasetID uuid.UUID, name string) error {
	const op errs.Op = "metabaseService.CreateRestrictedCollection"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.CollectionID == nil {
		ds, err := s.dataproductStorage.GetDataset(ctx, datasetID)
		if err != nil {
			return errs.E(op, err)
		}

		dp, err := s.dataproductStorage.GetDataproduct(ctx, ds.DataproductID)
		if err != nil {
			return errs.E(op, fmt.Errorf("getting dataproduct: %w", err))
		}

		expectedDescription := service.MetabaseRestrictedCollectionDescription(s.frontendURL, ds, dp)

		req := &service.CreateCollectionRequest{
			Name:        name,
			Description: expectedDescription,
		}

		colID, err := s.metabaseAPI.CreateCollectionWithAccess(ctx, *meta.PermissionGroupID, req, true)
		if err != nil {
			return errs.E(op, err)
		}

		_, err = s.restrictedMetabaseStorage.SetCollectionMetabaseMetadata(ctx, datasetID, colID)
		if err != nil {
			return errs.E(op, err)
		}
	}

	return nil
}

func (s *metabaseService) CreateMetabaseServiceAccount(ctx context.Context, datasetID uuid.UUID, request *service.ServiceAccountRequest) error {
	const op errs.Op = "metabaseService.CreateMetabaseServiceAccount"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.SAEmail == "" {
		sa, err := s.serviceAccountAPI.EnsureServiceAccount(ctx, request)
		if err != nil {
			return errs.E(op, err)
		}

		_, err = s.restrictedMetabaseStorage.SetServiceAccountMetabaseMetadata(ctx, datasetID, sa.Email)
		if err != nil {
			return errs.E(op, err)
		}
	}

	return nil
}

func (s *metabaseService) CreateMetabaseProjectIAMPolicyBinding(ctx context.Context, projectID, role, member string) error {
	const op errs.Op = "metabaseService.CreateMetabaseProjectIAMPolicyBinding"

	err := s.cloudResourceManagerAPI.AddProjectIAMPolicyBinding(ctx, projectID, &service.Binding{
		Role: role,
		Members: []string{
			member,
		},
	})
	if err != nil {
		return errs.E(op, err)
	}

	return nil
}

func (s *metabaseService) containsAllUsers(accesses []*service.Access) bool {
	for _, a := range accesses {
		if a.Subject == s.groupAllUsers {
			return true
		}
	}

	return false
}

func (s *metabaseService) addMetabaseGroupMember(ctx context.Context, dsID uuid.UUID, email string) error {
	const op errs.Op = "metabaseService.addMetabaseGroupMember"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, dsID)
	if err != nil {
		// If we don't have metadata for the dataset, it means that the dataset is not mapped to Metabase
		// so no need to add the user to the group
		if errs.KindIs(errs.NotExist, err) {
			return nil
		}

		return errs.E(op, err)
	}

	mbGroupMembers, err := s.metabaseAPI.GetPermissionGroup(ctx, *meta.PermissionGroupID)
	if err != nil {
		return errs.E(op, err)
	}

	exists, _ := memberExists(mbGroupMembers, email)
	if exists {
		return nil
	}

	user, err := s.metabaseAPI.FindUserByEmail(ctx, email)
	if err != nil && !errs.KindIs(errs.NotExist, err) {
		return errs.E(op, err)
	}

	if errs.KindIs(errs.NotExist, err) {
		user, err = s.metabaseAPI.CreateUser(ctx, email)
		if err != nil {
			return errs.E(op, err)
		}
	}

	if err := s.metabaseAPI.AddPermissionGroupMember(ctx, *meta.PermissionGroupID, user.ID); err != nil {
		return errs.E(op, err)
	}

	return nil
}

func MarshalUUID(id uuid.UUID) string {
	return strings.ToLower(base58.Encode(id[:]))
}

func AccountIDFromDatasetID(id uuid.UUID) string {
	return fmt.Sprintf("nada-%s", MarshalUUID(id))
}

func (s *metabaseService) ConstantServiceAccountEmailFromDatasetID(id uuid.UUID) string {
	return fmt.Sprintf("%s@%s.iam.gserviceaccount.com", AccountIDFromDatasetID(id), s.gcpProject)
}

func ensureUserInGroup(user *service.User, group string) error {
	const op errs.Op = "ensureUserInGroup"

	if user == nil || !user.GoogleGroups.Contains(group) {
		return errs.E(errs.Unauthorized, service.CodeWrongOwner, op, errs.UserName(user.Email), fmt.Errorf("user not in group %v", group))
	}

	return nil
}

func (s *metabaseService) GrantMetabaseAccessAllUsers(ctx context.Context, dsID uuid.UUID) error {
	const op errs.Op = "metabaseService.GrantMetabaseAccessAllUsers"

	err := s.checkSyncCompletedOpenDatabase(ctx, dsID)
	if err != nil {
		if errors.Is(err, service.ErrDatasetDoesNotExistInMetabase) {
			return nil
		}

		return errs.E(op, err)
	}

	ds, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, dsID, false)
	if err != nil {
		return errs.E(op, err)
	}

	err = s.bigqueryAPI.Grant(ctx, ds.ProjectID, ds.Dataset, ds.Table, "serviceAccount:"+s.serviceAccountEmail)
	if err != nil {
		return errs.E(op, err)
	}
	return nil
}

func (s *metabaseService) GrantMetabaseAccessRestricted(ctx context.Context, dsID uuid.UUID, subject, subjectType string) error {
	const op errs.Op = "metabaseService.GrantMetabaseAccess"

	err := s.checkSyncCompletedRestricted(ctx, dsID)
	if err != nil {
		if errors.Is(err, service.ErrDatasetDoesNotExistInMetabase) {
			return nil
		}

		return errs.E(op, err)
	}

	switch subjectType {
	case "user":
		err := s.addMetabaseGroupMember(ctx, dsID, subject)
		if err != nil {
			return errs.E(op, err)
		}
	default:
		return errs.E(errs.InvalidRequest, service.CodeMetabase, op, fmt.Errorf("unsupported subject type: %s", subjectType))
	}

	return nil
}

func (s *metabaseService) cleanupRestrictedDatabaseServiceAccount(ctx context.Context, dsID uuid.UUID, saEmail string) error {
	const op errs.Op = "metabaseService.cleanupRestrictedDatabaseServiceAccount"

	ds, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, dsID, false)
	if err != nil {
		return errs.E(op, err)
	}

	err = s.bigqueryAPI.Revoke(ctx, ds.ProjectID, ds.Dataset, ds.Table, "serviceAccount:"+saEmail)
	if err != nil {
		return errs.E(op, err)
	}

	// Also remove the dataset-level metadataViewer access entry that was
	// granted to the per-dataset SA. The SA is deleted below, so without this
	// the BQ dataset would retain a dangling AccessEntry pointing at it.
	if err := s.bigqueryAPI.RevokeDatasetMetadataViewer(ctx, ds.ProjectID, ds.Dataset, "serviceAccount:"+saEmail); err != nil && !errs.KindIs(errs.NotExist, err) {
		return errs.E(op, err)
	}

	err = s.cloudResourceManagerAPI.RemoveProjectIAMPolicyBindingMemberForRole(
		ctx,
		s.gcpProject,
		service.NadaMetabaseRole(s.gcpProject),
		fmt.Sprintf("serviceAccount:%s", saEmail),
	)
	if err != nil {
		return errs.E(op, err)
	}

	if err := s.serviceAccountAPI.DeleteServiceAccount(ctx, s.gcpProject, saEmail); err != nil {
		return errs.E(op, err)
	}

	return nil
}

func (s *metabaseService) CreateRestrictedMetabaseBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.CreateRestrictedMetabaseBigqueryDatabase"

	datasource, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, datasetID, false)
	if err != nil {
		return errs.E(op, err)
	}

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	err = s.bigqueryAPI.Grant(ctx, datasource.ProjectID, datasource.Dataset, datasource.Table, "serviceAccount:"+meta.SAEmail)
	if err != nil {
		return errs.E(op, err)
	}

	ds, err := s.dataproductStorage.GetDataset(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	dp, err := s.dataproductStorage.GetDataproduct(ctx, ds.DataproductID)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.DatabaseID == nil {
		plaintext, err := s.kmsAPI.Decrypt(ctx,
			&service.KeyIdentifier{
				Project:  s.gcpProject,
				Location: s.location,
				Keyring:  s.keyring,
				KeyName:  s.keyName,
			},
			meta.SAPrivateKey,
		)
		if err != nil {
			return errs.E(op, err)
		}

		dbID, err := s.metabaseAPI.CreateDatabase(ctx, dp.Owner.Group, ds.Name, string(plaintext), meta.SAEmail, datasource)
		if err != nil {
			return errs.E(op, err)
		}

		_, err = s.restrictedMetabaseStorage.SetDatabaseMetabaseMetadata(ctx, datasetID, dbID)
		if err != nil {
			return errs.E(op, err)
		}
	}

	return nil
}

func (s *metabaseService) VerifyRestrictedMetabaseBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.VerifyRestrictedMetabaseBigqueryDatabase"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.DatabaseID == nil {
		return errs.E(errs.NotExist, service.CodeMetabase, op, fmt.Errorf("database not found for dataset: %v", datasetID))
	}

	datasource, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, datasetID, false)
	if err != nil {
		return errs.E(op, err)
	}

	tables, err := s.metabaseAPI.Tables(ctx, *meta.DatabaseID, false)
	if err != nil || len(tables) == 0 {
		return errs.E(errs.Internal, service.CodeWaitingForDatabase, op, fmt.Errorf("database not synced: %v", datasource.Table))
	}

	for _, tab := range tables {
		if tab.Name == datasource.Table && len(tab.Fields) > 0 {
			return nil
		}
	}

	return nil
}

func (s *metabaseService) FinalizeRestrictedMetabaseBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.FinalizeRestrictedMetabaseBigqueryDatabase"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	datasource, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, datasetID, false)
	if err != nil {
		return errs.E(op, err)
	}

	if err := s.HideOtherTablesInSameBigQueryDatasets(ctx, meta, *datasource); err != nil {
		return errs.E(op, err)
	}

	if err := s.metabaseAPI.AutoMapSemanticTypes(ctx, *meta.DatabaseID); err != nil {
		return errs.E(op, err)
	}

	err = s.metabaseAPI.RestrictAccessToDatabase(ctx, *meta.PermissionGroupID, *meta.DatabaseID)
	if err != nil {
		return errs.E(op, err)
	}

	accesses, err := s.accessStorage.ListActiveAccessToDataset(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	for _, a := range accesses {
		email, sType, err := parseSubject(a.Subject)
		if err != nil {
			return errs.E(op, err)
		}

		switch sType {
		case "user":
			err := s.addMetabaseGroupMember(ctx, datasetID, email)
			if err != nil {
				return errs.E(op, err)
			}
			err = s.accessStorage.GrantAccessToDatasetAndRenew(
				ctx,
				datasetID,
				a.Expires,
				a.Subject,
				a.Owner,
				a.Granter,
				service.AccessPlatformMetabase,
			)
			if err != nil {
				return errs.E(op, err)
			}
		default:
			s.log.Info().Msgf("Unsupported subject type %v for metabase access grant", sType)
		}
	}

	_, err = s.restrictedMetabaseStorage.SetServiceAccountPrivateKeyMetabaseMetadata(ctx, datasetID, []byte{})
	if err != nil {
		return errs.E(op, err)
	}

	err = s.restrictedMetabaseStorage.SetSyncCompletedMetabaseMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	return nil
}

func (s *metabaseService) DeleteRestrictedMetabaseBigqueryDatabase(ctx context.Context, datasetID uuid.UUID) error {
	const op errs.Op = "metabaseService.DestroyRestrictedMetabaseBigqueryDatabase"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, datasetID)
	if err != nil {
		return errs.E(op, err)
	}

	if meta.DatabaseID != nil {
		err := s.metabaseAPI.DeleteDatabase(ctx, *meta.DatabaseID)
		if err != nil {
			return errs.E(op, err)
		}
	}

	if len(meta.SAEmail) > 0 {
		ds, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, datasetID, false)
		if err != nil {
			return errs.E(op, err)
		}

		err = s.bigqueryAPI.Revoke(ctx, ds.ProjectID, ds.Dataset, ds.Table, "serviceAccount:"+meta.SAEmail)
		if err != nil {
			return errs.E(op, err)
		}

		// Also remove the dataset-level metadataViewer access entry granted to
		// the per-dataset SA by bigqueryAPI.Grant. The SA itself is deleted
		// below, but without this the BQ dataset would retain a dangling
		// AccessEntry referencing the deleted service account.
		if err := s.bigqueryAPI.RevokeDatasetMetadataViewer(ctx, ds.ProjectID, ds.Dataset, "serviceAccount:"+meta.SAEmail); err != nil && !errs.KindIs(errs.NotExist, err) {
			return errs.E(op, err)
		}

		err = s.cloudResourceManagerAPI.RemoveProjectIAMPolicyBindingMemberForRole(
			ctx,
			s.gcpProject,
			service.NadaMetabaseRole(s.gcpProject),
			fmt.Sprintf("serviceAccount:%s", meta.SAEmail),
		)
		if err != nil && !errs.KindIs(errs.NotExist, err) {
			return errs.E(op, err)
		}

		if err := s.serviceAccountAPI.DeleteServiceAccount(ctx, s.gcpProject, meta.SAEmail); err != nil {
			return errs.E(op, err)
		}
	}

	if meta.CollectionID != nil && *meta.CollectionID != 0 {
		if err := s.metabaseAPI.ArchiveCollection(ctx, *meta.CollectionID); err != nil {
			return errs.E(op, err)
		}
	}

	if meta.PermissionGroupID != nil {
		if err := s.metabaseAPI.DeletePermissionGroup(ctx, *meta.PermissionGroupID); err != nil {
			return errs.E(op, err)
		}
	}

	if err := s.restrictedMetabaseStorage.DeleteMetadata(ctx, datasetID); err != nil {
		return errs.E(op, err)
	}

	return nil
}

func (s *metabaseService) DeleteDatabase(ctx context.Context, dsID uuid.UUID) error {
	const op errs.Op = "metabaseService.DeleteDatabase"

	_, err := s.restrictedMetabaseStorage.GetMetadata(ctx, dsID)
	if err != nil {
		if !errs.KindIs(errs.NotExist, err) {
			return errs.E(op, err)
		}
	} else {
		err = s.DeleteRestrictedMetabaseBigqueryDatabase(ctx, dsID)
		if err != nil {
			return errs.E(op, err)
		}

		return nil
	}

	_, err = s.openMetabaseStorage.GetMetadata(ctx, dsID)
	if err != nil {
		if errs.KindIs(errs.NotExist, err) {
			return nil
		}

		return errs.E(op, err)
	} else {
		err = s.DeleteOpenMetabaseBigqueryDatabase(ctx, dsID)
		if err != nil {
			return errs.E(op, err)
		}

		return nil
	}
}

func (s *metabaseService) IsOpenMetabaseDatabase(ctx context.Context, dsID uuid.UUID) (bool, error) {
	const op errs.Op = "metabaseService.IsOpenMetabaseDatabase"

	_, err := s.openMetabaseStorage.GetMetadata(ctx, dsID)
	if err != nil {
		if errs.KindIs(errs.NotExist, err) {
			return false, nil
		}

		return false, errs.E(op, err)
	}

	return true, nil
}

func (s *metabaseService) checkSyncCompletedOpenDatabase(ctx context.Context, dsID uuid.UUID) error {
	const op errs.Op = "metabaseService.checkSyncCompletedOpenDatabase"

	meta, err := s.openMetabaseStorage.GetMetadata(ctx, dsID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errs.E(service.ErrDatasetDoesNotExistInMetabase, op)
		}

		return errs.E(op, err)
	}

	if meta.SyncCompleted == nil {
		return errs.E(errs.InvalidRequest, service.CodeDatasetNotSynced, op, fmt.Errorf("metabase database for dataset %v is not synced", dsID))
	}

	return nil
}

func (s *metabaseService) checkSyncCompletedRestricted(ctx context.Context, dsID uuid.UUID) error {
	const op errs.Op = "metabaseService.checkSyncCompleted"

	meta, err := s.restrictedMetabaseStorage.GetMetadata(ctx, dsID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errs.E(service.ErrDatasetDoesNotExistInMetabase, op)
		}

		return errs.E(op, err)
	}

	if meta.SyncCompleted == nil {
		return errs.E(errs.InvalidRequest, service.CodeDatasetNotSynced, op, fmt.Errorf("metabase database for dataset %v is not synced", dsID))
	}

	return nil
}

func (s *metabaseService) RevokeMetabaseAccessAllUsers(ctx context.Context, dsID uuid.UUID) error {
	const op errs.Op = "metabaseService.RevokeMetabaseAccessAllUsers"

	err := s.checkSyncCompletedOpenDatabase(ctx, dsID)
	if err != nil {
		if errors.Is(err, service.ErrDatasetDoesNotExistInMetabase) {
			return nil
		}

		return errs.E(op, err)
	}

	ds, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, dsID, false)
	if err != nil {
		return errs.E(op, err)
	}

	err = s.bigqueryAPI.Revoke(ctx, ds.ProjectID, ds.Dataset, ds.Table, "serviceAccount:"+s.serviceAccountEmail)
	if err != nil {
		return errs.E(op, err)
	}

	return nil
}

func (s *metabaseService) RevokeMetabaseAccessRestricted(ctx context.Context, dsID uuid.UUID, subject, subjectType string) error {
	const op errs.Op = "metabaseService.RevokeMetabaseAccess"

	err := s.checkSyncCompletedRestricted(ctx, dsID)
	if err != nil {
		if errors.Is(err, service.ErrDatasetDoesNotExistInMetabase) {
			return nil
		}

		return errs.E(op, err)
	}

	if subject == s.groupAllUsers {
		ds, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, dsID, false)
		if err != nil {
			return errs.E(op, err)
		}

		err = s.bigqueryAPI.Revoke(ctx, ds.ProjectID, ds.Dataset, ds.Table, "serviceAccount:"+s.serviceAccountEmail)
		if err != nil {
			return errs.E(op, err)
		}
		return nil
	}

	// We only support subject type user for now
	if subjectType == "user" {
		err = s.removeMetabaseGroupMember(ctx, dsID, subject)
		if err != nil {
			return errs.E(op, err)
		}
	}

	return nil
}

func (s *metabaseService) removeMetabaseGroupMember(ctx context.Context, dsID uuid.UUID, email string) error {
	const op errs.Op = "metabaseService.removeMetabaseGroupMember"

	mbMetadata, err := s.restrictedMetabaseStorage.GetMetadata(ctx, dsID)
	if err != nil {
		return errs.E(op, err)
	}

	mbGroupMembers, err := s.metabaseAPI.GetPermissionGroup(ctx, *mbMetadata.PermissionGroupID)
	if err != nil {
		return errs.E(op, err)
	}

	exists, memberID := memberExists(mbGroupMembers, email)
	if !exists {
		return nil
	}

	err = s.metabaseAPI.RemovePermissionGroupMember(ctx, memberID)
	if err != nil {
		return errs.E(op, err)
	}

	return nil
}

func (s *metabaseService) SyncAllTablesVisibility(ctx context.Context) error {
	const op errs.Op = "metabaseService.SyncAllTablesVisibility"

	metas, err := s.openMetabaseStorage.GetAllMetadata(ctx)
	if err != nil {
		return errs.E(op, err)
	}

	for _, db := range metas {
		if db.SyncCompleted == nil {
			continue
		}

		bq, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, db.DatasetID, false)
		if err != nil {
			s.log.Error().Err(err).Msgf("%v: getting bigquery datasource for database %v, skipping", op, db.DatasetID)
			continue
		}

		if err := s.SyncTableVisibility(ctx, db, *bq); err != nil {
			s.log.Error().Err(err).Msgf("%v: syncing table visibility for database %v, skipping", op, db.DatasetID)
		}
	}

	return nil
}

func (s *metabaseService) SyncTableVisibility(ctx context.Context, meta *service.OpenMetabaseMetadata, bq service.BigQuery) error {
	const op errs.Op = "metabaseService.SyncTableVisibility"

	if meta.DatabaseID == nil {
		return nil
	}

	tables, err := s.metabaseAPI.Tables(ctx, *meta.DatabaseID, true)
	if err != nil {
		if errs.KindIs(errs.NotExist, err) {
			return nil
		}

		return errs.E(op, err)
	}

	includedTables, err := s.openMetabaseStorage.GetOpenTablesInSameBigQueryDataset(ctx, bq.ProjectID, bq.Dataset)
	if err != nil {
		return errs.E(op, err)
	}
	includedTables = append(includedTables, bq.Table)

	var includedIDs, excludedIDs []int

	for _, t := range tables {
		if contains(includedTables, t.Name) {
			includedIDs = append(includedIDs, t.ID)
		} else {
			excludedIDs = append(excludedIDs, t.ID)
		}
	}

	if len(excludedIDs) > 0 {
		if err := s.metabaseAPI.HideTables(ctx, excludedIDs); err != nil {
			return errs.E(op, err)
		}
	}

	if len(includedIDs) > 0 {
		err = s.metabaseAPI.ShowTables(ctx, includedIDs)
		if err != nil {
			return errs.E(op, err)
		}
	}

	return nil
}

func (s *metabaseService) HideOtherTablesForAllRestrictedBigQueryDatasets(ctx context.Context) error {
	const op errs.Op = "metabaseService.HideOtherTablesForAllBigQueryDatasets"

	metas, err := s.restrictedMetabaseStorage.GetAllMetadata(ctx)
	if err != nil {
		return err
	}

	for _, db := range metas {
		if db.SyncCompleted == nil {
			continue
		}

		bq, err := s.bigqueryStorage.GetBigqueryDatasource(ctx, db.DatasetID, false)
		if err != nil {
			s.log.Error().Err(err).Msgf("%v: getting bigquery datasource for database %v, skipping", op, db.DatasetID)
			continue
		}

		if err := s.HideOtherTablesInSameBigQueryDatasets(ctx, db, *bq); err != nil {
			s.log.Error().Err(err).Msgf("%v: hiding other tables for database %v, skipping", op, db.DatasetID)
		}
	}

	return nil
}

func (s *metabaseService) HideOtherTablesInSameBigQueryDatasets(ctx context.Context, meta *service.RestrictedMetabaseMetadata, bq service.BigQuery) error {
	const op errs.Op = "metabaseService.HideOtherTablesInSameBigQueryDatasets"

	if meta.DatabaseID == nil {
		return nil
	}

	tables, err := s.metabaseAPI.Tables(ctx, *meta.DatabaseID, true)
	if err != nil {
		if errs.KindIs(errs.NotExist, err) {
			return nil
		}

		return errs.E(op, err)
	}

	var includedIDs, excludedIDs []int

	for _, t := range tables {
		if bq.Table == t.Name {
			includedIDs = append(includedIDs, t.ID)
		} else {
			excludedIDs = append(excludedIDs, t.ID)
		}
	}

	if len(excludedIDs) > 0 {
		if err := s.metabaseAPI.HideTables(ctx, excludedIDs); err != nil {
			return errs.E(op, err)
		}
	}

	if len(includedIDs) > 0 {
		err = s.metabaseAPI.ShowTables(ctx, includedIDs)
		if err != nil {
			return errs.E(op, err)
		}
	}

	return nil
}

func contains(elems []string, elem string) bool {
	return slices.Contains(elems, elem)
}

func parseSubject(subject string) (string, string, error) {
	const op errs.Op = "parseSubject"

	s := strings.Split(subject, ":")
	if len(s) != 2 {
		return "", "", errs.E(errs.InvalidRequest, op, errs.Parameter("subject"), fmt.Errorf("invalid subject format, got: %s, should be type:email", subject))
	}

	return s[1], s[0], nil
}

func memberExists(groupMembers []service.MetabasePermissionGroupMember, subject string) (bool, int) {
	for _, m := range groupMembers {
		if m.Email == subject {
			return true, m.ID
		}
	}

	return false, -1
}

func NewMetabaseService(
	frontendURL string,
	gcpProject string,
	location string,
	keyring string,
	keyName string,
	serviceAccount string,
	serviceAccountEmail string,
	groupAllUsers string,
	allUsersEmail string,
	mbqueue service.MetabaseQueue,
	kmsapi service.KMSAPI,
	mbapi service.MetabaseAPI,
	bqapi service.BigQueryAPI,
	saapi service.ServiceAccountAPI,
	crmapi service.CloudResourceManagerAPI,
	ombs service.OpenMetabaseStorage,
	rmbs service.RestrictedMetabaseStorage,
	bqs service.BigQueryStorage,
	dps service.DataProductsStorage,
	as service.AccessStorage,
	log zerolog.Logger,
) *metabaseService {
	return &metabaseService{
		frontendURL:               frontendURL,
		gcpProject:                gcpProject,
		location:                  location,
		keyring:                   keyring,
		keyName:                   keyName,
		serviceAccount:            serviceAccount,
		serviceAccountEmail:       serviceAccountEmail,
		groupAllUsers:             groupAllUsers,
		allUsersEmail:             allUsersEmail,
		metabaseQueue:             mbqueue,
		kmsAPI:                    kmsapi,
		metabaseAPI:               mbapi,
		bigqueryAPI:               bqapi,
		serviceAccountAPI:         saapi,
		cloudResourceManagerAPI:   crmapi,
		openMetabaseStorage:       ombs,
		restrictedMetabaseStorage: rmbs,
		bigqueryStorage:           bqs,
		dataproductStorage:        dps,
		accessStorage:             as,
		log:                       log,
	}
}
