package service_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/navikt/nada-backend/pkg/service"
	"github.com/stretchr/testify/require"
)

const (
	testFrontendHost     = "marketplace.example.com"
	testFrontendURL      = "https://" + testFrontendHost
	testFrontendHTTPURL  = "http://" + testFrontendHost
	testLocalFrontendURL = "http://localhost:3000"
)

func TestMetabaseRestrictedCollectionDescription(t *testing.T) {
	dataset := &service.Dataset{
		ID: uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		Datasource: &service.BigQuery{
			ProjectID: "project1",
			Dataset:   "dataset1",
			Table:     "table1",
		},
	}
	dataproduct := &service.DataproductWithDataset{
		Dataproduct: service.Dataproduct{
			ID:   uuid.MustParse("00000000-0000-0000-0000-000000000002"),
			Name: "Product /? #",
		},
	}

	testCases := []struct {
		name        string
		frontendURL string
		wantURL     string
	}{
		{
			name:        "adds https when the hostname has no scheme and trims trailing slash",
			frontendURL: testFrontendHost + "/",
			wantURL:     testFrontendURL,
		},
		{
			name:        "preserves explicit http scheme and trims trailing slash",
			frontendURL: testFrontendHTTPURL + "/",
			wantURL:     testFrontendHTTPURL,
		},
		{
			name:        "preserves local http scheme and port and trims trailing slash",
			frontendURL: testLocalFrontendURL + "/",
			wantURL:     testLocalFrontendURL,
		},
		{
			name:        "preserves explicit https scheme and trims trailing slash",
			frontendURL: testFrontendURL + "/",
			wantURL:     testFrontendURL,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := service.MetabaseRestrictedCollectionDescription(tc.frontendURL, dataset, dataproduct)
			require.Equal(t,
				"Dette er en tilgangsstyrt samling for BigQuery-tabellen project1.dataset1.table1. Se datasettet i datamarkedsplassen: "+tc.wantURL+"/dataproduct/00000000-0000-0000-0000-000000000002/Product%20%2F%3F%20%23/00000000-0000-0000-0000-000000000001",
				got,
			)
		})
	}
}
