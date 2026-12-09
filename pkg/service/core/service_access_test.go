package core

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/navikt/nada-backend/pkg/errs"
	"github.com/navikt/nada-backend/pkg/service"
	"github.com/stretchr/testify/require"
)

type accessRevokeRegressionStorage struct {
	service.AccessStorage
	active     []*service.Access
	listErr    error
	revokeErr  error
	events     []string
	listCalls  int
	listIDs    []uuid.UUID
	revokedIDs []uuid.UUID
}

func (s *accessRevokeRegressionStorage) ListActiveAccessToDataset(_ context.Context, datasetID uuid.UUID) ([]*service.Access, error) {
	s.events = append(s.events, "list")
	s.listCalls++
	s.listIDs = append(s.listIDs, datasetID)
	return s.active, s.listErr
}

func (s *accessRevokeRegressionStorage) RevokeAccessToDataset(_ context.Context, accessID uuid.UUID) error {
	s.events = append(s.events, "revoke-row")
	s.revokedIDs = append(s.revokedIDs, accessID)
	return s.revokeErr
}

type accessRevokeRegressionMetabase struct {
	service.MetabaseService
	err    error
	calls  int
	args   []string
	events *[]string
}

func (m *accessRevokeRegressionMetabase) RevokeMetabaseAccessRestricted(_ context.Context, datasetID uuid.UUID, subject, subjectType string) error {
	m.calls++
	m.args = []string{datasetID.String(), subject, subjectType}
	*m.events = append(*m.events, "revoke-metabase")
	return m.err
}

func newAccessRevokeRegressionService(storage *accessRevokeRegressionStorage, mb *accessRevokeRegressionMetabase) *accessService {
	return &accessService{accessStorage: storage, metabaseService: mb}
}

func TestRevokeMetabaseRestrictedSkipsExternalRevokeWhenAnotherMatchingAccessRemains(t *testing.T) {
	datasetID := uuid.New()
	for _, tc := range []struct {
		name    string
		subject string
	}{
		{name: "user", subject: "user:synthetic@example.test"},
		{name: "all users group", subject: "group:all-users"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := &service.Access{ID: uuid.New(), DatasetID: datasetID, Subject: tc.subject, Platform: service.AccessPlatformMetabase}
			other := &service.Access{ID: uuid.New(), DatasetID: datasetID, Subject: tc.subject, Platform: service.AccessPlatformMetabase}
			storage := &accessRevokeRegressionStorage{active: []*service.Access{other}}
			mb := &accessRevokeRegressionMetabase{events: &storage.events}
			svc := newAccessRevokeRegressionService(storage, mb)

			err := svc.RevokeMetabaseRestrictedAccessToDataset(context.Background(), current)

			require.NoError(t, err)
			require.Equal(t, 1, storage.listCalls)
			require.Equal(t, []uuid.UUID{datasetID}, storage.listIDs)
			require.Zero(t, mb.calls)
			require.Equal(t, []string{"list", "revoke-row"}, storage.events)
			require.Equal(t, []uuid.UUID{current.ID}, storage.revokedIDs)
		})
	}
}

func TestRevokeMetabaseRestrictedRevokesOnlyWhenNoMatchingMetabaseAccessRemains(t *testing.T) {
	datasetID := uuid.New()
	current := &service.Access{ID: uuid.New(), DatasetID: datasetID, Subject: "user:synthetic@example.test", Platform: service.AccessPlatformMetabase}
	for _, tc := range []struct {
		name   string
		active []*service.Access
	}{
		{name: "no other access"},
		{name: "bigquery access does not protect", active: []*service.Access{{ID: uuid.New(), Subject: current.Subject, Platform: service.AccessPlatformBigQuery}}},
		{name: "other subject does not protect", active: []*service.Access{{ID: uuid.New(), Subject: "user:other@example.test", Platform: service.AccessPlatformMetabase}}},
		{name: "same row does not protect", active: []*service.Access{{ID: current.ID, Subject: current.Subject, Platform: service.AccessPlatformMetabase}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := &accessRevokeRegressionStorage{active: tc.active}
			mb := &accessRevokeRegressionMetabase{events: &storage.events}
			svc := newAccessRevokeRegressionService(storage, mb)

			err := svc.RevokeMetabaseRestrictedAccessToDataset(context.Background(), current)

			require.NoError(t, err)
			require.Equal(t, 1, storage.listCalls)
			require.Equal(t, []uuid.UUID{datasetID}, storage.listIDs)
			require.Equal(t, 1, mb.calls)
			require.Equal(t, []string{datasetID.String(), "synthetic@example.test", "user"}, mb.args)
			require.Equal(t, []string{"list", "revoke-metabase", "revoke-row"}, storage.events)
			require.Equal(t, []uuid.UUID{current.ID}, storage.revokedIDs)
		})
	}
}

func TestRevokeMetabaseRestrictedValidatesEveryListedMappingBeforeRevoking(t *testing.T) {
	current := &service.Access{ID: uuid.New(), DatasetID: uuid.New(), Subject: "user:synthetic@example.test", Platform: service.AccessPlatformMetabase}
	matching := &service.Access{ID: uuid.New(), Subject: current.Subject, Platform: service.AccessPlatformMetabase}
	for _, tc := range []struct {
		name   string
		active []*service.Access
	}{
		{name: "nil row", active: []*service.Access{matching, nil}},
		{name: "invalid mapping", active: []*service.Access{matching, {ID: uuid.New(), Subject: "user:", Platform: service.AccessPlatformMetabase}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := &accessRevokeRegressionStorage{active: tc.active}
			mb := &accessRevokeRegressionMetabase{events: &storage.events}
			svc := newAccessRevokeRegressionService(storage, mb)

			err := svc.RevokeMetabaseRestrictedAccessToDataset(context.Background(), current)

			require.Error(t, err)
			require.Zero(t, mb.calls)
			require.Equal(t, []string{"list"}, storage.events)
			require.Empty(t, storage.revokedIDs)
		})
	}
}

func TestRevokeMetabaseRestrictedLookupFailureDoesNotRevoke(t *testing.T) {
	for _, tc := range []struct {
		name    string
		listErr error
		active  []*service.Access
	}{
		{name: "lookup failure", listErr: errors.New("storage unavailable")},
		{name: "nil mapping", active: []*service.Access{nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := &service.Access{ID: uuid.New(), DatasetID: uuid.New(), Subject: "group:all-users", Platform: service.AccessPlatformMetabase}
			storage := &accessRevokeRegressionStorage{active: tc.active, listErr: tc.listErr}
			mb := &accessRevokeRegressionMetabase{events: &storage.events}
			svc := newAccessRevokeRegressionService(storage, mb)

			err := svc.RevokeMetabaseRestrictedAccessToDataset(context.Background(), current)

			require.Error(t, err)
			require.Zero(t, mb.calls)
			require.Equal(t, []string{"list"}, storage.events)
			require.Equal(t, []uuid.UUID{current.DatasetID}, storage.listIDs)
			require.Empty(t, storage.revokedIDs)
		})
	}
}

func TestRevokeMetabaseRestrictedRejectsMalformedSubjectsWithoutCalls(t *testing.T) {
	for _, subject := range []string{"synthetic@example.test", "user:synthetic@example.test:extra", ":synthetic@example.test", "user:"} {
		t.Run(subject, func(t *testing.T) {
			storage := &accessRevokeRegressionStorage{}
			mb := &accessRevokeRegressionMetabase{events: &storage.events}
			svc := newAccessRevokeRegressionService(storage, mb)
			current := &service.Access{ID: uuid.New(), DatasetID: uuid.New(), Subject: subject}

			err := svc.RevokeMetabaseRestrictedAccessToDataset(context.Background(), current)

			require.Error(t, err)
			require.True(t, errs.KindIs(errs.InvalidRequest, err))
			var serviceErr *errs.Error
			require.ErrorAs(t, err, &serviceErr)
			require.Equal(t, service.CodeUnexpectedSubjectFormat, serviceErr.Code)
			require.Zero(t, storage.listCalls)
			require.Zero(t, mb.calls)
			require.Empty(t, storage.events)
		})
	}
}

func TestRevokeMetabaseRestrictedDoesNotMarkRevokedAfterExternalOrStorageFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mbErr      error
		revokeErr  error
		wantEvents []string
	}{
		{name: "metabase failure", mbErr: errors.New("external failure"), wantEvents: []string{"list", "revoke-metabase"}},
		{name: "database failure", revokeErr: errors.New("database failure"), wantEvents: []string{"list", "revoke-metabase", "revoke-row"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := &accessRevokeRegressionStorage{revokeErr: tc.revokeErr}
			mb := &accessRevokeRegressionMetabase{err: tc.mbErr, events: &storage.events}
			svc := newAccessRevokeRegressionService(storage, mb)
			current := &service.Access{ID: uuid.New(), DatasetID: uuid.New(), Subject: "user:synthetic@example.test", Platform: service.AccessPlatformMetabase}

			err := svc.RevokeMetabaseRestrictedAccessToDataset(context.Background(), current)

			require.Error(t, err)
			require.Equal(t, tc.wantEvents, storage.events)
			if tc.mbErr != nil {
				require.Empty(t, storage.revokedIDs)
			} else {
				require.Equal(t, []uuid.UUID{current.ID}, storage.revokedIDs)
			}
		})
	}
}
