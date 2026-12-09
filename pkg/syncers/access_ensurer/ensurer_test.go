package access_ensurer

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/navikt/nada-backend/pkg/service"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

type ensurerRegressionStorage struct {
	service.AccessStorage
	entries     []*service.Access
	active      []*service.Access
	lookupErr   error
	lookupCall  int
	revokeCall  int
	activeCalls int
}

func (s *ensurerRegressionStorage) GetUnrevokedExpiredAccess(context.Context) ([]*service.Access, error) {
	s.lookupCall++
	return s.entries, s.lookupErr
}

func (s *ensurerRegressionStorage) RevokeAccessToDataset(context.Context, uuid.UUID) error {
	s.revokeCall++
	return nil
}

func (s *ensurerRegressionStorage) ListActiveAccessToDataset(context.Context, uuid.UUID) ([]*service.Access, error) {
	s.activeCalls++
	return s.active, nil
}

type ensurerRegressionRevoker struct {
	service.AccessService
	bqCalls []string
	mbCalls []string
	bqErr   func(*service.Access) error
	mbErr   func(*service.Access) error
}

func (r *ensurerRegressionRevoker) RevokeBigQueryAccessToDataset(_ context.Context, access *service.Access, project string) error {
	r.bqCalls = append(r.bqCalls, project+":"+access.ID.String())
	if r.bqErr != nil {
		return r.bqErr(access)
	}
	return nil
}

func (r *ensurerRegressionRevoker) RevokeMetabaseRestrictedAccessToDataset(_ context.Context, access *service.Access) error {
	r.mbCalls = append(r.mbCalls, access.ID.String())
	if r.mbErr != nil {
		return r.mbErr(access)
	}
	return nil
}

func newEnsurerRegressionTest(t *testing.T, storage *ensurerRegressionStorage, revoker *ensurerRegressionRevoker, log *bytes.Buffer) *Ensurer {
	t.Helper()
	return NewEnsurer(nil, "central-project", prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "access_ensurer_regression_errors_total",
		Help: "Regression test errors",
	}, []string{"location"}), storage, revoker, nil, nil, nil, nil, nil, zerolog.New(log))
}

func TestRunDispatchesExpiredAccessByPlatform(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform string
		nilEntry bool
		wantBQ   int
		wantMB   int
	}{
		{name: "bigquery", platform: service.AccessPlatformBigQuery, wantBQ: 1},
		{name: "legacy bigquery", platform: "", wantBQ: 1},
		{name: "metabase", platform: service.AccessPlatformMetabase, wantMB: 1},
		{name: "unknown platform", platform: "unsupported"},
		{name: "nil access", nilEntry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var entry *service.Access
			if !tc.nilEntry {
				entry = &service.Access{ID: uuid.New(), DatasetID: uuid.New(), Subject: "user:synthetic@example.test", Platform: tc.platform}
			}
			storage := &ensurerRegressionStorage{entries: []*service.Access{entry}}
			revoker := &ensurerRegressionRevoker{}
			ensurer := newEnsurerRegressionTest(t, storage, revoker, &bytes.Buffer{})

			ensurer.run(context.Background())

			require.Len(t, revoker.bqCalls, tc.wantBQ)
			require.Len(t, revoker.mbCalls, tc.wantMB)
			require.Zero(t, storage.revokeCall, "the service owns the revoked state")
			require.Equal(t, 1, storage.lookupCall)
		})
	}
}

func TestRunExpiredBigQueryDoesNotRevokeMetabaseAccess(t *testing.T) {
	expiredBigQuery := &service.Access{ID: uuid.New(), DatasetID: uuid.New(), Subject: "user:synthetic@example.test", Platform: service.AccessPlatformBigQuery}
	activeMetabase := &service.Access{ID: uuid.New(), DatasetID: expiredBigQuery.DatasetID, Subject: expiredBigQuery.Subject, Platform: service.AccessPlatformMetabase}
	storage := &ensurerRegressionStorage{
		entries: []*service.Access{expiredBigQuery},
		active:  []*service.Access{activeMetabase},
	}
	revoker := &ensurerRegressionRevoker{}
	ensurer := newEnsurerRegressionTest(t, storage, revoker, &bytes.Buffer{})

	ensurer.run(context.Background())

	require.Len(t, revoker.bqCalls, 1)
	require.Empty(t, revoker.mbCalls)
	require.Zero(t, storage.revokeCall)
	require.Zero(t, storage.activeCalls, "the job delegates BQ entitlement decisions to the access service")
	// This verifies the job boundary: storage returns only the expired BQ row,
	// despite a separate active Metabase row. Core service tests cover platform-specific revocation.
	require.Equal(t, service.AccessPlatformMetabase, storage.active[0].Platform)
}

func TestRunContinuesAfterFailureAndRetriesOnNextRun(t *testing.T) {
	first := &service.Access{ID: uuid.New(), DatasetID: uuid.New(), Subject: "user:synthetic@example.test", Platform: service.AccessPlatformBigQuery}
	second := &service.Access{ID: uuid.New(), DatasetID: uuid.New(), Subject: "group:team@example.test", Platform: service.AccessPlatformMetabase}
	storage := &ensurerRegressionStorage{entries: []*service.Access{first, second}}
	firstFailure := true
	revoker := &ensurerRegressionRevoker{bqErr: func(*service.Access) error {
		if firstFailure {
			firstFailure = false
			return errors.New("failed for synthetic@example.test")
		}
		return nil
	}}
	var log bytes.Buffer
	ensurer := newEnsurerRegressionTest(t, storage, revoker, &log)

	ensurer.run(context.Background())
	require.Len(t, revoker.bqCalls, 1)
	require.Len(t, revoker.mbCalls, 1, "a failed row must not stop later rows")
	require.Zero(t, storage.revokeCall)
	require.NotContains(t, log.String(), "synthetic@example.test")

	ensurer.run(context.Background())
	require.Len(t, revoker.bqCalls, 2, "failed rows should be retried on the next run")
	require.Len(t, revoker.mbCalls, 2)
	require.Zero(t, storage.revokeCall)
}

func TestRunLookupFailureReturnsWithoutLoggingRawError(t *testing.T) {
	storage := &ensurerRegressionStorage{lookupErr: errors.New("lookup failed for synthetic@example.test")}
	revoker := &ensurerRegressionRevoker{}
	var log bytes.Buffer
	ensurer := newEnsurerRegressionTest(t, storage, revoker, &log)

	ensurer.run(context.Background())

	require.Empty(t, revoker.bqCalls)
	require.Empty(t, revoker.mbCalls)
	require.Zero(t, storage.revokeCall)
	require.NotContains(t, log.String(), "synthetic@example.test")
	require.NotContains(t, log.String(), "lookup failed")
}

func TestRunUnknownPlatformDoesNotLogSubject(t *testing.T) {
	secretLikeSubject := "user:private-synthetic@example.test"
	entry := &service.Access{ID: uuid.New(), DatasetID: uuid.New(), Subject: secretLikeSubject, Platform: "unsupported"}
	storage := &ensurerRegressionStorage{entries: []*service.Access{entry}}
	revoker := &ensurerRegressionRevoker{}
	var log bytes.Buffer
	ensurer := newEnsurerRegressionTest(t, storage, revoker, &log)

	ensurer.run(context.Background())

	require.Empty(t, revoker.bqCalls)
	require.Empty(t, revoker.mbCalls)
	require.Zero(t, storage.revokeCall)
	require.False(t, strings.Contains(log.String(), secretLikeSubject))
}
