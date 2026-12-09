package access_ensurer

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/navikt/nada-backend/pkg/auth"
	"github.com/rs/zerolog"

	"github.com/navikt/nada-backend/pkg/service"
	"github.com/prometheus/client_golang/prometheus"
)

type accessRevoker interface {
	RevokeBigQueryAccessToDataset(context.Context, *service.Access, string) error
	RevokeMetabaseRestrictedAccessToDataset(context.Context, *service.Access) error
}

type Ensurer struct {
	accessStorage       service.AccessStorage
	accessService       accessRevoker
	dataProductsStorage service.DataProductsStorage
	bigQueryStorage     service.BigQueryStorage
	bigQueryAPI         service.BigQueryAPI
	bigQueryService     service.BigQueryService
	joinableViewService service.JoinableViewsService

	googleGroups       *auth.GoogleGroupClient
	centralDataProject string
	log                zerolog.Logger
	errs               *prometheus.CounterVec
}

func NewEnsurer(
	googleGroups *auth.GoogleGroupClient,
	centralDataProject string,
	errs *prometheus.CounterVec,
	accessStorage service.AccessStorage,
	accessService accessRevoker,
	dataProductsStorage service.DataProductsStorage,
	bigQueryStorage service.BigQueryStorage,
	bigQueryAPI service.BigQueryAPI,
	bigQueryService service.BigQueryService,
	joinableViewService service.JoinableViewsService,
	log zerolog.Logger,
) *Ensurer {
	return &Ensurer{
		accessStorage:       accessStorage,
		accessService:       accessService,
		dataProductsStorage: dataProductsStorage,
		bigQueryStorage:     bigQueryStorage,
		bigQueryAPI:         bigQueryAPI,
		bigQueryService:     bigQueryService,
		joinableViewService: joinableViewService,
		googleGroups:        googleGroups,
		centralDataProject:  centralDataProject,
		log:                 log,
		errs:                errs,
	}
}

func (e *Ensurer) Run(ctx context.Context, frequency time.Duration) {
	ticker := time.NewTicker(frequency)
	defer ticker.Stop()

	for {
		e.run(ctx)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// nolint: cyclop
func (e *Ensurer) run(ctx context.Context) {
	entries, err := e.accessStorage.GetUnrevokedExpiredAccess(ctx)
	if err != nil {
		e.log.Error().Str("classification", "expired_access_lookup_failed").Msg("getting unrevoked expired access entries from database failed")
		e.errs.WithLabelValues("GetUnrevokedExpiredAccess").Inc()
		return
	}

	for _, entry := range entries {
		if entry == nil {
			e.log.Error().Str("classification", "invalid_access_entry").Msg("expired access entry is nil")
			e.errs.WithLabelValues("InvalidAccessEntry").Inc()
			continue
		}

		var revokeErr error
		switch entry.Platform {
		case service.AccessPlatformBigQuery, "":
			revokeErr = e.accessService.RevokeBigQueryAccessToDataset(ctx, entry, e.centralDataProject)
		case service.AccessPlatformMetabase:
			revokeErr = e.accessService.RevokeMetabaseRestrictedAccessToDataset(ctx, entry)
		default:
			e.log.Error().Str("accessID", entry.ID.String()).Str("datasetID", entry.DatasetID.String()).Str("platform", entry.Platform).Str("classification", "unknown_access_platform").Msg("expired access entry has an unknown platform")
			e.errs.WithLabelValues("UnknownAccessPlatform").Inc()
			continue
		}

		if revokeErr != nil {
			e.log.Error().Str("accessID", entry.ID.String()).Str("datasetID", entry.DatasetID.String()).Str("platform", entry.Platform).Str("classification", "access_revocation_failed").Msg("revoking expired access failed")
			e.errs.WithLabelValues("RevokeAccessToDataset").Inc()
			continue
		}
	}

	// TODO: enable pseudo feature
	if true {
		return
	}

	if err := e.ensureDeleteJoinableViewBQForDeletedDataset(ctx); err != nil {
		e.log.Error().Err(err).Msg("ensuring delete joinable view for deleted dataset")
	}

	if err := e.ensureJoinableViewAccesses(ctx); err != nil {
		e.log.Error().Err(err).Msg("ensuring joinable view accesses")
	}

	if err := e.ensureDeletePseudoViewBQForDeletedDataset(ctx); err != nil {
		e.log.Error().Err(err).Msg("ensuring delete pseudo view for deleted dataset")
	}
}

func (e *Ensurer) ensureDeletePseudoViewBQForDeletedDataset(ctx context.Context) error {
	pseudoDatasources, err := e.bigQueryStorage.GetPseudoDatasourcesToDelete(ctx)
	if err != nil {
		return err
	}

	if len(pseudoDatasources) == 0 {
		return nil
	}

	e.log.Info().Msgf("delete pseudo views without a dataset: %v", pseudoDatasources)

	for _, pds := range pseudoDatasources {
		if len(pds.PseudoColumns) == 0 {
			e.log.Error().Msgf("deleting pseudo view without pseudo columns, ignored")

			continue
		}

		if err := e.bigQueryAPI.DeletePseudoView(ctx, pds.ProjectID, pds.Dataset, pds.Table); err != nil {
			e.log.Error().Err(err).Msgf("deleting pseudo view with deleted dataset %v", pds.Dataset)

			continue
		}

		if err := e.dataProductsStorage.SetDatasourceDeleted(ctx, pds.ID); err != nil {
			e.log.Error().Err(err).Msgf("setting pseudo view deleted in db, view id: %v", pds.ID)
		} else {
			e.log.Info().Msgf("pseudo view without dataset deleted: %v", pds.ID)
		}
	}
	return nil
}

func (e *Ensurer) ensureDeleteJoinableViewBQForDeletedDataset(ctx context.Context) error {
	jvdatasources, err := e.joinableViewService.GetJoinableViewsToBeDeletedWithRefDatasource(ctx)
	if err != nil {
		return err
	}

	for _, jvds := range jvdatasources {
		err := e.bigQueryAPI.DeleteJoinableView(ctx, jvds.JoinableViewName, jvds.BqProjectID, jvds.BqDatasetID, jvds.BqTableID)
		if err != nil {
			e.log.Error().Err(err).Msgf("deleting joinable view with deleted pseudo-datasource %v %v.%v.%v", jvds.JoinableViewName, jvds.BqProjectID, jvds.BqDatasetID, jvds.BqTableID)

			continue
		}
	}

	return nil
}

// FIXME: duplicated
func makeJoinableViewName(projectID, tableID string) string {
	// datasetID will always be same markedsplassen dataset id
	return fmt.Sprintf("%v_%v", projectID, tableID)
}

func (e *Ensurer) ensureJoinableViewAccesses(ctx context.Context) error {
	joinableViews, err := e.joinableViewService.GetJoinableViewsWithReference(ctx)
	if err != nil {
		e.log.Error().Err(err).Msg("getting joinable views with reference")
		return err
	}

OUTER:
	for _, jv := range joinableViews {
		if hasExpired(jv) {
			if err := e.bigQueryAPI.DeleteJoinableDataset(ctx, jv.JoinableViewDataset); err != nil {
				e.log.Error().Err(err).Msgf("deleting expired joinable view dataset %v", jv.JoinableViewDataset)
				e.errs.WithLabelValues("DeleteExpiredDataset").Inc()

				continue
			}
			if err := e.joinableViewService.SetJoinableViewDeleted(ctx, jv.JoinableViewID); err != nil {
				e.log.Error().Err(err).Msgf("setting joinable view deleted in db, view id: %v", jv.JoinableViewID)
				e.errs.WithLabelValues("SetJoinableViewDeleted").Inc()

				continue
			}

			continue
		}

		joinableViewName := makeJoinableViewName(jv.PseudoProjectID, jv.PseudoTable)
		datasetOwnerGroup, err := e.dataProductsStorage.GetOwnerGroupOfDataset(ctx, jv.PseudoViewID)
		if err != nil {
			e.log.Error().Err(err).Msgf("getting owner group of dataset: %v", jv.PseudoViewID)
			return err
		}
		userGroups, err := e.googleGroups.Groups(ctx, &jv.Owner)
		if err != nil {
			return err
		}

		for _, userGroup := range userGroups {
			if userGroup.Email == datasetOwnerGroup {
				if err := e.bigQueryAPI.Grant(ctx, e.centralDataProject, jv.JoinableViewDataset, joinableViewName, fmt.Sprintf("user:%v", jv.Owner)); err != nil {
					e.log.Error().Err(err).Msgf("Granting IAM access for %v on %v.%v.%v", jv.Owner, e.centralDataProject, jv.JoinableViewDataset, joinableViewName)
					e.errs.WithLabelValues("Grant").Inc()

					continue
				}

				continue OUTER
			}
		}

		accesses, err := e.accessStorage.ListActiveAccessToDataset(ctx, jv.PseudoViewID)
		if err != nil {
			e.log.Error().Err(err).Msgf("listing active access to dataset: %v", jv.PseudoViewID)
			return err
		}

		for _, a := range accesses {
			subjectParts := strings.Split(a.Subject, ":")
			if len(subjectParts) != 2 {
				e.log.Error().Msgf("invalid subject format for %v, should be type:email", a.Subject)

				continue
			}
			subjectWithoutType := subjectParts[1]
			if subjectWithoutType == jv.Owner {
				if err := e.bigQueryAPI.Grant(ctx, e.centralDataProject, jv.JoinableViewDataset, joinableViewName, fmt.Sprintf("user:%v", jv.Owner)); err != nil {
					e.log.Error().Err(err).Msgf("Granting IAM access for %v on %v.%v.%v", jv.Owner, e.centralDataProject, jv.JoinableViewDataset, joinableViewName)
					e.errs.WithLabelValues("Grant").Inc()

					continue
				}

				continue OUTER
			}
		}

		if err := e.bigQueryAPI.Revoke(ctx, e.centralDataProject, jv.JoinableViewDataset, joinableViewName, fmt.Sprintf("user:%v", jv.Owner)); err != nil {
			e.log.Error().Err(err).Msgf("Revoking IAM access for %v on %v.%v.%v", jv.Owner, e.centralDataProject, jv.JoinableViewDataset, joinableViewName)
			e.errs.WithLabelValues("Revoke").Inc()

			continue
		}
	}

	return nil
}

func hasExpired(jv service.JoinableViewWithReference) bool {
	if jv.Expires.Valid {
		return jv.Expires.Time.Before(time.Now())
	}

	return false
}
